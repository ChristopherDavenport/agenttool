package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

// The tools served as tasks, each through agenttool.RunAsTask.
func taskTools(release <-chan struct{}) []agenttool.Tool {
	immediate := agenttool.Text("under way")
	return []agenttool.Tool{
		agenttool.NewFunc("slow", "waits for release", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTask(ctx, immediate, func(ctx context.Context) (agenttool.Result, error) {
				agenttool.SetTaskMessage(ctx, "waiting")
				select {
				case <-release:
					return agenttool.Text("slow is done"), nil
				case <-ctx.Done():
					return agenttool.Result{}, ctx.Err()
				}
			})
		}),
		agenttool.NewFunc("fails", "a tool error", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTask(ctx, immediate, func(context.Context) (agenttool.Result, error) {
				return agenttool.Result{}, errors.New("disk on fire")
			})
		}),
		agenttool.NewFunc("partial", "a tool error with a record", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTask(ctx, immediate, func(context.Context) (agenttool.Result, error) {
				return agenttool.Result{Details: partialRecord{Done: 3}}, errors.New("stopped at 3")
			})
		}),
		agenttool.NewFunc("panics", "a failed task", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTask(ctx, immediate, func(context.Context) (agenttool.Result, error) {
				panic("boom")
			})
		}),
		agenttool.NewFunc("asks", "asks for a name", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTask(ctx, immediate, func(ctx context.Context) (agenttool.Result, error) {
				ask, ok := agenttool.ElicitorFrom(ctx)
				if !ok {
					return agenttool.Result{}, errors.New("no elicitor")
				}
				a, err := ask(ctx, agenttool.Elicitation{
					Message: "your name?",
					Schema:  json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
				})
				if err != nil {
					return agenttool.Result{}, err
				}
				if a.Action != agenttool.ActionAccept {
					return agenttool.Text("no name: " + string(a.Action)), nil
				}
				var v struct{ Name string }
				_ = json.Unmarshal(a.Content, &v)
				return agenttool.Text("hello " + v.Name), nil
			})
		}),
	}
}

// partialRecord is what a failing task's work returns beside its error.
type partialRecord struct {
	Done int `json:"done"`
}

func (partialRecord) RecordNS() string { return "test:partial" }

type tasksFixture struct {
	srv     *sdk.Server
	ts      *TaskServer
	release chan struct{}
}

