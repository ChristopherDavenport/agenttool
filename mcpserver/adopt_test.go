package mcpserver

// With TaskServer.lookup reverted to ts.local.Get, the wire-level tests
// here fail with "Task not found" (TestAdoptedTaskIsRead, ...IsCancelled,
// ...IsAnswered and the uncomparable-type test fail when it is).

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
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

// newFakeTask makes a working task that ends, cancelled, when the test
// does if it has not ended, so no expiry goroutine outlives the test.
func newFakeTask(t *testing.T, id string) *fakeTask {
	f := &fakeTask{id: id, done: make(chan struct{}), st: agenttool.TaskState{ID: id, Status: agenttool.TaskWorking}}
	t.Cleanup(func() { f.end(agenttool.TaskCancelled, nil) })
	return f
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
	res := agenttool.Text(text)
	f.end(agenttool.TaskCompleted, &res)
}

// end ends the task once; later calls do nothing.
func (f *fakeTask) end(status agenttool.TaskStatus, res *agenttool.Result) {
	f.mu.Lock()
	defer f.mu.Unlock()
	select {
	case <-f.done:
		return
	default:
	}
	f.st.Status = status
	f.st.Result = res
	f.st.Updated = time.Now()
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
	fake := newFakeTask(t, "theirs")
	_, r := adoptFixture(t, 0, func() agenttool.Task { return fake })
	res := handBack(t, r)
	if res.Task.ID() == "theirs" || res.Task.ID() == "" {
		t.Fatalf("id %q", res.Task.ID())
	}
	st, err := res.Task.State(context.Background())
	if err != nil || st.Status != agenttool.TaskWorking {
		t.Fatalf("state %+v, %v", st, err)
	}
	if st.TTL != 0 || st.Created.IsZero() {
		t.Fatalf("ttl/created %+v", st)
	}
	fake.finish("it is done")
	end := taskEnd(t, res.Task)
	if end.Status != agenttool.TaskCompleted || end.Result == nil || end.Result.Output.String() != "it is done" {
		t.Fatalf("end %+v", end)
	}
	// With no TTL stated, an ended task is kept ten minutes.
	if kept := end.Created.Add(end.TTL).Sub(end.Updated); (kept - 10*time.Minute).Abs() > 100*time.Millisecond {
		t.Fatalf("kept %v after its end", kept)
	}
}

