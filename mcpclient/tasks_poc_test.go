package mcpclient

// PoC: MCP Tasks (SEP-2663, io.modelcontextprotocol/tasks) over go-sdk
// v1.8.0, which has no Tasks support. Questions it answers:
//
//  1. Can a server built on the SDK answer tools/call with
//     resultType "task"? (receiving middleware returning our own Result)
//  2. What does the SDK client's CallTool do with such a reply?
//  3. Can a client get the task out anyway? (a Connection wrapper that
//     rewrites the reply before the SDK decodes it)
//  4. Do tasks/get and tasks/cancel work as custom methods?
//  5. Does a client that does not declare the extension still get a
//     plain result?

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	pocTasksExt   = "io.modelcontextprotocol/tasks"
	pocTaskMeta   = "io.modelcontextprotocol/tasks/created" // our client-side rewrite key
	pocTasksGet   = "tasks/get"
	pocTasksCncl  = "tasks/cancel"
	pocResultTask = "task"
)

// ---- wire ----

type pocTask struct {
	TaskID         string          `json:"taskId"`
	Status         string          `json:"status"`
	StatusMessage  string          `json:"statusMessage,omitempty"`
	CreatedAt      string          `json:"createdAt"`
	LastUpdatedAt  string          `json:"lastUpdatedAt"`
	TTLMs          *int64          `json:"ttlMs"`
	PollIntervalMs int64           `json:"pollIntervalMs,omitempty"`
	Result         json.RawMessage `json:"result,omitempty"`
	Error          json.RawMessage `json:"error,omitempty"`
}

// pocTaskResult is CreateTaskResult (resultType "task") and
// GetTaskResult (resultType "complete"): Result & Task.
type pocTaskResult struct {
	sdk.ResultBase
	ResultType string `json:"resultType"`
	pocTask
}

type pocTaskParams struct {
	sdk.ParamsBase
	TaskID string `json:"taskId"`
}

type pocEmptyResult struct {
	sdk.ResultBase
	ResultType string `json:"resultType"`
}

// ---- server ----

type pocServerTask struct {
	task   pocTask
	cancel context.CancelFunc
}

type pocStore struct {
	mu    sync.Mutex
	tasks map[string]*pocServerTask
}

func pocID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *pocStore) start(cancel context.CancelFunc) pocTask {
	ttl := int64(60_000)
	t := pocTask{TaskID: pocID(), Status: "working", CreatedAt: now(), TTLMs: &ttl, PollIntervalMs: 10}
	t.LastUpdatedAt = t.CreatedAt
	s.mu.Lock()
	s.tasks[t.TaskID] = &pocServerTask{task: t, cancel: cancel}
	s.mu.Unlock()
	return t
}

func (s *pocStore) finish(id string, ctx context.Context, res sdk.Result, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.tasks[id]
	st.task.LastUpdatedAt = now()
	switch {
	case ctx.Err() != nil:
		st.task.Status = "cancelled"
	case err != nil:
		st.task.Status = "failed"
		st.task.StatusMessage = err.Error()
		st.task.Error, _ = json.Marshal(map[string]any{"code": jsonrpc.CodeInternalError, "message": err.Error()})
	default:
		st.task.Status = "completed"
		st.task.Result, _ = json.Marshal(res)
	}
}

func (s *pocStore) get(id string) (pocTask, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.tasks[id]
	if !ok {
		return pocTask{}, false
	}
	return st.task, true
}

func declaresTasks(req *sdk.CallToolRequest) bool {
	caps := req.ClientCapabilities()
	if caps == nil {
		return false
	}
	_, ok := caps.Extensions[pocTasksExt]
	return ok
}

