package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// The server is newTasksServer (tasks_server_test.go), with an
// immediate response added to each CreateTaskResult.

type tasksFixture struct {
	srv     *sdk.Server
	release chan struct{}
	sawCaps chan bool
}

func newTasksFixture(t *testing.T) *tasksFixture {
	t.Helper()
	release := make(chan struct{})
	sawCaps := make(chan bool, 16)
	srv := newTasksServer(t, release, sawCaps)
	// Added last, so outermost: it sees the CreateTaskResult.
	srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			res, err := next(ctx, method, req)
			if tr, ok := res.(*testTaskResult); ok && tr != nil && tr.ResultType == "task" {
				tr.Meta = sdk.Meta{ImmediateResponseMetaKey: "slow is under way"}
			}
			return res, err
		}
	})
	return &tasksFixture{srv: srv, release: release, sawCaps: sawCaps}
}

func (f *tasksFixture) connect(t *testing.T, opts ...Option) *Remote {
	t.Helper()
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := f.srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	r, err := Connect(ctx, ct, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func slowTool(t *testing.T, r *Remote) agenttool.Tool {
	t.Helper()
	for _, tl := range r.Tools() {
		if tl.Name() == "slow" {
			return tl
		}
	}
	t.Fatal("no slow tool")
	return nil
}

func withTasks(ctx context.Context) context.Context {
	return agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})
}

