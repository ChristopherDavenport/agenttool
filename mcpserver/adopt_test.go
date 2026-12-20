package mcpserver

// With TaskServer.lookup reverted to ts.local.Get, the wire-level tests
// here fail with "Task not found" (TestAdoptedTaskIsRead, ...IsCancelled,
// ...IsAnswered and the uncomparable-type test fail when it is).

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

// fakeTask is a task owned elsewhere: the server does not start it.
type fakeTask struct {
	id   string
	done chan struct{}

	mu        sync.Mutex
	st        agenttool.TaskState
	cancelled int
}

func newFakeTask(id string) *fakeTask {
	return &fakeTask{id: id, done: make(chan struct{}), st: agenttool.TaskState{ID: id, Status: agenttool.TaskWorking}}
}

func (f *fakeTask) ID() string { return f.id }
func (f *fakeTask) State(context.Context) (agenttool.TaskState, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st, nil
}
func (f *fakeTask) Done() <-chan struct{} { return f.done }
func (f *fakeTask) Cancel(context.Context) error {
	f.mu.Lock()
	f.cancelled++
	f.mu.Unlock()
	return nil
}

func (f *fakeTask) finish(text string) {
	f.mu.Lock()
	res := agenttool.Text(text)
	f.st.Status = agenttool.TaskCompleted
	f.st.Result = &res
	f.mu.Unlock()
	close(f.done)
}

func (f *fakeTask) cancels() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.cancelled
}

type answeringTask struct {
	*fakeTask
	mu      sync.Mutex
	answers map[string]agenttool.Answer
}

func (a *answeringTask) Answer(_ context.Context, key string, ans agenttool.Answer) error {
	a.mu.Lock()
	a.answers[key] = ans
	a.mu.Unlock()
	return nil
}

func (a *answeringTask) got(key string) (agenttool.Answer, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	ans, ok := a.answers[key]
	return ans, ok
}

// adoptFixture serves one tool, "hand", that hands back whatever task its
// factory makes.
func adoptFixture(t *testing.T, ttl time.Duration, next func() agenttool.Task) (*TaskServer, *mcpclient.Remote) {
	t.Helper()
	tool := agenttool.NewFunc("hand", "hands back a task", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		return agenttool.Result{Output: agenttool.Text("under way").Output, Task: next()}, nil
	})
	srv, err := NewServer("adopt", "0", tool)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := AddTasks(srv, TasksOptions{TTL: ttl, PollInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	f := &tasksFixture{srv: srv, ts: ts}
	return ts, f.connect(t, mcpclient.WithTasks())
}

func handBack(t *testing.T, r *mcpclient.Remote) agenttool.Result {
	t.Helper()
	return callTask(t, r, "hand")
}

func TestAdoptedTaskIsRead(t *testing.T) {
	fake := newFakeTask("theirs")
	_, r := adoptFixture(t, 0, func() agenttool.Task { return fake })
	res := handBack(t, r)
	if res.Task.ID() != "theirs" {
		t.Fatalf("id %q", res.Task.ID())
	}
	st, err := res.Task.State(context.Background())
	if err != nil || st.Status != agenttool.TaskWorking {
		t.Fatalf("state %+v, %v", st, err)
	}
	if st.TTL != DefaultTaskTTL || st.Created.IsZero() {
		t.Fatalf("ttl/created %+v", st)
	}
	fake.finish("it is done")
	end := taskEnd(t, res.Task)
	if end.Status != agenttool.TaskCompleted || end.Result == nil || end.Result.Output.String() != "it is done" {
		t.Fatalf("end %+v", end)
	}
}

func TestAdoptedTaskIsCancelled(t *testing.T) {
	fake := newFakeTask("theirs")
	_, r := adoptFixture(t, 0, func() agenttool.Task { return fake })
	res := handBack(t, r)
	if err := res.Task.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.cancels() != 1 {
		t.Fatalf("cancels %d", fake.cancels())
	}
}

func TestAdoptedTaskIsAnswered(t *testing.T) {
	fake := &answeringTask{fakeTask: newFakeTask("asker"), answers: map[string]agenttool.Answer{}}
	fake.st.Status = agenttool.TaskInputRequired
	fake.st.Questions = map[string]agenttool.Elicitation{"q1": {
		Message: "your name?",
		Schema:  json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
	}}
	_, r := adoptFixture(t, 0, func() agenttool.Task { return fake })
	res := handBack(t, r)
	st, err := res.Task.State(context.Background())
	if err != nil || len(st.Questions) != 1 || st.Questions["q1"].Message != "your name?" {
		t.Fatalf("state %+v, %v", st, err)
	}
	ans, ok := res.Task.(agenttool.TaskAnswerer)
	if !ok {
		t.Fatal("the client's task takes no answers")
	}
	if err := ans.Answer(context.Background(), "q1", agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`{"name":"Bo"}`)}); err != nil {
		t.Fatal(err)
	}
	got, ok := fake.got("q1")
	if !ok || got.Action != agenttool.ActionAccept || string(got.Content) != `{"name":"Bo"}` {
		t.Fatalf("answer %+v %v", got, ok)
	}
	// An answer to a key not outstanding is ignored.
	if err := ans.Answer(context.Background(), "nope", agenttool.Answer{Action: agenttool.ActionAccept}); err != nil {
		t.Fatal(err)
	}
	if _, ok := fake.got("nope"); ok {
		t.Fatal("an answer to a key not outstanding reached the task")
	}
}

