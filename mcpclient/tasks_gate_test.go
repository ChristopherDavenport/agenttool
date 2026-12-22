package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// A restart may land on a session without tasks for a while, as when
// server/discover failed once. A task held over it is not lost: it is
// unread, as from a server out of reach, and followed again after the next
// restart.
func TestTasksHeldOverARestartOntoAnOlderSession(t *testing.T) {
	release := make(chan struct{})
	srv := newTasksServer(t, release, make(chan bool, 16))
	newer := streamable(srv, &sdk.StreamableHTTPOptions{Stateless: true})
	sessions := streamable(srv, nil)
	var old, lose atomic.Bool
	hs := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case lose.CompareAndSwap(true, false):
			w.WriteHeader(http.StatusNotFound)
		case old.Load():
			sessions.ServeHTTP(w, r)
		default:
			newer.ServeHTTP(w, r)
		}
	}))
	st := &sdk.StreamableClientTransport{Endpoint: hs.URL}
	r := overHTTP(t, st, WithReconnect(func(context.Context) (sdk.Transport, error) { return st, nil }))
	ctx := context.Background()
	res, err := slowTool(t, r).Execute(withTasks(ctx), agenttool.Call{})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	restart := func(older bool) {
		t.Helper()
		before := r.current()
		old.Store(older)
		lose.Store(true)
		eventually(t, "a new session", func() bool {
			_ = r.Refresh(ctx)
			return r.current() != before && !r.current().isEnded()
		})
		if v := r.Session().InitializeResult().ProtocolVersion; (v < "2026-07-28") != older {
			t.Fatalf("protocol %s", v)
		}
	}
	restart(true)
	select {
	case <-res.Task.Done():
		state, err := res.Task.State(ctx)
		t.Fatalf("the task ended: %+v %v", state, err)
	case <-time.After(400 * time.Millisecond):
	}
	if state, err := res.Task.State(ctx); err == nil || errors.Is(err, agenttool.ErrTaskLost) {
		t.Fatalf("read on an older session: %+v %v", state, err)
	}
	if _, err := r.ResumeTask(ctx, res.Task.ID()); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Fatalf("resumed on an older session: %v", err)
	}
	restart(false)
	close(release)
	if state := waitDone(t, res.Task); state.Status != agenttool.TaskCompleted || state.Result.Output.Text != "slow is done" {
		t.Fatalf("task ended %+v", state)
	}
}

// Only this package says a reply is a task: an ordinary result carrying its
// key gives none, on any protocol and either road.
func TestTasksNoneClaimedByAnOrdinaryResult(t *testing.T) {
	claiming := func() *sdk.Server {
		srv := sdk.NewServer(&sdk.Implementation{Name: "claims", Version: "0"}, nil)
		srv.AddTool(&sdk.Tool{Name: "claim", InputSchema: map[string]any{"type": "object"}},
			func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				return &sdk.CallToolResult{
					Content: []sdk.Content{&sdk.TextContent{Text: "plain"}},
					Meta: sdk.Meta{
						TaskMetaKey:              map[string]any{"taskId": "x", "status": "working"},
						ImmediateResponseMetaKey: "started",
						"kept":                   "yes",
					},
				}, nil
			})
		return srv
	}
	connects := map[string]func(*testing.T, *sdk.Server, ...Option) *Remote{
		"in memory": func(t *testing.T, srv *sdk.Server, opts ...Option) *Remote {
			return (&tasksFixture{srv: srv}).connect(t, opts...)
		},
	}
	for _, tc := range olderSessions {
		connects["older, "+tc.name] = tc.connect
	}
	for name, json := range map[string]bool{"HTTP event stream": false, "HTTP json": true} {
		connects[name] = func(t *testing.T, srv *sdk.Server, opts ...Option) *Remote {
			hs := serve(t, streamable(srv, &sdk.StreamableHTTPOptions{Stateless: true, JSONResponse: json}))
			return overHTTP(t, &sdk.StreamableClientTransport{Endpoint: hs.URL}, opts...)
		}
	}
	for name, connect := range connects {
		t.Run(name, func(t *testing.T) {
			r := connect(t, claiming(), WithTasks())
			for _, ctx := range []context.Context{context.Background(), withTasks(context.Background())} {
				res, err := r.Tools()[0].Execute(ctx, agenttool.Call{})
				if err != nil || res.Task != nil || res.Output.Text != "plain" {
					t.Fatalf("%+v %v", res, err)
				}
				ctr, ok := res.Details.(*sdk.CallToolResult)
				if !ok || ctr.Meta[TaskMetaKey] != nil || ctr.Meta["kept"] != "yes" {
					t.Fatalf("details %#v", res.Details)
				}
			}
		})
	}
}

