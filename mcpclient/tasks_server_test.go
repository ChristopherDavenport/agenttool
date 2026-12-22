package mcpclient

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// A hand-written MCP Tasks server for the client tests. It is built on
// the SDK, which has no Tasks support, and shares no code with the
// client's binding, so the tests check the binding against the wire
// format rather than against itself.

// testTask is the wire Task.
type testTask struct {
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

// testTaskResult is CreateTaskResult (resultType "task") and
// GetTaskResult (resultType "complete"): Result & Task.
type testTaskResult struct {
	sdk.ResultBase
	ResultType string `json:"resultType"`
	testTask
}

type testTaskParams struct {
	sdk.ParamsBase
	TaskID string `json:"taskId"`
}

type testEmptyResult struct {
	sdk.ResultBase
	ResultType string `json:"resultType"`
}

type testServerTask struct {
	task   testTask
	cancel context.CancelFunc
}

type testTaskStore struct {
	mu    sync.Mutex
	tasks map[string]*testServerTask
}

func testTaskID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func testNow() string { return time.Now().UTC().Format(time.RFC3339Nano) }

func (s *testTaskStore) start(cancel context.CancelFunc) testTask {
	ttl := int64(60_000)
	t := testTask{TaskID: testTaskID(), Status: "working", CreatedAt: testNow(), TTLMs: &ttl, PollIntervalMs: 10}
	t.LastUpdatedAt = t.CreatedAt
	s.mu.Lock()
	s.tasks[t.TaskID] = &testServerTask{task: t, cancel: cancel}
	s.mu.Unlock()
	return t
}

func (s *testTaskStore) finish(ctx context.Context, id string, res sdk.Result, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st := s.tasks[id]
	st.task.LastUpdatedAt = testNow()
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

func (s *testTaskStore) get(id string) (testTask, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.tasks[id]
	if !ok {
		return testTask{}, false
	}
	return st.task, true
}

func (s *testTaskStore) cancel(id string) bool {
	s.mu.Lock()
	st, ok := s.tasks[id]
	s.mu.Unlock()
	if ok {
		st.cancel()
	}
	return ok
}

func declaresTasks(req *sdk.CallToolRequest) bool {
	caps := req.ClientCapabilities()
	if caps == nil {
		return false
	}
	_, ok := caps.Extensions[TasksExtension]
	return ok
}

// tasksServerOption changes what newTasksServer does.
type tasksServerOption func(*tasksServerConfig)

type tasksServerConfig struct {
	alwaysTask  bool
	listChanged bool
}

// withAlwaysTask makes every tools/call a task, whether or not its caller
// declared Tasks. A client that takes no tasks has the extension stripped
// from its requests, so this is how a test gets a task answered to a
// caller that waits for it inline.
func withAlwaysTask() tasksServerOption {
	return func(c *tasksServerConfig) { c.alwaysTask = true }
}

// withListChanged has the server say when its tools change.
func withListChanged() tasksServerOption {
	return func(c *tasksServerConfig) { c.listChanged = true }
}

// newTasksServer serves "slow", which waits for release (or its
// context), and answers a client that declared Tasks with a task
// instead. Each call reports on sawCaps whether it declared Tasks.
func newTasksServer(t *testing.T, release <-chan struct{}, sawCaps chan<- bool, opts ...tasksServerOption) *sdk.Server {
	t.Helper()
	var cfg tasksServerConfig
	for _, o := range opts {
		o(&cfg)
	}
	caps := &sdk.ServerCapabilities{Tools: &sdk.ToolCapabilities{ListChanged: cfg.listChanged}}
	caps.AddExtension(TasksExtension, nil)
	srv := sdk.NewServer(&sdk.Implementation{Name: "tasks-test-server", Version: "0"}, &sdk.ServerOptions{Capabilities: caps})
	srv.AddTool(&sdk.Tool{Name: "slow", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			select {
			case <-release:
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "slow is done"}}}, nil
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		})
	store := &testTaskStore{tasks: map[string]*testServerTask{}}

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
			if !declared && !cfg.alwaysTask {
				return next(ctx, method, req)
			}
			wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			task := store.start(cancel)
			go func() {
				res, err := next(wctx, method, req)
				store.finish(wctx, task.TaskID, res, err)
			}()
			return &testTaskResult{ResultType: "task", testTask: task}, nil
		}
	})

	if err := sdk.AddReceivingCustomMethod(srv, TasksGetMethod, func(_ context.Context, _ *sdk.ServerSession, p *testTaskParams) (*testTaskResult, error) {
		task, ok := store.get(p.TaskID)
		if !ok {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "Failed to retrieve task: Task not found"}
		}
		return &testTaskResult{ResultType: "complete", testTask: task}, nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := sdk.AddReceivingCustomMethod(srv, TasksCancelMethod, func(_ context.Context, _ *sdk.ServerSession, p *testTaskParams) (*testEmptyResult, error) {
		if !store.cancel(p.TaskID) {
			return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "task not found"}
		}
		return &testEmptyResult{ResultType: "complete"}, nil
	}); err != nil {
		t.Fatal(err)
	}
	return srv
}
