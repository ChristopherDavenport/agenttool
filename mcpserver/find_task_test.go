package mcpserver

// Tasks the server does not know, found by TasksOptions.FindTask, over a
// real client.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// taskStore is where tasks live apart from any server: what outlives a
// restart.
type taskStore struct {
	mu    sync.Mutex
	tasks map[string]agenttool.Task
	// fail is returned, one a find, before any task is.
	fail  []error
	finds int
	// gate, when set, holds each find until it is closed, after sending on
	// entered.
	gate    chan struct{}
	entered chan struct{}
}

func (s *taskStore) put(t agenttool.Task) agenttool.Task {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.tasks == nil {
		s.tasks = map[string]agenttool.Task{}
	}
	s.tasks[t.ID()] = t
	return t
}

func (s *taskStore) find(_ context.Context, id string) (agenttool.Task, error) {
	if s.gate != nil {
		s.entered <- struct{}{}
		<-s.gate
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.finds++
	if len(s.fail) > 0 {
		err := s.fail[0]
		s.fail = s.fail[1:]
		return nil, err
	}
	t, ok := s.tasks[id]
	if !ok {
		return nil, agenttool.ErrTaskLost
	}
	return t, nil
}

func (s *taskStore) found() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.finds
}

// handing is a server, a new one each time, whose tool "hand" hands back
// what next makes.
func handing(t *testing.T, o TasksOptions, next func() agenttool.Task) (*TaskServer, *tasksFixture) {
	t.Helper()
	srv, err := NewServer("find", "0", agenttool.NewFunc("hand", "hands back a task", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		return agenttool.Result{Task: next()}, nil
	}))
	if err != nil {
		t.Fatal(err)
	}
	if o.PollInterval == 0 {
		o.PollInterval = 50 * time.Millisecond
	}
	ts, err := AddTasks(srv, o)
	if err != nil {
		t.Fatal(err)
	}
	return ts, &tasksFixture{srv: srv, ts: ts}
}

// restarted is a client of a new server that finds its tasks in store.
func restarted(t *testing.T, store *taskStore) (*TaskServer, *mcpclient.Remote) {
	t.Helper()
	ts, f := handing(t, TasksOptions{FindTask: store.find}, nil)
	return ts, f.connect(t, mcpclient.WithTasks())
}

// asking makes f wait on one question under key.
func asking(f *fakeTask, key, message string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.st.Status = agenttool.TaskInputRequired
	f.st.Questions = map[string]agenttool.Elicitation{key: {Message: message}}
}

func resume(t *testing.T, r *mcpclient.Remote, id string) agenttool.Task {
	t.Helper()
	task, err := r.ResumeTask(context.Background(), id)
	if err != nil {
		t.Fatalf("resume %q: %v", id, err)
	}
	return task
}

func TestATaskIsFoundAfterARestart(t *testing.T) {
	store := &taskStore{}
	fake := newFakeTask(t, "job-1")
	_, first := handing(t, TasksOptions{FindTask: store.find}, func() agenttool.Task { return store.put(fake) })
	c := first.connect(t, mcpclient.WithTasks())
	if id := callTask(t, c, "hand").Task.ID(); id != "job-1" {
		t.Fatalf("served as %q, want the task's own id", id)
	}
	_ = c.Close()

	_, r := restarted(t, store)
	task := resume(t, r, "job-1")
	if st, err := task.State(context.Background()); err != nil || st.Status != agenttool.TaskWorking || task.ID() != "job-1" {
		t.Fatalf("state %+v %v", st, err)
	}
	fake.finish("done")
	if end := taskEnd(t, task); end.Status != agenttool.TaskCompleted || end.Result == nil || end.Result.Output.Text != "done" {
		t.Fatalf("end %+v", end)
	}

	// Without FindTask the new server knows nothing of it.
	_, plain := handing(t, TasksOptions{}, nil)
	if _, err := plain.connect(t, mcpclient.WithTasks()).ResumeTask(context.Background(), "job-1"); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Errorf("without FindTask: %v", err)
	}
}

func TestATaskNotFoundIsLost(t *testing.T) {
	_, r := restarted(t, &taskStore{})
	if _, err := r.ResumeTask(context.Background(), "nobody's"); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Errorf("err = %v", err)
	}
	// A find that gives neither a task nor an error found none.
	_, f := handing(t, TasksOptions{FindTask: func(context.Context, string) (agenttool.Task, error) { return nil, nil }}, nil)
	if _, err := f.connect(t, mcpclient.WithTasks()).ResumeTask(context.Background(), "nil"); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Errorf("nil task: %v", err)
	}
}

// A find that fails is an internal error, whatever the error was, and a
// client that asks again gets the task.
func TestAFailedFindIsNotALostTask(t *testing.T) {
	store := &taskStore{fail: []error{errors.New("the owner is down"), &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "the owner's own words"}}}
	store.put(newFakeTask(t, "job"))
	_, r := restarted(t, store)
	for i := range 2 {
		_, err := r.ResumeTask(context.Background(), "job")
		var we *jsonrpc.Error
		if errors.Is(err, agenttool.ErrTaskLost) || !errors.As(err, &we) || we.Code != jsonrpc.CodeInternalError {
			t.Fatalf("find %d: %v", i, err)
		}
	}
	resume(t, r, "job")
}