// pocServer serves "slow", which waits for release (or its context), and
// answers a client that declared Tasks with a task instead.
func pocServer(t *testing.T, release <-chan struct{}, sawCaps chan<- bool) (*sdk.Server, *pocStore) {
	caps := &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{}}
	caps.AddExtension(pocTasksExt, nil)
	srv := sdk.NewServer(&sdk.Implementation{Name: "poc-server", Version: "0"}, &sdk.ServerOptions{Capabilities: caps})
	srv.AddTool(&sdk.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			select {
			case <-release:
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "slow is done"}}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	store := &pocStore{tasks: map[string]*pocServerTask{}}

	srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			ctr, ok := req.(*sdk.CallToolRequest)
			if method != "tools/call" || !ok {
				return next(ctx, method, req)
			}
			declared := declaresTasks(ctr)
			select {
			case sawCaps <- declared:
			default:
			}
			if !declared {
				return next(ctx, method, req)
			}
			wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			task := store.start(cancel)
			go func() {
				res, err := next(wctx, method, req)
				store.finish(task.TaskID, wctx, res, err)
			}()
			return &pocTaskResult{ResultType: pocResultTask, pocTask: task}, nil
		}
	})

	if err := sdk.AddReceivingCustomMethod(srv, pocTasksGet, func(_ context.Context, _ *sdk.ServerSession, p *pocTaskParams) (*pocTaskResult, error) {
		task, ok := store.get(p.TaskID)
		if !ok {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Failed to retrieve task: Task not found"}
		}
		return &pocTaskResult{ResultType: "complete", pocTask: task}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := sdk.AddReceivingCustomMethod(srv, pocTasksCncl, func(_ context.Context, _ *sdk.ServerSession, p *pocTaskParams) (*pocEmptyResult, error) {
		store.mu.Lock()
		st, ok := store.tasks[p.TaskID]
		store.mu.Unlock()
		if !ok {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "task not found"}
		}
		st.cancel()
		return &pocEmptyResult{ResultType: "complete"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	return srv, store
}

// ---- client ----

// taskTransport wraps a transport so a tools/call reply with resultType
// "task" reaches the SDK as a complete CallToolResult carrying the task
// in _meta, which the SDK keeps. The SDK's resultType is unexported and
// knows only complete and input_required.
type taskTransport struct {
	inner   sdk.Transport
	rewrite bool
}

func (tt *taskTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	c, err := tt.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &taskConn{Connection: c, rewrite: tt.rewrite, calls: map[any]bool{}}, nil
}

type taskConn struct {
	sdk.Connection
	rewrite bool
	mu      sync.Mutex
	calls   map[any]bool
	raw     []json.RawMessage // tools/call replies as they came
}

func (c *taskConn) Write(ctx context.Context, m jsonrpc.Message) error {
	if r, ok := m.(*jsonrpc.Request); ok && r.Method == "tools/call" && r.ID.IsValid() {
		c.mu.Lock()
		c.calls[r.ID.Raw()] = true
		c.mu.Unlock()
	}
	return c.Connection.Write(ctx, m)
}

func (c *taskConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	m, err := c.Connection.Read(ctx)
	if err != nil {
		return m, err
	}
	r, ok := m.(*jsonrpc.Response)
	if !ok || r.Error != nil {
		return m, nil
	}
	c.mu.Lock()
	isCall := c.calls[r.ID.Raw()]
	delete(c.calls, r.ID.Raw())
	if isCall {
		c.raw = append(c.raw, append(json.RawMessage(nil), r.Result...))
	}
	c.mu.Unlock()
	if !isCall || !c.rewrite {
		return m, nil
	}
	var head struct {
		ResultType string `json:"resultType"`
	}
	if json.Unmarshal(r.Result, &head) != nil || head.ResultType != pocResultTask {
		return m, nil
	}
	body, err := json.Marshal(map[string]any{
		"resultType": "complete",
		"content":    []any{},
		"_meta":      map[string]json.RawMessage{pocTaskMeta: r.Result},
	})
	if err != nil {
		return nil, err
	}
	out := *r
	out.Result = body
	return &out, nil
}

func taskOf(res *sdk.CallToolResult) (pocTask, bool) {
	v, ok := res.Meta[pocTaskMeta]
	if !ok {
		return pocTask{}, false
	}
	b, _ := json.Marshal(v)
	var t pocTask
	return t, json.Unmarshal(b, &t) == nil && t.TaskID != ""
}

type pocSetup struct {
	cs      *sdk.ClientSession
	conn    *taskConn
	store   *pocStore
	release chan struct{}
	sawCaps chan bool
}

func pocConnect(t *testing.T, declare, rewrite bool) *pocSetup {
	t.Helper()
	ctx := context.Background()
	release := make(chan struct{})
	sawCaps := make(chan bool, 4)
	srv, store := pocServer(t, release, sawCaps)
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ss.Close() })

	caps := &sdk.ClientCapabilities{}
	if declare {
		caps.AddExtension(pocTasksExt, nil)
	}
	cli := sdk.NewClient(&sdk.Implementation{Name: "poc-client", Version: "0"}, &sdk.ClientOptions{Capabilities: caps})
	if err := sdk.AddSendingCustomMethod[*pocTaskParams, *pocTaskResult](cli, pocTasksGet); err != nil {
		t.Fatal(err)
	}
	if err := sdk.AddSendingCustomMethod[*pocTaskParams, *pocEmptyResult](cli, pocTasksCncl); err != nil {
		t.Fatal(err)
	}
	tt := &taskTransport{inner: ct, rewrite: rewrite}
	cs, err := cli.Connect(ctx, tt, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	// The SDK keeps the conn private; reach ours through a call.
	return &pocSetup{cs: cs, store: store, release: release, sawCaps: sawCaps, conn: nil}
}

// pocConnectHTTP is pocConnect over Streamable HTTP, recording the
// Mcp-Method and Mcp-Name headers of each POST.
func pocConnectHTTP(t *testing.T) (*pocSetup, func() [][2]string) {
	t.Helper()
	ctx := context.Background()
	release := make(chan struct{})
	sawCaps := make(chan bool, 4)
	srv, store := pocServer(t, release, sawCaps)
	var mu sync.Mutex
	var seen [][2]string
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{Stateless: true})
	hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			mu.Lock()
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			var m struct {
				Method string `json:"method"`
			}
			_ = json.Unmarshal(body, &m)
			seen = append(seen, [2]string{"body=" + m.Method + " version=" + r.Header.Get("Mcp-Protocol-Version") + " Mcp-Method=" + r.Header.Get("Mcp-Method"), r.Header.Get("Mcp-Name")})
			mu.Unlock()
		}
		h.ServeHTTP(w, r)
	}))
	t.Cleanup(hs.Close)
	caps := &sdk.ClientCapabilities{}
	caps.AddExtension(pocTasksExt, nil)
	cli := sdk.NewClient(&sdk.Implementation{Name: "poc-client", Version: "0"}, &sdk.ClientOptions{Capabilities: caps})
	if err := sdk.AddSendingCustomMethod[*pocTaskParams, *pocTaskResult](cli, pocTasksGet); err != nil {
		t.Fatal(err)
	}
	if err := sdk.AddSendingCustomMethod[*pocTaskParams, *pocEmptyResult](cli, pocTasksCncl); err != nil {
		t.Fatal(err)
	}
	cs, err := cli.Connect(ctx, &taskTransport{inner: &sdk.StreamableClientTransport{Endpoint: hs.URL}, rewrite: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	return &pocSetup{cs: cs, store: store, release: release, sawCaps: sawCaps}, func() [][2]string {
		mu.Lock()
		defer mu.Unlock()
		return append([][2]string(nil), seen...)
	}
}

func pocPoll(ctx context.Context, cs *sdk.ClientSession, id string) (pocTask, error) {
	for {
		res, err := sdk.CallCustomMethod[*pocTaskParams, *pocTaskResult](ctx, cs, pocTasksGet, &pocTaskParams{TaskID: id})
		if err != nil {
			return pocTask{}, err
		}
		switch res.Status {
		case "completed", "failed", "cancelled":
			return res.pocTask, nil
		}
		select {
		case <-ctx.Done():
			return pocTask{}, ctx.Err()
		case <-time.After(time.Duration(max(res.PollIntervalMs, 5)) * time.Millisecond):
		}
	}
}

func TestTasksPOC(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	t.Run("without the rewrite the SDK client loses the task", func(t *testing.T) {
		p := pocConnect(t, true, false)
		res, err := p.cs.CallTool(ctx, &sdk.CallToolParams{Name: "slow", Arguments: map[string]any{}})
		close(p.release)
		if err != nil {
			t.Logf("FINDING: SDK CallTool on a task reply returns error: %v", err)
			return
		}
		b, _ := json.Marshal(res)
		t.Logf("FINDING: SDK CallTool on a task reply returns no error; decoded result: %s", b)
		if _, ok := taskOf(res); ok {
			t.Fatal("task id survived without the rewrite?")
		}
	})

	t.Run("a declaring client gets a task, polls it to completed", func(t *testing.T) {
		p := pocConnect(t, true, true)
		start := time.Now()
		res, err := p.cs.CallTool(ctx, &sdk.CallToolParams{Name: "slow", Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if declared := <-p.sawCaps; !declared {
			t.Fatal("server did not see the client's tasks extension in its per-request capabilities")
		}
		task, ok := taskOf(res)
		if !ok {
			t.Fatalf("no task in result: %+v", res)
		}
		t.Logf("tools/call returned in %v with task %s status %s", time.Since(start), task.TaskID, task.Status)
		if task.Status != "working" {
			t.Fatalf("status %q", task.Status)
		}
		close(p.release)
		done, err := pocPoll(ctx, p.cs, task.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if done.Status != "completed" {
			t.Fatalf("status %q: %s", done.Status, done.StatusMessage)
		}
		var final sdk.CallToolResult
		if err := json.Unmarshal(done.Result, &final); err != nil {
			t.Fatalf("result %s: %v", done.Result, err)
		}
		if len(final.Content) != 1 || final.Content[0].(*sdk.TextContent).Text != "slow is done" {
			t.Fatalf("final result %s", done.Result)
		}
		t.Logf("completed; result %s", done.Result)
	})

	t.Run("tasks/cancel ends the work", func(t *testing.T) {
		p := pocConnect(t, true, true)
		res, err := p.cs.CallTool(ctx, &sdk.CallToolParams{Name: "slow", Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		task, ok := taskOf(res)
		if !ok {
			t.Fatal("no task")
		}
		if _, err := sdk.CallCustomMethod[*pocTaskParams, *pocEmptyResult](ctx, p.cs, pocTasksCncl, &pocTaskParams{TaskID: task.TaskID}); err != nil {
			t.Fatal(err)
		}
		done, err := pocPoll(ctx, p.cs, task.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if done.Status != "cancelled" {
			t.Fatalf("status %q", done.Status)
		}
	})

	t.Run("an unknown task id is invalid params", func(t *testing.T) {
		p := pocConnect(t, true, true)
		_, err := sdk.CallCustomMethod[*pocTaskParams, *pocTaskResult](ctx, p.cs, pocTasksGet, &pocTaskParams{TaskID: "nope"})
		var we *jsonrpc.Error
		if !errors.As(err, &we) || we.Code != jsonrpc.CodeInvalidParams {
			t.Fatalf("err %v", err)
		}
	})

	t.Run("over Streamable HTTP the work outlives the request", func(t *testing.T) {
		p, headers := pocConnectHTTP(t)
		res, err := p.cs.CallTool(ctx, &sdk.CallToolParams{Name: "slow", Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		task, ok := taskOf(res)
		if !ok {
			t.Fatalf("no task: %+v", res)
		}
		time.Sleep(50 * time.Millisecond) // the tools/call request is long over
		if st, _ := p.store.get(task.TaskID); st.Status != "working" {
			t.Fatalf("work did not outlive its request: %q %s", st.Status, st.StatusMessage)
		}
		close(p.release)
		done, err := pocPoll(ctx, p.cs, task.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		if done.Status != "completed" {
			t.Fatalf("status %q: %s", done.Status, done.StatusMessage)
		}
		for _, h := range headers() {
			t.Logf("FINDING: POST %s Mcp-Name=%q", h[0], h[1])
		}
	})

	t.Run("a client without the extension gets a plain result", func(t *testing.T) {
		p := pocConnect(t, false, true)
		close(p.release)
		res, err := p.cs.CallTool(ctx, &sdk.CallToolParams{Name: "slow", Arguments: map[string]any{}})
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := taskOf(res); ok {
			t.Fatal("got a task")
		}
		if len(res.Content) != 1 {
			t.Fatalf("result %+v", res)
		}
	})
}