func newTasksFixture(t *testing.T) *tasksFixture {
	t.Helper()
	release := make(chan struct{})
	srv, err := NewServer("tasks", "0", taskTools(release)...)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := AddTasks(srv, TasksOptions{PollInterval: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return &tasksFixture{srv: srv, ts: ts, release: release}
}

func (f *tasksFixture) connect(t *testing.T, opts ...mcpclient.Option) *mcpclient.Remote {
	t.Helper()
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := f.srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	r, err := mcpclient.Connect(ctx, ct, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

func remoteTool(t *testing.T, r *mcpclient.Remote, name string) agenttool.Tool {
	t.Helper()
	for _, tl := range r.Tools() {
		if strings.HasSuffix(tl.Name(), name) {
			return tl
		}
	}
	t.Fatalf("no tool %s", name)
	return nil
}

func harnessCtx() context.Context {
	return agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
}

func callTask(t *testing.T, r *mcpclient.Remote, name string) agenttool.Result {
	t.Helper()
	res, err := remoteTool(t, r, name).Execute(harnessCtx(), agenttool.Call{ID: "c1", Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Task == nil {
		t.Fatalf("%s: no task: %+v", name, res)
	}
	return res
}

func taskEnd(t *testing.T, task agenttool.Task) agenttool.TaskState {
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

func TestTaskCompletes(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "slow")
	if res.Output.Text != "under way" {
		t.Fatalf("immediate %q", res.Output.Text)
	}
	st, err := res.Task.State(context.Background())
	if err != nil || st.Status != agenttool.TaskWorking || st.Message != "waiting" {
		t.Fatalf("state %+v %v", st, err)
	}
	close(f.release)
	st = taskEnd(t, res.Task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || st.Result.Output.String() != "slow is done" {
		t.Fatalf("end %+v", st)
	}
}

func TestTaskToolErrorIsCompletedWithAnError(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	st := taskEnd(t, callTask(t, r, "fails").Task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || !strings.Contains(st.Result.Output.String(), "disk on fire") {
		t.Fatalf("end %+v", st)
	}
	// On the wire it is isError with the error's own text.
	gt, _ := f.ts.Tasks().Get(st.ID)
	gst, _ := gt.State(context.Background())
	var ctr sdk.CallToolResult
	if err := json.Unmarshal(f.ts.wire(gst, true).Result, &ctr); err != nil || !ctr.IsError || ctr.Content[0].(*sdk.TextContent).Text != "disk on fire" {
		t.Fatalf("wire result %+v %v", ctr, err)
	}
}

// TestTaskErrorWithItsRecordOverMCP: a task whose work returns a record
// beside its error ends completed with the error. On the wire, tasks/get
// says isError with the record in the result's _meta, and the client's
// end carries the record too.
func TestTaskErrorWithItsRecordOverMCP(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "partial")
	st := taskEnd(t, res.Task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || !strings.Contains(st.Result.Output.String(), "stopped at 3") {
		t.Fatalf("end %+v", st)
	}
	if rec, err := agenttool.RecordOf(st.Result.Details); err != nil || rec == nil || rec.NS != "test:partial" || string(rec.Data) != `{"done":3}` {
		t.Fatalf("client record %+v, %v", rec, err)
	}

	ctr := f.getOverMCP(t, res.Task.ID())
	if !ctr.IsError {
		t.Errorf("tasks/get result is not isError: %+v", ctr)
	}
	if len(ctr.Content) != 1 || ctr.Content[0].(*sdk.TextContent).Text != "stopped at 3" {
		t.Errorf("content %+v, want the error text", ctr.Content)
	}
	rec, ok := ctr.Meta[RecordMetaKey].(map[string]any)
	if !ok || rec["ns"] != "test:partial" || rec["data"] != `{"done":3}` {
		t.Errorf("record meta %+v, want the partial record", ctr.Meta[RecordMetaKey])
	}
}

// TestTaskCallCarriesItsRecordOverMCP: the record a tool returns beside the
// task it hands back is the client's Details, as that of a plain result is.
func TestTaskCallCarriesItsRecordOverMCP(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	tool := agenttool.NewFunc("begins", "hands back a task and a record", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		imm := agenttool.Text("under way")
		imm.Details = partialRecord{Done: 1}
		return agenttool.RunAsTask(ctx, imm, func(ctx context.Context) (agenttool.Result, error) {
			select {
			case <-release:
			case <-ctx.Done():
			}
			return agenttool.Text("done"), nil
		})
	})
	srv, err := NewServer("records", "0", tool)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AddTasks(srv, TasksOptions{PollInterval: 100 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	res := callTask(t, (&tasksFixture{srv: srv}).connect(t, mcpclient.WithTasks()), "begins")
	if res.Output.Text != "under way" {
		t.Errorf("immediate %q", res.Output.Text)
	}
	if rec, err := agenttool.RecordOf(res.Details); err != nil || rec == nil || rec.NS != "test:partial" || string(rec.Data) != `{"done":1}` {
		t.Errorf("record %+v, %v", rec, err)
	}
}

// getOverMCP is the result of tasks/get for task id, read from a raw client
// that declares the extension, as a client that takes tasks does.
func (f *tasksFixture) getOverMCP(t *testing.T, id string) sdk.CallToolResult {
	t.Helper()
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := f.srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })
	c := sdk.NewClient(&sdk.Implementation{Name: "raw", Version: "0"}, nil)
	if err := sdk.AddSendingCustomMethod[*taskParams, *taskResult](c, TasksGetMethod); err != nil {
		t.Fatal(err)
	}
	cs, err := c.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	caps := map[string]any{"extensions": map[string]any{TasksExtension: map[string]any{}}}
	got, err := sdk.CallCustomMethod[*taskParams, *taskResult](ctx, cs, TasksGetMethod, &taskParams{
		ParamsBase: sdk.ParamsBase{Meta: sdk.Meta{sdk.MetaKeyClientCapabilities: caps}},
		TaskID:     id,
	})
	if err != nil {
		t.Fatal(err)
	}
	var ctr sdk.CallToolResult
	if err := json.Unmarshal(got.Result, &ctr); err != nil {
		t.Fatal(err)
	}
	return ctr
}

// TestDirectTaskErrorIsIsErrorOverMCP: a task started on the server's own
// store, not by a tool under a tools/call, whose work returns an error is
// served by tasks/get as isError with its record, as one a tool started is.
func TestDirectTaskErrorIsIsErrorOverMCP(t *testing.T) {
	f := newTasksFixture(t)
	task, err := f.ts.Tasks().Start(context.Background(), func(context.Context) (agenttool.Result, error) {
		return agenttool.Result{Details: partialRecord{Done: 3}}, errors.New("stopped at 3")
	})
	if err != nil {
		t.Fatal(err)
	}
	st := taskEnd(t, task)
	if st.Status != agenttool.TaskCompleted || st.Err == nil {
		t.Fatalf("end %+v, want completed with its error", st)
	}
	ctr := f.getOverMCP(t, task.ID())
	if !ctr.IsError {
		t.Errorf("tasks/get result is not isError: %+v", ctr)
	}
	if len(ctr.Content) != 1 || ctr.Content[0].(*sdk.TextContent).Text != "stopped at 3" {
		t.Errorf("content %+v, want the error text", ctr.Content)
	}
	rec, ok := ctr.Meta[RecordMetaKey].(map[string]any)
	if !ok || rec["ns"] != "test:partial" || rec["data"] != `{"done":3}` {
		t.Errorf("record meta %+v, want the partial record", ctr.Meta[RecordMetaKey])
	}
}

// TestInlineWaitOnAFailedTaskIsAnError: a tool that runs its work as a
// task of its own store, called by a client that takes no tasks, has the
// server wait for the task. A task that ended with an error is isError on
// the wire with the record in _meta, as tasks/get says it, and the client
// reads it as the failed call it is.
func TestInlineWaitOnAFailedTaskIsAnError(t *testing.T) {
	owned := agenttool.NewFunc("owned", "runs its work as a task of its own store", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		own := agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})
		return agenttool.RunAsTask(own, agenttool.Text("under way"), func(context.Context) (agenttool.Result, error) {
			return agenttool.Result{Details: partialRecord{Done: 3}}, errors.New("stopped at 3")
		})
	})
	srv, err := NewServer("owned", "0", owned)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	r, err := mcpclient.Connect(ctx, ct)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	res, err := remoteTool(t, r, "owned").Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(`{}`)})
	if err == nil || !strings.Contains(err.Error(), "stopped at 3") {
		t.Fatalf("err = %v, want the task's error", err)
	}
	if rec, rerr := agenttool.RecordOf(res.Details); rerr != nil || rec == nil || rec.NS != "test:partial" || string(rec.Data) != `{"done":3}` {
		t.Fatalf("record %+v, %v; want the partial record the task kept", rec, rerr)
	}
}

func TestTaskPanicIsFailed(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	st := taskEnd(t, callTask(t, r, "panics").Task)
	var te *mcpclient.TaskError
	if st.Status != agenttool.TaskFailed || !errors.As(st.Err, &te) || te.Code != jsonrpc.CodeInternalError || !strings.Contains(te.Message, "boom") {
		t.Fatalf("end %+v", st)
	}
}

// The question goes through the task: the client reads it in
// inputRequests and answers it with tasks/update.
func TestTaskInputRequiredAnsweredThroughTheClient(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "asks")
	var st agenttool.TaskState
	deadline := time.Now().Add(5 * time.Second)
	for {
		var err error
		st, err = res.Task.State(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if st.Status == agenttool.TaskInputRequired || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st.Status != agenttool.TaskInputRequired || len(st.Questions) != 1 {
		t.Fatalf("state %+v", st)
	}
	var key string
	for k, q := range st.Questions {
		key = k
		if q.Message != "your name?" || !strings.Contains(string(q.Schema), `"name"`) {
			t.Fatalf("question %+v", q)
		}
	}
	ans, ok := res.Task.(agenttool.TaskAnswerer)
	if !ok {
		t.Fatal("the client's task is no TaskAnswerer")
	}
	if err := ans.Answer(context.Background(), key, agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`{"name":"Alice"}`)}); err != nil {
		t.Fatal(err)
	}
	st = taskEnd(t, res.Task)
	if st.Status != agenttool.TaskCompleted || st.Result.Output.String() != "hello Alice" {
		t.Fatalf("end %+v", st)
	}
}

// An answer that does not fit its form is a cancel by rule.
func TestTaskAnswerThatDoesNotFitIsACancel(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "asks")
	deadline := time.Now().Add(5 * time.Second)
	var st agenttool.TaskState
	for st.Status != agenttool.TaskInputRequired && time.Now().Before(deadline) {
		st, _ = res.Task.State(context.Background())
		time.Sleep(20 * time.Millisecond)
	}
	for k := range st.Questions {
		if err := res.Task.(agenttool.TaskAnswerer).Answer(context.Background(), k, agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`{"name":7}`)}); err != nil {
			t.Fatal(err)
		}
	}
	st = taskEnd(t, res.Task)
	if st.Status != agenttool.TaskCompleted || st.Result.Output.String() != "no name: cancel" {
		t.Fatalf("end %+v", st)
	}
}