func TestAdoptedTaskWithoutAnswersIgnoresThem(t *testing.T) {
	fake := newFakeTask("plain")
	fake.st.Status = agenttool.TaskInputRequired
	fake.st.Questions = map[string]agenttool.Elicitation{"q1": {Message: "x", Schema: json.RawMessage(`{"type":"object"}`)}}
	_, r := adoptFixture(t, 0, func() agenttool.Task { return fake })
	res := handBack(t, r)
	if ans, ok := res.Task.(agenttool.TaskAnswerer); ok {
		if err := ans.Answer(context.Background(), "q1", agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`{}`)}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestAdoptedTaskIsForgottenAfterTTL(t *testing.T) {
	fake := newFakeTask("theirs")
	ts, r := adoptFixture(t, 150*time.Millisecond, func() agenttool.Task { return fake })
	res := handBack(t, r)
	fake.finish("done")
	deadline := time.Now().Add(5 * time.Second)
	for {
		ts.mu.Lock()
		n := len(ts.adopted)
		ts.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the adopted task was not forgotten")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, ok := ts.served("theirs"); ok {
		t.Fatal("still served")
	}
	if _, err := r.ResumeTask(context.Background(), res.Task.ID()); err == nil {
		t.Fatal("tasks/get found a forgotten task")
	}
}

func TestAdoptedTaskWithATakenIDGetsAFreshOne(t *testing.T) {
	release := make(chan struct{})
	srv, err := NewServer("adopt", "0", taskTools(release)...)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := AddTasks(srv, TasksOptions{PollInterval: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	f := &tasksFixture{srv: srv, ts: ts, release: release}
	r := f.connect(t, mcpclient.WithTasks())
	own := callTask(t, r, "slow")
	fake := newFakeTask(own.Task.ID())
	got, err := ts.adopt(fake)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID() == own.Task.ID() || got.ID() == "" {
		t.Fatalf("id %q collides with %q", got.ID(), own.Task.ID())
	}
	if t2, ok := ts.served(got.ID()); !ok || t2.ID() != got.ID() {
		t.Fatal("not served under its fresh id")
	}
	// The started task is still the one served under its id.
	if t3, ok := ts.served(own.Task.ID()); !ok || t3 == nil {
		t.Fatal("started task lost")
	}
	// A task with no id gets one.
	noID, err := ts.adopt(newFakeTask(""))
	if err != nil || noID.ID() == "" {
		t.Fatalf("no id: %q %v", noID.ID(), err)
	}
	close(release)
}

// byValueTask is a task type that is a struct by value with a slice field,
// so its interface values cannot be compared.
type byValueTask struct {
	parts []string
	*fakeTask
}

func TestAnUncomparableTaskIsAdoptedAndRead(t *testing.T) {
	fake := newFakeTask("by-value")
	_, r := adoptFixture(t, 0, func() agenttool.Task { return byValueTask{parts: []string{"a"}, fakeTask: fake} })
	res := handBack(t, r)
	st, err := res.Task.State(context.Background())
	if err != nil || st.Status != agenttool.TaskWorking {
		t.Fatalf("state %+v, %v", st, err)
	}
	fake.finish("done")
	if end := taskEnd(t, res.Task); end.Status != agenttool.TaskCompleted {
		t.Fatalf("end %+v", end)
	}
}