func waitDone(t *testing.T, task agenttool.Task) agenttool.TaskState {
	t.Helper()
	select {
	case <-task.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("Done not closed")
	}
	st, err := task.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func TestTasksCallReturnsATask(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, WithTasks())
	start := time.Now()
	res, err := slowTool(t, r).Execute(withTasks(context.Background()), agenttool.Call{Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !<-f.sawCaps {
		t.Fatal("the server did not see the extension on the call")
	}
	if res.Task == nil {
		t.Fatalf("no task: %+v", res)
	}
	if res.Output.Text != "slow is under way" {
		t.Fatalf("immediate output %q", res.Output.Text)
	}
	t.Logf("returned in %v with task %s", time.Since(start), res.Task.ID())
	st, err := res.Task.State(context.Background())
	if err != nil || st.Status != agenttool.TaskWorking {
		t.Fatalf("state %+v %v", st, err)
	}
	select {
	case <-res.Task.Done():
		t.Fatal("done before the work was")
	default:
	}
	close(f.release)
	st = waitDone(t, res.Task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || st.Result.Output.Text != "slow is done" {
		t.Fatalf("final %+v", st)
	}
	if _, ok := st.Result.Details.(*sdk.CallToolResult); !ok {
		t.Fatalf("final details %T", st.Result.Details)
	}
}

// failingToolCall calls a tool that fails with a record, from a client
// that takes no tasks. With alwaysTask the server answers the call with a
// task, which the client waits for inline; without, the call is answered
// in place.
func failingToolCall(t *testing.T, alwaysTask bool) (agenttool.Result, error) {
	t.Helper()
	var opts []tasksServerOption
	if alwaysTask {
		opts = append(opts, withAlwaysTask())
	}
	srv := newTasksServer(t, make(chan struct{}), make(chan bool, 16), opts...)
	srv.AddTool(&sdk.Tool{Name: "fail", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{
				IsError: true,
				Content: []sdk.Content{&sdk.TextContent{Text: "disk on fire"}},
				Meta:    sdk.Meta{RecordMetaKey: map[string]any{"ns": "test:partial", "data": `{"done":3}`}},
			}, nil
		})
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	// WithTasks, with no harness taking tasks on the call: the client marks
	// the call as one that takes none.
	r, err := Connect(ctx, ct, WithTasks())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	for _, tl := range r.Tools() {
		if tl.Name() == "fail" {
			return tl.Execute(context.Background(), agenttool.Call{ID: "c1", Args: json.RawMessage(`{}`)})
		}
	}
	t.Fatal("no fail tool")
	return agenttool.Result{}, nil
}

// TestAFailedToolIsTheSameAsATaskOrInPlace: a failed call that the server
// answers with a task, which the client waits for inline, gives the same
// Go values as the same call answered in place: the same error, and the
// same result with the record as its Details.
func TestAFailedToolIsTheSameAsATaskOrInPlace(t *testing.T) {
	inPlace, errInPlace := failingToolCall(t, false)
	asTask, errTask := failingToolCall(t, true)
	if errInPlace == nil || !strings.Contains(errInPlace.Error(), "disk on fire") {
		t.Fatalf("in place: err = %v, want the tool's error", errInPlace)
	}
	if errTask == nil || errTask.Error() != errInPlace.Error() {
		t.Fatalf("as a task: err = %v, want the same error as in place (%v)", errTask, errInPlace)
	}
	if !inPlace.IsError || !asTask.IsError {
		t.Errorf("IsError: in place %v, as a task %v, want both set", inPlace.IsError, asTask.IsError)
	}
	// The SDK result a RemoteRecord keeps differs by the serverInfo the SDK
	// adds to a response's _meta on the wire, which a stored result does not
	// carry, so the record is compared by what the tool wrote.
	if !reflect.DeepEqual(asTask.Output, inPlace.Output) || asTask.Terminate != inPlace.Terminate || asTask.Task != nil || inPlace.Task != nil {
		t.Errorf("as a task: result %#v, want the in-place result %#v", asTask, inPlace)
	}
	a, aok := asTask.Details.(RemoteRecord)
	b, bok := inPlace.Details.(RemoteRecord)
	if !aok || !bok || a.NS != b.NS || string(a.Data) != string(b.Data) || a.Result == nil || !a.Result.IsError {
		t.Errorf("as a task: details %#v, want the in-place record %#v", asTask.Details, inPlace.Details)
	}
}

func TestTasksCancel(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, WithTasks())
	res, err := slowTool(t, r).Execute(withTasks(context.Background()), agenttool.Call{})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	if err := res.Task.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := waitDone(t, res.Task); st.Status != agenttool.TaskCancelled {
		t.Fatalf("final %+v", st)
	}
}

func TestTasksResumeFromASecondConnection(t *testing.T) {
	f := newTasksFixture(t)
	first := f.connect(t, WithTasks())
	res, err := slowTool(t, first).Execute(withTasks(context.Background()), agenttool.Call{})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	id := res.Task.ID()
	_ = first.Close()
	// The first remote's handle stops following the task, which is not
	// the task's end: it keeps the last status it saw, detached.
	if st := waitDone(t, res.Task); st.Status.Terminal() || !errors.Is(st.Err, agenttool.ErrTaskDetached) || !errors.Is(st.Err, ErrClosed) {
		t.Fatalf("closed remote's handle %+v", st)
	}

	second := f.connect(t, WithTasks())
	task, err := agenttool.ResumeTaskOf(context.Background(), slowTool(t, second), agenttool.Background{ID: id})
	if err != nil {
		t.Fatal(err)
	}
	if task.ID() != id {
		t.Fatalf("id %q", task.ID())
	}
	close(f.release)
	if st := waitDone(t, task); st.Status != agenttool.TaskCompleted || st.Result.Output.Text != "slow is done" {
		t.Fatalf("resumed %+v", st)
	}
	if _, err := agenttool.ResumeTaskOf(context.Background(), slowTool(t, second), agenttool.Background{ID: "nope"}); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Fatalf("unknown id: %v", err)
	}
	plain := f.connect(t)
	if _, err := agenttool.ResumeTaskOf(context.Background(), slowTool(t, plain), agenttool.Background{ID: id}); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Fatalf("without WithTasks: %v", err)
	}
}

func TestTasksWithoutWithTasksIsPlain(t *testing.T) {
	f := newTasksFixture(t)
	close(f.release)
	r := f.connect(t)
	res, err := slowTool(t, r).Execute(withTasks(context.Background()), agenttool.Call{})
	if err != nil {
		t.Fatal(err)
	}
	if <-f.sawCaps {
		t.Fatal("extension declared")
	}
	if res.Task != nil || res.Output.Text != "slow is done" {
		t.Fatalf("%+v", res)
	}
}

func TestTasksCallerWithoutTasksIsPlain(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, WithTasks())
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(f.release)
	}()
	res, err := slowTool(t, r).Execute(context.Background(), agenttool.Call{})
	if err != nil {
		t.Fatal(err)
	}
	declared := <-f.sawCaps
	t.Logf("protocol %s; extension declared on the call: %v", r.Session().InitializeResult().ProtocolVersion, declared)
	if declared {
		t.Fatal("a call whose caller takes no tasks declared the extension")
	}
	if res.Task != nil || res.Output.Text != "slow is done" {
		t.Fatalf("%+v", res)
	}
}

