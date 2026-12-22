package mcpclient

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// scriptedTasks is a server whose one task is whatever the test sets,
// counting the tasks/get it is asked.
type scriptedTasks struct {
	mu   sync.Mutex
	task wireTask
	gets int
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

func newScriptedRemote(t *testing.T, st *scriptedTasks) *Remote {
	t.Helper()
	caps := &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}
	caps.AddExtension(TasksExtension, nil)
	srv := sdk.NewServer(&sdk.Implementation{Name: "scripted", Version: "0"}, &sdk.ServerOptions{Capabilities: caps})
	if err := sdk.AddReceivingCustomMethod(srv, TasksGetMethod, func(_ context.Context, _ *sdk.ServerSession, p *taskParams) (*taskResult, error) {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.gets++
		return &taskResult{ResultType: "complete", wireTask: st.task}, nil
	}); err != nil {
		t.Fatal(err)
	}
	// The answer takes the question away, as a server does.
	if err := sdk.AddReceivingCustomMethod(srv, TasksUpdateMethod, func(_ context.Context, _ *sdk.ServerSession, p *updateTaskParams) (*emptyTaskResult, error) {
		st.mu.Lock()
		defer st.mu.Unlock()
		st.task.Status, st.task.InputRequests = "working", nil
		return &emptyTaskResult{ResultType: "complete"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	f := &tasksFixture{srv: srv}
	return f.connect(t, WithTasks())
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