func TestAFoundTaskIsCancelledAndAnswered(t *testing.T) {
	store := &taskStore{}
	fake := newFakeTask(t, "asks")
	answering := &answeringTask{fakeTask: fake, answers: map[string]agenttool.Answer{}}
	store.tasks = map[string]agenttool.Task{"asks": answering}
	asking(fake, "q1", "your name?")
	_, r := restarted(t, store)
	task := resume(t, r, "asks")
	st, err := task.State(context.Background())
	if err != nil || st.Status != agenttool.TaskInputRequired || st.Questions["q1"].Message != "your name?" {
		t.Fatalf("state %+v %v", st, err)
	}
	if err := task.(agenttool.TaskAnswerer).Answer(context.Background(), "q1", agenttool.Answer{Action: agenttool.ActionDecline}); err != nil {
		t.Fatal(err)
	}
	if a, ok := answering.got("q1"); !ok || a.Action != agenttool.ActionDecline {
		t.Errorf("answer = %+v %v", a, ok)
	}
	if err := task.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if fake.cancels() != 1 {
		t.Errorf("cancels %d", fake.cancels())
	}
	if n := store.found(); n != 1 {
		t.Errorf("%d finds, want the first request's alone", n)
	}
}

// A task found again after its TTL passed is served for another.
func TestAForgottenTaskIsFoundAgain(t *testing.T) {
	store := &taskStore{}
	fake := newFakeTask(t, "job")
	store.put(fake)
	fake.finish("done")
	ts, f := handing(t, TasksOptions{FindTask: store.find, TTL: 100 * time.Millisecond}, nil)
	r := f.connect(t, mcpclient.WithTasks())
	for i := range 2 {
		if end := taskEnd(t, resume(t, r, "job")); end.Status != agenttool.TaskCompleted {
			t.Fatalf("end %+v", end)
		}
		waitForgotten(t, ts, "job")
		if n := store.found(); n < i+1 {
			t.Fatalf("%d finds after %d resumes", n, i+1)
		}
	}
}

func TestTwoFindsAtOnceServeOneTask(t *testing.T) {
	store := &taskStore{gate: make(chan struct{}), entered: make(chan struct{}, 2)}
	fake := newFakeTask(t, "job")
	store.put(fake)
	ts, r := restarted(t, store)
	var wg sync.WaitGroup
	tasks := make([]agenttool.Task, 2)
	for i := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, err := r.ResumeTask(context.Background(), "job")
			if err != nil {
				t.Error(err)
			}
			tasks[i] = task
		}()
	}
	for range 2 {
		select {
		case <-store.entered:
		case <-time.After(5 * time.Second):
			t.Fatal("two finds did not run at once")
		}
	}
	close(store.gate)
	wg.Wait()
	ts.mu.Lock()
	n := len(ts.adopted)
	ts.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d tasks served", n)
	}
	fake.finish("done")
	for _, task := range tasks {
		if task == nil {
			t.Fatal("no task")
		}
		if end := taskEnd(t, task); end.Status != agenttool.TaskCompleted {
			t.Errorf("end %+v", end)
		}
	}
}