func TestTasksCallerWithoutTasksOnAnOldProtocolWaits(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, WithTasks(), func(o *options) { o.protocolVersion = "2025-11-25" })
	go func() {
		time.Sleep(50 * time.Millisecond)
		close(f.release)
	}()
	res, err := slowTool(t, r).Execute(context.Background(), agenttool.Call{})
	if err != nil {
		t.Fatal(err)
	}
	declared := <-f.sawCaps
	t.Logf("protocol %s; extension seen by the server: %v", r.Session().InitializeResult().ProtocolVersion, declared)
	if res.Task != nil || res.Output.Text != "slow is done" {
		t.Fatalf("%+v", res)
	}
}

func TestTasksMcpNameOverStatelessHTTP(t *testing.T) {
	f := newTasksFixture(t)
	type post struct{ method, name string }
	var mu sync.Mutex
	var seen []post
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return f.srv }, &sdk.StreamableHTTPOptions{Stateless: true})
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var m struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(body, &m)
			mu.Lock()
			seen = append(seen, post{m.Method, r.Header.Get("Mcp-Name")})
			mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	hc := &http.Client{Transport: TaskHeaders(nil)}
	r, err := Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: hs.URL, HTTPClient: hc}, WithTasks())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	res, err := slowTool(t, r).Execute(withTasks(context.Background()), agenttool.Call{})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	id := res.Task.ID()
	time.Sleep(150 * time.Millisecond) // at least one poll while working
	close(f.release)
	if st := waitDone(t, res.Task); st.Status != agenttool.TaskCompleted {
		t.Fatalf("final %+v", st)
	}
	if err := res.Task.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	got := map[string]int{}
	for _, p := range seen {
		switch p.method {
		case TasksGetMethod, TasksCancelMethod:
			if p.name != id {
				t.Errorf("%s Mcp-Name %q, want %q", p.method, p.name, id)
			}
			got[p.method]++
		case "tools/call":
			t.Logf("tools/call Mcp-Name %q", p.name)
		}
	}
	t.Logf("tasks requests with Mcp-Name: %v", got)
	if got[TasksGetMethod] == 0 || got[TasksCancelMethod] == 0 {
		t.Fatalf("seen %v", seen)
	}
}

func TestTasksStateOf(t *testing.T) {
	failed := stateOf(wireTask{TaskID: "a", Status: "failed", StatusMessage: "boom", Error: json.RawMessage(`{"code":-32603,"message":"internal"}`)})
	var te *TaskError
	if failed.Status != agenttool.TaskFailed || !errors.As(failed.Err, &te) || te.Code != -32603 {
		t.Fatalf("failed %+v", failed)
	}
	asked := stateOf(wireTask{TaskID: "b", Status: "input_required", InputRequests: map[string]json.RawMessage{
		"k1": json.RawMessage(`{"method":"elicitation/create","params":{"mode":"form","message":"name?","requestedSchema":{"type":"object","properties":{"n":{"type":"string"}}}}}`),
		"k2": json.RawMessage(`{"method":"sampling/createMessage","params":{}}`),
	}})
	if asked.Status != agenttool.TaskInputRequired || len(asked.Questions) != 1 || asked.Questions["k1"].Message != "name?" || len(asked.Questions["k1"].Schema) == 0 {
		t.Fatalf("input required %+v", asked)
	}
	errRes := stateOf(wireTask{TaskID: "c", Status: "completed", Result: json.RawMessage(`{"content":[{"type":"text","text":"no"}],"isError":true}`)})
	if errRes.Status != agenttool.TaskCompleted || errRes.Result == nil || errRes.Result.Output.Text != "Error: no" {
		t.Fatalf("tool error %+v", errRes)
	}
}

// TestStateOfMarksAnErrorResult: a completed task whose result is isError
// reads as completed with an error result, flagged; one whose result is
// not, is not.
func TestStateOfMarksAnErrorResult(t *testing.T) {
	for _, tc := range []struct {
		name    string
		result  string
		isError bool
	}{
		{"isError", `{"isError":true,"content":[{"type":"text","text":"exit 3"}]}`, true},
		{"success", `{"content":[{"type":"text","text":"fine"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := stateOf(wireTask{TaskID: "t1", Status: "completed", Result: json.RawMessage(tc.result)})
			if st.Status != agenttool.TaskCompleted || st.Result == nil {
				t.Fatalf("state %+v", st)
			}
			if st.Result.IsError != tc.isError || (st.Err != nil) != tc.isError {
				t.Errorf("IsError = %v, Err = %v, want error: %v", st.Result.IsError, st.Err, tc.isError)
			}
		})
	}
}