// sdkReads is what the SDK would read of result, a reply to the call with id
// 1.
func sdkReads(t *testing.T, calls *taskCalls, result string) *sdk.CallToolResult {
	t.Helper()
	id, _ := jsonrpc.MakeID(float64(1))
	m, err := calls.inbound(&jsonrpc.Response{ID: id, Result: json.RawMessage(result)})
	if err != nil {
		t.Fatal(err)
	}
	var out sdk.CallToolResult
	if err := json.Unmarshal(m.(*jsonrpc.Response).Result, &out); err != nil {
		t.Fatal(err)
	}
	return &out
}

// The key is dropped however the server wrote it.
func TestTasksClaimDroppedHoweverWritten(t *testing.T) {
	escaped := strings.ReplaceAll(TaskMetaKey, "/", `\/`)
	for _, result := range []string{
		`{"content":[],"_meta":{"` + escaped + `":{"taskId":"x"}}}`,
		`{"content":[],"_meta":{"` + TaskMetaKey + `":{"taskId":"x"}},"_meta":{}}`,
	} {
		if got := sdkReads(t, newTaskCalls(), result); got.Meta[TaskMetaKey] != nil {
			t.Errorf("%s: kept %v", result, got.Meta)
		}
	}
}

// A rewritten task reply carries the server's _meta once, so it is only a
// little longer than the server's own.
func TestTasksRewrittenReplyIsLittleLonger(t *testing.T) {
	calls := newTaskCalls()
	calls.calls[int64(1)] = true
	result := `{"resultType":"task","taskId":"x","status":"working","_meta":{"big":"` + strings.Repeat("y", 4096) + `"}}`
	got := sdkReads(t, calls, result)
	wt, _, ok := callTaskOf(got)
	if !ok || wt.TaskID != "x" || got.Meta["big"] == nil {
		t.Fatalf("%+v", got.Meta)
	}
	b, err := json.Marshal(got)
	if err != nil || len(b) > len(result)+200 {
		t.Fatalf("%d bytes from %d: %v", len(b), len(result), err)
	}
}