func TestTaskCancel(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "slow")
	if err := res.Task.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := taskEnd(t, res.Task); st.Status != agenttool.TaskCancelled {
		t.Fatalf("end %+v", st)
	}
}

// A caller that takes no tasks gets the whole result in the call.
func TestTaskNotDeclaredRunsInTheCall(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	go func() { time.Sleep(50 * time.Millisecond); close(f.release) }()
	res, err := remoteTool(t, r, "slow").Execute(context.Background(), agenttool.Call{ID: "c1", Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if res.Task != nil || res.Output.String() != "slow is done" {
		t.Fatalf("result %+v", res)
	}
}

func TestTaskUnknownIDIsLost(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	_, err := r.ResumeTask(context.Background(), "nope")
	if !errors.Is(err, agenttool.ErrTaskLost) {
		t.Fatalf("err %v", err)
	}
}

func TestTaskResumeFindsTheTask(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "slow")
	r2 := f.connect(t, mcpclient.WithTasks())
	again, err := r2.ResumeTask(context.Background(), res.Task.ID())
	if err != nil {
		t.Fatal(err)
	}
	close(f.release)
	if st := taskEnd(t, again); st.Status != agenttool.TaskCompleted {
		t.Fatalf("end %+v", st)
	}
}

// tasks/get from a client that did not declare the extension.
func TestTaskMethodsNeedTheExtension(t *testing.T) {
	f := newTasksFixture(t)
	st, ct := sdk.NewInMemoryTransports()
	ss, err := f.srv.Connect(context.Background(), st, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ss.Close() }()
	c := sdk.NewClient(&sdk.Implementation{Name: "plain", Version: "0"}, nil)
	if err := sdk.AddSendingCustomMethod[*taskParams, *taskResult](c, TasksGetMethod); err != nil {
		t.Fatal(err)
	}
	cs, err := c.Connect(context.Background(), ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cs.Close() }()
	_, err = sdk.CallCustomMethod[*taskParams, *taskResult](context.Background(), cs, TasksGetMethod, &taskParams{TaskID: "x"})
	var we *jsonrpc.Error
	if !errors.As(err, &we) || we.Code != TasksCodeMissingCapability {
		t.Fatalf("err %v", err)
	}
	if init := cs.InitializeResult(); init == nil || init.Capabilities.Extensions[TasksExtension] == nil {
		t.Fatalf("the extension is not advertised: %+v", init)
	}
}

// TestAFlaggedResultIsServedAsIsError: a Result with IsError set and no Go
// error beside it is isError on the wire, in place and as a task's end.
func TestAFlaggedResultIsServedAsIsError(t *testing.T) {
	flagged := agenttool.Result{Output: agenttool.Text("Error: exit 3").Output, IsError: true}
	t.Run("inline", func(t *testing.T) {
		tool := agenttool.NewFunc("flagged", "returns an error result", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
			return flagged, nil
		})
		srv, err := NewServer("flagged", "0", tool)
		if err != nil {
			t.Fatal(err)
		}
		ctx := context.Background()
		st, ct := sdk.NewInMemoryTransports()
		ss, err := srv.Connect(ctx, st, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ss.Close() })
		c := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "0"}, nil)
		cs, err := c.Connect(ctx, ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "flagged", Arguments: map[string]any{}})
		if err != nil || !res.IsError {
			t.Fatalf("result %+v, err %v, want isError", res, err)
		}
	})
	t.Run("task", func(t *testing.T) {
		f := newTasksFixture(t)
		task, err := f.ts.Tasks().Start(context.Background(), func(context.Context) (agenttool.Result, error) {
			return flagged, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if st := taskEnd(t, task); st.Status != agenttool.TaskCompleted || st.Err != nil {
			t.Fatalf("end %+v", st)
		}
		if ctr := f.getOverMCP(t, task.ID()); !ctr.IsError {
			t.Errorf("tasks/get result is not isError: %+v", ctr)
		}
	})
}