// An own id is served for one task at a time: the same value keeps it, and
// another gets a fresh id, so neither is served the other's state.
func TestAnOwnIDUsedAgain(t *testing.T) {
	store := &taskStore{}
	one, other := newFakeTask(t, "job"), newFakeTask(t, "job")
	asking(one, "q1", "one's")
	asking(other, "q1", "other's")
	next := agenttool.Task(one)
	ts, f := handing(t, TasksOptions{FindTask: store.find}, func() agenttool.Task { return next })
	r := f.connect(t, mcpclient.WithTasks())
	ids := func(tasks ...agenttool.Task) (out []string) {
		for _, task := range tasks {
			next = task
			out = append(out, callTask(t, r, "hand").Task.ID())
		}
		return out
	}
	got := ids(one, one, other)
	if got[0] != "job" || got[1] != "job" || got[2] == "job" || got[2] == "" {
		t.Fatalf("ids %q", got)
	}
	for id, want := range map[string]string{got[0]: "one's", got[2]: "other's"} {
		st, err := resume(t, r, id).State(context.Background())
		if err != nil || st.Questions["q1"].Message != want {
			t.Errorf("%q: %+v %v, want %q", id, st.Questions, err, want)
		}
	}

	// A task that cannot be compared has its own id the first time, once.
	value := byValueTask{parts: []string{"a"}, fakeTask: newFakeTask(t, "by-value")}
	before := len(ts.adopted)
	got = ids(value, value)
	if got[0] != "by-value" || got[1] == "by-value" || len(ts.adopted) != before+2 {
		t.Errorf("by value: ids %q, %d adopted more", got, len(ts.adopted)-before)
	}

	// Nor is an id used that MCP cannot carry, or that a task the server
	// started has.
	for _, id := range []string{"", "bad\xff"} {
		if got := ids(newFakeTask(t, id)); got[0] == id || got[0] == "" {
			t.Errorf("own id %q served as %q", id, got[0])
		}
	}
	local, err := ts.local.Start(context.Background(), func(context.Context) (agenttool.Result, error) {
		return agenttool.Text("local"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := ids(newFakeTask(t, local.ID())); got[0] == local.ID() {
		t.Errorf("a started task's id was taken")
	}
	if store.found() != 0 {
		t.Errorf("%d finds for tasks the server serves", store.found())
	}
}

// Ids one of which is a prefix of the other's keep their questions apart.
func TestOwnIDsThatArePrefixes(t *testing.T) {
	store := &taskStore{}
	ts, r := restarted(t, store)
	tasks := map[string]*answeringTask{}
	handles := map[string]agenttool.Task{}
	for id, key := range map[string]string{"a": "q1", "a/b": "q1", "x": "y/q1", "x/y": "q1"} {
		f := &answeringTask{fakeTask: newFakeTask(t, id), answers: map[string]agenttool.Answer{}}
		asking(f.fakeTask, key, id+" asks")
		tasks[id], store.tasks = f, mapWith(store.tasks, id, f)
		handles[id] = resume(t, r, id)
	}
	for id, task := range handles {
		st, err := task.State(context.Background())
		if err != nil || len(st.Questions) != 1 {
			t.Fatalf("%s: %+v %v", id, st, err)
		}
		for key, q := range st.Questions {
			if q.Message != id+" asks" {
				t.Errorf("%s is shown %q", id, q.Message)
			}
			if err := task.(agenttool.TaskAnswerer).Answer(context.Background(), key, agenttool.Answer{Action: agenttool.ActionAccept}); err != nil {
				t.Fatal(err)
			}
			if _, ok := tasks[id].got(key); !ok {
				t.Errorf("%s was not answered", id)
			}
		}
	}
	ts.forget("a")
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if _, ok := ts.asked["a/b"]["q1"]; !ok {
		t.Error("forgetting a took a/b's question with it")
	}
}

func mapWith(m map[string]agenttool.Task, id string, t agenttool.Task) map[string]agenttool.Task {
	if m == nil {
		m = map[string]agenttool.Task{}
	}
	m[id] = t
	return m
}

var oddIDs = []string{"a/b", " spaced ", "é:\n?#%2F+", "=?base64?eA==?="}

// Over Streamable HTTP an own id of any bytes crosses in Mcp-Name, and a
// task's output is read at a URI that names it.
func TestOddOwnIDs(t *testing.T) {
	for _, id := range oddIDs {
		t.Run(id, func(t *testing.T) {
			store := &taskStore{}
			fake := newFakeTask(t, id)
			store.put(printingTask{fake})
			serve := func() (*mcpclient.Remote, func()) {
				_, f := handing(t, TasksOptions{FindTask: store.find, KeepOutput: true}, func() agenttool.Task { return printingTask{fake} })
				hs := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return f.srv }, &sdk.StreamableHTTPOptions{Stateless: true}))
				r, err := mcpclient.Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: hs.URL, HTTPClient: &http.Client{Transport: mcpclient.TaskHeaders(nil)}}, mcpclient.WithTasks())
				if err != nil {
					t.Fatal(err)
				}
				return r, func() { _ = r.Close(); hs.Close() }
			}
			read := func(task agenttool.Task) {
				t.Helper()
				if st, err := task.State(context.Background()); err != nil || task.ID() != id || st.ID != id {
					t.Fatalf("id %q, state %+v %v", task.ID(), st, err)
				}
				out, ok := task.(agenttool.TaskOutput)
				if !ok {
					t.Fatal("no output")
				}
				if text, _, err := out.Output(context.Background(), 0); err != nil || string(text) != "printed by "+id {
					t.Errorf("output %q %v", text, err)
				}
			}
			r, stop := serve()
			read(callTask(t, r, "hand").Task)
			stop()
			r, stop = serve()
			defer stop()
			task := resume(t, r, id)
			read(task)
			fake.finish("done")
			taskEnd(t, task)
		})
	}
}

// printingTask is a task with output, which names it.
type printingTask struct{ *fakeTask }

func (p printingTask) Output(_ context.Context, since int64) ([]byte, int64, error) {
	text := "printed by " + p.id
	return []byte(text[min(since, int64(len(text))):]), int64(len(text)), nil
}

// The wire form of an own id's output URI, which an id of hex digits keeps
// as it was.
func TestOutputURIOfAHexID(t *testing.T) {
	ts, _ := handing(t, TasksOptions{KeepOutput: true}, nil)
	served, err := ts.adopt(printingTask{newFakeTask(t, "theirs")})
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(ts.outputMeta(served))
	if want := `{"` + TaskOutputMetaKey + `":"agenttool://tasks/` + served.ID() + `/output"}`; string(data) != want {
		t.Errorf("meta %s, want %s", data, want)
	}
}