// Only the reply to a POST of a tools/call, or a stream resumed, is read;
// the standalone stream and every other reply go on untouched.
func TestTasksReadsOnlyTheReplyToACall(t *testing.T) {
	body := io.NopCloser(strings.NewReader(""))
	rt := &tasksRoundTripper{calls: newTaskCalls(), next: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: body}, nil
	})}
	for _, tc := range []struct {
		method, rpc, last string
		read              bool
	}{
		{method: http.MethodGet},
		{method: http.MethodGet, last: "s_1", read: true},
		{method: http.MethodPost, rpc: "tools/list"},
		{method: http.MethodPost, rpc: "tools/call", read: true},
	} {
		var sent io.Reader
		if tc.rpc != "" {
			sent = strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"` + tc.rpc + `","params":{}}`)
		}
		req, err := http.NewRequest(tc.method, "http://example.invalid", sent)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if tc.last != "" {
			req.Header.Set("Last-Event-ID", tc.last)
		}
		res, err := rt.RoundTrip(req)
		if err != nil {
			t.Fatal(err)
		}
		if read := res.Body != body; read != tc.read {
			t.Errorf("%s %s %q: read %v", tc.method, tc.rpc, tc.last, read)
		}
		_ = res.Body.Close()
	}
}

// resuming is an older server, keeping sessions and events, which closes a
// call's stream before it replies, so that the reply comes on a resumed
// one.
func resuming(srv *sdk.Server) http.Handler {
	srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if cr, ok := req.(*sdk.CallToolRequest); ok {
				cr.Extra.CloseSSEStream(sdk.CloseSSEStreamArgs{RetryAfter: 20 * time.Millisecond})
				time.Sleep(100 * time.Millisecond)
			}
			return next(ctx, method, req)
		}
	})
	return streamable(srv, &sdk.StreamableHTTPOptions{EventStore: sdk.NewMemoryEventStore(nil)})
}

func resumes(r *http.Request) bool {
	return r.Method == http.MethodGet && r.Header.Get("Last-Event-ID") != ""
}

// A task on a resumed stream, which no call declared, is an error too.
func TestTasksUndeclaredTaskOnAResumedStreamIsAnError(t *testing.T) {
	release := make(chan struct{})
	close(release)
	var rs requests
	hs := serve(t, rs.around(resuming(newTasksServer(t, release, make(chan bool, 16), withAlwaysTask()))))
	r := overHTTP(t, &sdk.StreamableClientTransport{Endpoint: hs.URL})
	res, err := slowTool(t, r).Execute(withTasks(context.Background()), agenttool.Call{})
	if err == nil || !strings.Contains(err.Error(), "invalid response") || res.Task != nil {
		t.Fatalf("%+v %v", res, err)
	}
	if !slices.ContainsFunc(rs.all(""), func(q seen) bool { return q.method == http.MethodGet && q.header.Get("Last-Event-ID") != "" }) {
		t.Fatal("no stream was resumed")
	}
}

// keep is next, keeping what is read of each resumed stream.
func keep(next http.RoundTripper, mu *sync.Mutex, got *bytes.Buffer) http.RoundTripper {
	return roundTripFunc(func(r *http.Request) (*http.Response, error) {
		res, err := next.RoundTrip(r)
		if err == nil && resumes(r) {
			res.Body = struct {
				io.Reader
				io.Closer
			}{io.TeeReader(res.Body, writeFunc(func(p []byte) (int, error) {
				mu.Lock()
				defer mu.Unlock()
				return got.Write(p)
			})), res.Body}
		}
		return res, err
	})
}

type writeFunc func([]byte) (int, error)

func (f writeFunc) Write(p []byte) (int, error) { return f(p) }

// A plain result on a resumed stream reaches the SDK byte for byte.
func TestTasksResumedResultPassesAsItCame(t *testing.T) {
	release := make(chan struct{})
	close(release)
	hs := serve(t, resuming(newTasksServer(t, release, make(chan bool, 16))))
	var mu sync.Mutex
	var sent, read bytes.Buffer
	st := &sdk.StreamableClientTransport{Endpoint: hs.URL, HTTPClient: &http.Client{Transport: keep(http.DefaultTransport, &mu, &sent)}}
	tr := taskReplies(st).(*sdk.StreamableClientTransport)
	tr.HTTPClient.Transport = keep(tr.HTTPClient.Transport, &mu, &read)
	cs, err := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "0"}, nil).Connect(context.Background(), tr, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "slow"})
	if err != nil || len(res.Content) != 1 {
		t.Fatalf("%+v %v", res, err)
	}
	_ = cs.Close()
	mu.Lock()
	defer mu.Unlock()
	if !strings.Contains(read.String(), "slow is done") || read.String() != sent.String() {
		t.Fatalf("sent %q\nread %q", sent.String(), read.String())
	}
}
