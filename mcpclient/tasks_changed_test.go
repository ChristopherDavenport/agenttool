package mcpclient

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// scriptedTasks is a server whose one task is whatever the test sets,
// counting the tasks/get it is asked.
type scriptedTasks struct {
	mu   sync.Mutex
	task wireTask
	gets int
	// hold, when set, makes a tasks/get answer from the state it had when
	// it came but only once hold is closed; held is told when one waits.
	hold chan struct{}
	held chan struct{}
	// updates counts the tasks/update it is sent; with keepAsking they leave
	// the question where it was.
	updates    int
	keepAsking bool
	// lost makes a tasks/get say the server has no such task.
	lost bool
}

func (s *scriptedTasks) say(message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.task.StatusMessage = message
}

func (s *scriptedTasks) lose(lost bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lost = lost
}

func (s *scriptedTasks) updated() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.updates
}

func (s *scriptedTasks) set(status string, ask ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.task.Status = status
	s.task.InputRequests = nil
	for _, k := range ask {
		if s.task.InputRequests == nil {
			s.task.InputRequests = map[string]json.RawMessage{}
		}
		s.task.InputRequests[k] = json.RawMessage(`{"method":"elicitation/create","params":{"mode":"form","message":"q?","requestedSchema":{"type":"object"}}}`)
	}
	if status == "completed" {
		s.task.Result = json.RawMessage(`{"content":[{"type":"text","text":"done"}]}`)
	}
}

func (s *scriptedTasks) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gets
}

func newScriptedRemote(t *testing.T, st *scriptedTasks, opts ...Option) *Remote {
	t.Helper()
	caps := &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}
	caps.AddExtension(TasksExtension, nil)
	srv := sdk.NewServer(&sdk.Implementation{Name: "scripted", Version: "0"}, &sdk.ServerOptions{Capabilities: caps})
	if err := sdk.AddReceivingCustomMethod(srv, TasksGetMethod, func(_ context.Context, _ *sdk.ServerSession, p *taskParams) (*taskResult, error) {
		st.mu.Lock()
		st.gets++
		snap := st.task
		hold, held, lost := st.hold, st.held, st.lost
		st.mu.Unlock()
		if hold != nil {
			held <- struct{}{}
			<-hold
		}
		if lost {
			return nil, &jsonrpc.Error{Code: tasksCodeLost, Message: "Task not found"}
		}
		return &taskResult{ResultType: "complete", wireTask: snap}, nil
	}); err != nil {
		t.Fatal(err)
	}
	// The answer takes the question away, as a server does.
	if err := sdk.AddReceivingCustomMethod(srv, TasksUpdateMethod, func(_ context.Context, _ *sdk.ServerSession, p *updateTaskParams) (*emptyTaskResult, error) {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.updates++
		if !st.keepAsking {
			st.task.Status, st.task.InputRequests = "working", nil
		}
		return &emptyTaskResult{ResultType: "complete"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	f := &tasksFixture{srv: forging(srv)}
	return f.connect(t, append(opts, WithTasks())...)
}

func wakes(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(3 * time.Second):
		t.Fatalf("no wake for %s", what)
	}
}

func TestARemoteTaskWakesAWatcherOnEachChange(t *testing.T) {
	st := &scriptedTasks{task: wireTask{TaskID: "t1", Status: "working", PollIntervalMs: 100, CreatedAt: testNow(), LastUpdatedAt: testNow()}}
	r := newScriptedRemote(t, st)
	task := r.newRemoteTask(st.task, nil)
	n, ok := task.(agenttool.TaskNotifier)
	if !ok {
		t.Fatal("a remote task is not a TaskNotifier")
	}
	ctx := context.Background()

	ch := n.Changed()
	st.set("input_required", "k1")
	wakes(t, ch, "the question")
	got, _ := task.State(ctx)
	if got.Status != agenttool.TaskInputRequired || len(got.Questions) != 1 {
		t.Fatalf("state %+v", got)
	}

	// Between changes a watcher's reads cost the server nothing.
	before := st.count()
	for range 100 {
		if _, err := task.State(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if d := st.count() - before; d > 1 { // at most the poll loop's own
		t.Fatalf("%d tasks/get for 100 State reads", d)
	}

	// An answer makes the next State live: the key is gone at once.
	ch = n.Changed()
	if err := task.(agenttool.TaskAnswerer).Answer(ctx, "k1", agenttool.Answer{Action: agenttool.ActionAccept}); err != nil {
		t.Fatal(err)
	}
	got, _ = task.State(ctx)
	if got.Status != agenttool.TaskWorking || len(got.Questions) != 0 {
		t.Fatalf("after the answer %+v", got)
	}
	wakes(t, ch, "the answer")

	ch = n.Changed()
	st.set("completed")
	wakes(t, ch, "the end")
	wakes(t, task.Done(), "done")
	select {
	case <-n.Changed():
	default:
		t.Fatal("Changed after the end is not closed")
	}
	if got, _ := task.State(ctx); got.Status != agenttool.TaskCompleted || got.Result == nil {
		t.Fatalf("end %+v", got)
	}
}

// TestAnOlderReadDoesNotBringBackAnAnsweredQuestion: a tasks/get begun
// before an Answer, whose reply comes after a newer read, is not taken.
func TestAnOlderReadDoesNotBringBackAnAnsweredQuestion(t *testing.T) {
	st := &scriptedTasks{task: wireTask{TaskID: "t1", Status: "working", PollIntervalMs: 60000, CreatedAt: testNow(), LastUpdatedAt: testNow()}}
	st.set("input_required", "k1")
	st.hold = make(chan struct{})
	st.held = make(chan struct{}, 4)
	r := newScriptedRemote(t, st)
	task := r.newRemoteTask(st.task, nil)
	ctx := context.Background()

	// The seed is not fresh: this State's tasks/get is held on the server
	// with the question still listed.
	type res struct {
		st  agenttool.TaskState
		err error
	}
	old := make(chan res, 1)
	go func() {
		s, err := task.State(ctx)
		old <- res{s, err}
	}()
	<-st.held

	// The answer, and a newer read that lands with the question gone.
	st.mu.Lock()
	hold := st.hold
	st.hold = nil
	st.mu.Unlock()
	if err := task.(agenttool.TaskAnswerer).Answer(ctx, "k1", agenttool.Answer{Action: agenttool.ActionAccept}); err != nil {
		t.Fatal(err)
	}
	if got, _ := task.State(ctx); len(got.Questions) != 0 {
		t.Fatalf("newer read %+v", got)
	}

	// Now the old reply arrives, still listing the question.
	close(hold)
	r1 := <-old
	if r1.err != nil || len(r1.st.Questions) != 0 {
		t.Fatalf("the old read returned %+v %v", r1.st, r1.err)
	}
	if got, _ := task.State(ctx); got.Status != agenttool.TaskWorking || len(got.Questions) != 0 {
		t.Fatalf("State after the old reply %+v", got)
	}
}