func TestAdoptedTaskIsCancelled(t *testing.T) {
	fake := newFakeTask(t, "theirs")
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
	fake := &answeringTask{fakeTask: newFakeTask(t, "asker"), answers: map[string]agenttool.Answer{}}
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
	fake := newFakeTask(t, "plain")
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

func waitForgotten(t *testing.T, ts *TaskServer, id string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, ok := ts.served(id); !ok {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the task was not forgotten")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestAdoptedTaskIsForgottenAfterTTL(t *testing.T) {
	fake := newFakeTask(t, "theirs")
	ts, r := adoptFixture(t, 150*time.Millisecond, func() agenttool.Task { return fake })
	res := handBack(t, r)
	if _, ok := ts.served(res.Task.ID()); !ok {
		t.Fatal("not served")
	}
	fake.finish("done")
	waitForgotten(t, ts, res.Task.ID())
	if _, err := r.ResumeTask(context.Background(), res.Task.ID()); err == nil {
		t.Fatal("tasks/get found a forgotten task")
	}
}

// The TTL counts from the end, for the server's own task and an adopted
// one alike: none is stated while it runs, however long that is, and an
// ended one is there for the TTL after its end, which is what its
// createdAt and ttlMs add up to.
func TestTaskTTLCountsFromTheEnd(t *testing.T) {
	// Long enough that a stall of two seconds does not forget the task
	// before it is looked for.
	const ttl = 3 * time.Second
	for _, adopted := range []bool{false, true} {
		t.Run(fmt.Sprintf("adopted=%v", adopted), func(t *testing.T) {
			var ts *TaskServer
			var r *mcpclient.Remote
			var finish func()
			name := "writes"
			if adopted {
				fake := newFakeTask(t, "theirs")
				// The task's own clock, far from the server's: the TTL it is
				// served with is by its Created and Updated.
				fake.st.Created = time.Now().Add(-48 * time.Hour)
				ts, r = adoptFixture(t, ttl, func() agenttool.Task { return fake })
				name, finish = "hand", func() { fake.finish("done") }
			} else {
				release := make(chan struct{})
				srv, err := NewServer("ttl", "0", outputTool(make(chan struct{}), release))
				if err != nil {
					t.Fatal(err)
				}
				ts, err = AddTasks(srv, TasksOptions{TTL: ttl, PollInterval: 50 * time.Millisecond})
				if err != nil {
					t.Fatal(err)
				}
				r = (&tasksFixture{srv: srv, ts: ts}).connect(t, mcpclient.WithTasks())
				finish = func() { close(release) }
			}
			began := time.Now()
			res := callTask(t, r, name)
			id := res.Task.ID()
			st, err := res.Task.State(context.Background())
			if err != nil || st.TTL != 0 {
				t.Fatalf("running: ttl %v, %v", st.TTL, err)
			}
			served, ok := ts.served(id)
			if !ok {
				t.Fatal("not served")
			}
			sst, err := served.State(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if wire, err := json.Marshal(ts.wire(sst, false)); err != nil || !strings.Contains(string(wire), `"ttlMs":null`) {
				t.Fatalf("running on the wire: %s, %v", wire, err)
			}
			// Longer than the TTL: only time passing makes it so.
			time.Sleep(time.Until(began.Add(ttl + 200*time.Millisecond)))
			finished := time.Now()
			finish()
			end := taskEnd(t, res.Task)
			if _, ok := ts.served(id); !ok {
				t.Fatal("forgotten at its end")
			}
			// These are wall times, which a clock set back meanwhile moves apart;
			// counted from anything but the end it would be off by the TTL.
			if kept := end.Created.Add(end.TTL).Sub(end.Updated); (kept - ttl).Abs() > time.Second {
				t.Fatalf("createdAt + ttlMs is %v after the end, want %v", kept, ttl)
			}
			waitForgotten(t, ts, id)
			// By the test's own clock reading: end.Updated has only wall time,
			// which may be set back meanwhile.
			if since := time.Since(finished); since < ttl {
				t.Fatalf("forgotten %v after its end, before the TTL", since)
			}
		})
	}
}

// An adopted task whose state gives no end to count from still states the
// expiry it is forgotten by: one whose handle stopped following it, though
// it says working, and one that reports no Updated. The server is asked
// directly, so nothing reads the task but what each step reads.
func TestAdoptedTaskWithoutAnEndStatesItsExpiry(t *testing.T) {
	const ttl = 500 * time.Millisecond
	serve := func(t *testing.T, fake *fakeTask) (*TaskServer, agenttool.Task) {
		t.Helper()
		srv, err := NewServer("adopt", "0")
		if err != nil {
			t.Fatal(err)
		}
		ts, err := AddTasks(srv, TasksOptions{TTL: ttl})
		if err != nil {
			t.Fatal(err)
		}
		served, err := ts.adopt(fake)
		if err != nil {
			t.Fatal(err)
		}
		return ts, served
	}
	state := func(t *testing.T, task agenttool.Task) agenttool.TaskState {
		t.Helper()
		st, err := task.State(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	// expires checks that st states an expiry no sooner than the TTL after
	// since.
	expires := func(t *testing.T, st agenttool.TaskState, since time.Time) {
		t.Helper()
		if at := st.Created.Add(st.TTL); st.TTL == 0 || at.Before(since.Add(ttl)) {
			t.Fatalf("%s: ttl %v, expiry %v after what is to be counted from, want %v or more", st.Status, st.TTL, at.Sub(since), ttl)
		}
	}
	forgotten := func(t *testing.T, ts *TaskServer, id string, since time.Time) {
		t.Helper()
		waitForgotten(t, ts, id)
		if d := time.Since(since); d < ttl {
			t.Fatalf("forgotten after %v, before the TTL", d)
		}
	}

	t.Run("detached", func(t *testing.T) {
		fake := newFakeTask(t, "theirs")
		fake.st.Updated = time.Now() // its last change, long before it detaches
		ts, served := serve(t, fake)
		if st := state(t, served); st.TTL != 0 {
			t.Fatalf("followed: ttl %v", st.TTL)
		} else if wire, err := json.Marshal(ts.wire(st, false)); err != nil || !strings.Contains(string(wire), `"ttlMs":null`) {
			t.Fatalf("followed, on the wire: %s, %v", wire, err)
		}
		time.Sleep(200 * time.Millisecond) // only time passing sets the two apart
		detached := time.Now()
		close(fake.done) // Done closed, the status still working
		st := state(t, served)
		if st.Status != agenttool.TaskWorking {
			t.Fatalf("status %s", st.Status)
		}
		expires(t, st, detached)
		time.Sleep(20 * time.Millisecond)
		if again := state(t, served); again.TTL != st.TTL {
			t.Fatalf("ttl %v, then %v: the end was seen once", st.TTL, again.TTL)
		}
		forgotten(t, ts, served.ID(), detached)
	})

	t.Run("ended with no Updated", func(t *testing.T) {
		fake := newFakeTask(t, "theirs")
		fake.st.Created = time.Now().Add(-48 * time.Hour)
		ts, served := serve(t, fake)
		ended := time.Now()
		fake.mu.Lock()
		fake.st.Status = agenttool.TaskCompleted
		fake.mu.Unlock()
		expires(t, state(t, served), ended) // terminal before Done is closed
		close(fake.done)
		expires(t, state(t, served), ended)
		forgotten(t, ts, served.ID(), ended)
	})

	// Expiry may see the end before any read does: the TTL stated later
	// counts to that sight, not to the read.
	t.Run("seen first by expiry", func(t *testing.T) {
		fake := newFakeTask(t, "theirs")
		ts, served := serve(t, fake)
		closed := time.Now()
		close(fake.done)
		forgotten(t, ts, served.ID(), closed)
		if st := state(t, served); st.Created.Add(st.TTL).After(time.Now()) {
			t.Fatalf("a forgotten task states an expiry still to come: ttl %v", st.TTL)
		}
	})
}

func TestAdoptedTaskCancelledThenForgotten(t *testing.T) {
	fake := newFakeTask(t, "theirs")
	ts, r := adoptFixture(t, 150*time.Millisecond, func() agenttool.Task { return fake })
	res := handBack(t, r)
	if err := res.Task.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.cancels() != 1 {
		t.Fatalf("cancels %d", fake.cancels())
	}
	fake.end(agenttool.TaskCancelled, nil)
	if st := taskEnd(t, res.Task); st.Status != agenttool.TaskCancelled {
		t.Fatalf("end %+v", st)
	}
	waitForgotten(t, ts, res.Task.ID())
}

// A task handed back twice is served under two ids, both of them ours.
func TestAdoptedTaskHandedBackTwiceHasTwoIDs(t *testing.T) {
	fake := newFakeTask(t, "theirs")
	_, r := adoptFixture(t, 0, func() agenttool.Task { return fake })
	a, b := handBack(t, r), handBack(t, r)
	if a.Task.ID() == b.Task.ID() {
		t.Fatalf("one id %q", a.Task.ID())
	}
	for _, res := range []agenttool.Result{a, b} {
		st, err := res.Task.State(context.Background())
		if err != nil || st.Status != agenttool.TaskWorking {
			t.Fatalf("state %+v, %v", st, err)
		}
	}
}

// The tool's own id is never the served one; a started task with that id
// stays served under it.
func TestAdoptedTaskNeverUsesTheToolsID(t *testing.T) {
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
	fake := newFakeTask(t, own.Task.ID())
	got, err := ts.adopt(fake)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID() == own.Task.ID() || got.ID() == "" {
		t.Fatalf("served id %q is the tool's", got.ID())
	}
	if t3, ok := ts.served(own.Task.ID()); !ok || t3.ID() != own.Task.ID() {
		t.Fatal("started task lost")
	}
	// The server's own task is returned as it is.
	local, _ := ts.local.Get(own.Task.ID())
	same, err := ts.adopt(local)
	if err != nil || same != local {
		t.Fatalf("own task adopted: %v %v", same, err)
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
	fake := newFakeTask(t, "by-value")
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

// A call given up before it handed its task back leaves no task running:
// the client never gets the id, so no one could stop it later. The tool
// here makes its task and hands it back only once its call is cancelled. A
// client that takes questions has its calls run detached from the request,
// so both ways are held to it.
func TestTaskOfAnAbandonedCallIsCancelled(t *testing.T) {
	t.Run("plain client", func(t *testing.T) { testAbandonedTask(t, mcpclient.WithTasks()) })
	t.Run("client that takes questions", func(t *testing.T) {
		testAbandonedTask(t, mcpclient.WithTasks(), mcpclient.WithElicitation())
	})
}

func testAbandonedTask(t *testing.T, opts ...mcpclient.Option) {
	abandon := func(t *testing.T, task func(context.Context) (agenttool.Task, error)) *TaskServer {
		t.Helper()
		called := make(chan struct{})
		tool := agenttool.NewFunc("late", "hands back a task late", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			made, err := task(ctx)
			close(called)
			<-ctx.Done()
			return agenttool.Result{Task: made}, err
		})
		srv, err := NewServer("late", "0", tool)
		if err != nil {
			t.Fatal(err)
		}
		ts, err := AddTasks(srv, TasksOptions{})
		if err != nil {
			t.Fatal(err)
		}
		r := (&tasksFixture{srv: srv, ts: ts}).connect(t, opts...)
		ctx, cancel := context.WithCancel(harnessCtx())
		defer cancel()
		go func() {
			<-called
			cancel()
		}()
		if _, err := remoteTool(t, r, "late").Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(`{}`)}); err == nil {
			t.Fatal("the abandoned call answered")
		}
		return ts
	}
	t.Run("one owned elsewhere", func(t *testing.T) {
		fake := newFakeTask(t, "theirs")
		ts := abandon(t, func(context.Context) (agenttool.Task, error) { return fake, nil })
		waitFor(t, func() bool { return fake.cancels() > 0 })
		ts.mu.Lock()
		defer ts.mu.Unlock()
		if n := len(ts.adopted); n != 0 {
			t.Errorf("the server serves %d tasks no client knows", n)
		}
	})
	t.Run("one of the server's", func(t *testing.T) {
		started := make(chan agenttool.Task, 1)
		abandon(t, func(ctx context.Context) (agenttool.Task, error) {
			var task agenttool.Task
			tasks, ok := agenttool.TasksFrom(ctx)
			err := errors.New("the call takes no tasks")
			if ok {
				task, err = tasks.Start(ctx, func(ctx context.Context) (agenttool.Result, error) {
					<-ctx.Done()
					return agenttool.Result{}, ctx.Err()
				})
			}
			if err != nil {
				t.Error(err)
			}
			started <- task
			return task, err
		})
		if st := taskEnd(t, <-started); st.Status != agenttool.TaskCancelled {
			t.Errorf("the task ended %s, want cancelled", st.Status)
		}
	})
}

// A task whose call was answered is the client's: the run that made it is
// over, and leaves it running.
func TestTaskOfADetachedCallRunsOn(t *testing.T) {
	fake := newFakeTask(t, "theirs")
	srv, err := NewServer("s", "0", agenttool.NewFunc("run", "hands back a task", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		return agenttool.Result{Task: fake}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	ts, err := AddTasks(srv, TasksOptions{})
	if err != nil {
		t.Fatal(err)
	}
	r := (&tasksFixture{srv: srv, ts: ts}).connect(t, mcpclient.WithTasks(), mcpclient.WithElicitation())
	res := callTask(t, r, "run")
	time.Sleep(50 * time.Millisecond)
	if n := fake.cancels(); n != 0 {
		t.Fatalf("the task was cancelled %d times", n)
	}
	fake.finish("done")
	if st := taskEnd(t, res.Task); st.Status != agenttool.TaskCompleted {
		t.Errorf("the task ended %s, want completed", st.Status)
	}
}
