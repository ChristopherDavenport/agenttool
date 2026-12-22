package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/iotest"
	"time"

	"github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"golang.org/x/oauth2"

	"github.com/ChristopherDavenport/agenttool"
)

// Over Streamable HTTP and a protocol before 2026-07-28 the SDK's
// connection learns the session from the client: it then names the
// protocol version on every request and opens the standalone GET stream,
// on which the server says its tools changed. WithTasks must take none of
// that away.
func TestTasksOverOlderStreamableHTTPKeepsTheSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []Option
	}{
		{"without WithTasks", nil},
		{"with WithTasks", []Option{WithTasks()}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			schema := map[string]any{"type": "object"}
			noop := func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				return &sdk.CallToolResult{}, nil
			}
			srv := sdk.NewServer(&sdk.Implementation{Name: "older", Version: "0"}, nil)
			srv.AddTool(&sdk.Tool{Name: "first", InputSchema: schema}, noop)

			// A handler that keeps sessions serves no protocol from
			// 2026-07-28, so the client falls back to initialize.
			h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, nil)
			type request struct{ method, session, version string }
			var mu sync.Mutex
			var seen []request
			hs := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				seen = append(seen, request{r.Method, r.Header.Get("Mcp-Session-Id"), r.Header.Get("Mcp-Protocol-Version")})
				mu.Unlock()
				h.ServeHTTP(w, r)
			}))
			t.Cleanup(hs.Close)

			r, err := Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: hs.URL}, tc.opts...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = r.Close() })
			if v := r.Session().InitializeResult().ProtocolVersion; v >= "2026-07-28" {
				t.Fatalf("protocol %s, want one before 2026-07-28", v)
			}

			srv.AddTool(&sdk.Tool{Name: "second", InputSchema: schema}, noop)
			listed := false
			for deadline := time.Now().Add(3 * time.Second); !listed && time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				for _, tl := range r.Tools() {
					listed = listed || tl.Name() == "second"
				}
			}

			mu.Lock()
			defer mu.Unlock()
			// The requests with a session id are those after initialize.
			after := slices.DeleteFunc(slices.Clone(seen), func(q request) bool { return q.session == "" })
			var unnamed, gets int
			for _, q := range after {
				if q.version == "" {
					unnamed++
				}
				if q.method == http.MethodGet {
					gets++
				}
			}
			t.Logf("after initialize: %d requests, %d without Mcp-Protocol-Version, %d GET; tool added after connect listed: %v", len(after), unnamed, gets, listed)
			if len(after) == 0 || unnamed > 0 {
				t.Errorf("%d of %d requests after initialize carry no Mcp-Protocol-Version", unnamed, len(after))
			}
			if gets == 0 {
				t.Errorf("no standalone GET")
			}
			if !listed {
				t.Errorf("the tool added after connect is not listed")
			}
		})
	}
}

// seen is one request a test server got.
type seen struct {
	method, path, rpc string
	header            http.Header
	body              []byte
	length            int64
}

// requests records the requests a test server gets.
type requests struct {
	mu  sync.Mutex
	got []seen
}

// around records each request on its way to h.
func (rs *requests) around(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		var m struct {
			Method string `json:"method"`
		}
		_ = json.Unmarshal(body, &m)
		rs.mu.Lock()
		rs.got = append(rs.got, seen{r.Method, r.URL.Path, m.Method, r.Header.Clone(), body, r.ContentLength})
		rs.mu.Unlock()
		h.ServeHTTP(w, r)
	})
}

// all is the requests that carried the JSON-RPC method, or every one for "".
func (rs *requests) all(rpc string) []seen {
	rs.mu.Lock()
	defer rs.mu.Unlock()
	var out []seen
	for _, q := range rs.got {
		if rpc == "" || q.rpc == rpc {
			out = append(out, q)
		}
	}
	return out
}

// serve serves h until the test ends.
func serve(t *testing.T, h http.Handler) *httptest.Server {
	t.Helper()
	hs := httptest.NewServer(h)
	t.Cleanup(hs.Close)
	return hs
}

func streamable(srv *sdk.Server, o *sdk.StreamableHTTPOptions) http.Handler {
	return sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, o)
}

// overHTTP connects a remote that takes tasks and closes it with the test.
func overHTTP(t *testing.T, tr sdk.Transport, opts ...Option) *Remote {
	t.Helper()
	r, err := Connect(context.Background(), tr, append([]Option{WithTasks()}, opts...)...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Close() })
	return r
}

// byteAtATime reads every reply body a byte at a time.
var byteAtATime = roundTripFunc(func(r *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		res.Body = struct {
			io.Reader
			io.Closer
		}{iotest.OneByteReader(res.Body), res.Body}
	}
	return res, err
})

// Over every form a reply takes, a call taking tasks gets one, and a call
// taking none is answered in full.
func TestTasksOverStreamableHTTP(t *testing.T) {
	for _, tc := range []struct {
		name                         string
		json, stateless, resume, one bool
	}{
		{name: "event stream"},
		{name: "event stream a byte at a time", one: true},
		{name: "json", json: true},
		{name: "reply on a resumed stream", resume: true},
		{name: "2026-07-28 event stream", stateless: true},
		{name: "2026-07-28 json", stateless: true, json: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTasksFixture(t)
			if tc.resume {
				// Outermost: the stream is closed before the reply is made.
				f.srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
					return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
						if cr, ok := req.(*sdk.CallToolRequest); ok {
							cr.Extra.CloseSSEStream(sdk.CloseSSEStreamArgs{RetryAfter: 20 * time.Millisecond})
							time.Sleep(100 * time.Millisecond)
						}
						return next(ctx, method, req)
					}
				})
			}
			so := &sdk.StreamableHTTPOptions{JSONResponse: tc.json, Stateless: tc.stateless}
			if tc.resume {
				so.EventStore = sdk.NewMemoryEventStore(nil)
			}
			var rs requests
			hs := serve(t, rs.around(streamable(f.srv, so)))
			var base http.RoundTripper
			if tc.one {
				base = byteAtATime
			}
			r := overHTTP(t, &sdk.StreamableClientTransport{Endpoint: hs.URL, HTTPClient: &http.Client{Transport: TaskHeaders(base)}})
			if old := r.Session().InitializeResult().ProtocolVersion < "2026-07-28"; old == tc.stateless {
				t.Fatalf("protocol %s", r.Session().InitializeResult().ProtocolVersion)
			}

			res, err := slowTool(t, r).Execute(withTasks(context.Background()), agenttool.Call{ID: "a"})
			if err != nil || res.Task == nil || res.Output.Text != "slow is under way" {
				t.Fatalf("taking tasks: %+v %v", res, err)
			}
			<-f.sawCaps
			close(f.release)
			if st := waitDone(t, res.Task); st.Status != agenttool.TaskCompleted || st.Result.Output.Text != "slow is done" {
				t.Fatalf("task ended %+v", st)
			}
			plain, err := slowTool(t, r).Execute(context.Background(), agenttool.Call{ID: "b"})
			if err != nil || plain.Task != nil || plain.Output.Text != "slow is done" {
				t.Fatalf("taking none: %+v %v", plain, err)
			}
			// An older server reads the session's capabilities.
			if declared := <-f.sawCaps; declared == tc.stateless {
				t.Errorf("a call taking none declared the extension: %v", declared)
			}
			for _, q := range rs.all("tools/call") {
				if bytes.Contains(q.body, []byte(noTasksMetaKey)) || q.length != int64(len(q.body)) {
					t.Errorf("sent %d of %d: %s", len(q.body), q.length, q.body)
				}
			}
			resumed := slices.ContainsFunc(rs.all(""), func(q seen) bool { return q.method == http.MethodGet && q.header.Get("Last-Event-ID") != "" })
			if tc.resume && !resumed {
				t.Error("no stream was resumed")
			}
		})
	}
}

func TestTasksTransportLeavesTheCallersAlone(t *testing.T) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		t.Fatal(err)
	}
	next := TaskHeaders(nil)
	check := func(*http.Request, []*http.Request) error { return nil }
	hc := &http.Client{Transport: next, Timeout: time.Minute, Jar: jar, CheckRedirect: check}
	st := &sdk.StreamableClientTransport{Endpoint: "http://example.invalid", HTTPClient: hc, MaxRetries: 3, DisableStandaloneSSE: true}
	before, clientBefore := *st, hc.Transport

	got := taskReplies(st).(*sdk.StreamableClientTransport)
	again := taskReplies(st).(*sdk.StreamableClientTransport)
	if got == st || st.HTTPClient != hc || st.MaxRetries != before.MaxRetries || hc.Transport != clientBefore {
		t.Fatal("the caller's transport or client was changed")
	}
	c := got.HTTPClient
	if got.Endpoint != st.Endpoint || got.MaxRetries != 3 || !got.DisableStandaloneSSE || c.Timeout != time.Minute || c.Jar != jar ||
		reflect.ValueOf(c.CheckRedirect).Pointer() != reflect.ValueOf(check).Pointer() {
		t.Fatalf("the copy does not keep the rest: %+v %+v", got, c)
	}
	rt := c.Transport.(*tasksRoundTripper)
	if rt.next != next || rt.maxEvent != sdk.DefaultMaxEventSize {
		t.Fatalf("round tripper %+v", rt)
	}
	if rt.calls == again.HTTPClient.Transport.(*tasksRoundTripper).calls {
		t.Fatal("two connections share their calls")
	}

	def := taskReplies(&sdk.StreamableClientTransport{MaxEventSize: -1}).(*sdk.StreamableClientTransport)
	drt := def.HTTPClient.Transport.(*tasksRoundTripper)
	if def.HTTPClient == http.DefaultClient || http.DefaultClient.Transport != nil || drt.next != nil || drt.maxEvent != -1 {
		t.Fatalf("with no client: %+v %+v", def.HTTPClient, drt)
	}

	_, mem := sdk.NewInMemoryTransports()
	for _, other := range []sdk.Transport{mem, &sdk.LoggingTransport{Transport: st, Writer: io.Discard}} {
		if _, ok := taskReplies(other).(*tasksTransport); !ok {
			t.Errorf("%T is not wrapped", other)
		}
	}
}

// testAuth authorizes once asked to.
type testAuth struct{ authorized atomic.Bool }

func (a *testAuth) TokenSource(context.Context) (oauth2.TokenSource, error) {
	if !a.authorized.Load() {
		return nil, nil
	}
	return oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "granted"}), nil
}

func (a *testAuth) Authorize(_ context.Context, _ *http.Request, res *http.Response) error {
	a.authorized.Store(true)
	return res.Body.Close()
}

var _ auth.OAuthHandler = (*testAuth)(nil)

// A call sent a second time, after authorization or a redirect, goes
// rewritten as the first did, and its Mcp- headers agree with its body,
// which a server of 2026-07-28 checks.
func TestTasksCallSentAgainIsRewrittenAgain(t *testing.T) {
	for _, tc := range []struct {
		name  string
		oauth *testAuth
		// front answers in place of the server, or passes on to it.
		front func(h http.Handler) http.Handler
	}{
		{name: "after authorization", oauth: &testAuth{}, front: func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Mcp-Method") == "tools/call" && r.Header.Get("Authorization") != "Bearer granted" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				h.ServeHTTP(w, r)
			})
		}},
		{name: "after a redirect", front: func(h http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/mcp" {
					http.Redirect(w, r, "/mcp", http.StatusTemporaryRedirect)
					return
				}
				h.ServeHTTP(w, r)
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTasksFixture(t)
			f.srv.AddTool(&sdk.Tool{Name: "where", InputSchema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"region": map[string]any{"type": "string", "x-mcp-header": "Region"}},
			}}, func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(req.Params.Arguments)}}}, nil
			})
			var rs requests
			hs := serve(t, rs.around(tc.front(streamable(f.srv, &sdk.StreamableHTTPOptions{Stateless: true}))))
			st := &sdk.StreamableClientTransport{Endpoint: hs.URL}
			if tc.oauth != nil {
				st.OAuthHandler = tc.oauth
			}
			r := overHTTP(t, st)
			var where agenttool.Tool
			for _, tl := range r.Tools() {
				if tl.Name() == "where" {
					where = tl
				}
			}
			res, err := where.Execute(context.Background(), agenttool.Call{ID: "c", Args: json.RawMessage(`{"region":"a<&>b"}`)})
			if err != nil || !strings.Contains(res.Output.Text, "region") {
				t.Fatalf("%+v %v", res, err)
			}
			calls := rs.all("tools/call")
			if len(calls) != 2 {
				t.Fatalf("%d sends of the call", len(calls))
			}
			for _, q := range calls {
				if !bytes.Equal(q.body, calls[0].body) || q.length != int64(len(q.body)) || bytes.Contains(q.body, []byte(noTasksMetaKey)) || bytes.Contains(q.body, []byte(TasksExtension)) {
					t.Errorf("sent %d of %d: %s", len(q.body), q.length, q.body)
				}
				if q.header.Get("Mcp-Param-Region") == "" {
					t.Error("no Mcp-Param-Region")
				}
			}
		})
	}
}

// taskReply is a CreateTaskResult answering the call with id 1, over two
// lines.
var taskReply = []string{`{"jsonrpc":"2.0","id":1,"result":{"resultType":"task",`, `"taskId":"x"}}`}

// inPieces reads at most n bytes at a time.
type inPieces struct {
	r io.Reader
	n int
}

func (p inPieces) Read(b []byte) (int, error) { return p.r.Read(b[:min(len(b), p.n)]) }

// streamReply is an sseReply over inner, waiting for calls 1 and 2.
func streamReply(inner io.ReadCloser, maxEvent int) *sseReply {
	rt := &tasksRoundTripper{calls: newTaskCalls(), maxEvent: maxEvent}
	rt.calls.calls[int64(1)] = true
	rt.calls.calls[int64(2)] = true
	return &sseReply{inner: inner, rt: rt, ctx: context.Background()}
}

func rewritten(t *testing.T) string {
	t.Helper()
	rt := &tasksRoundTripper{calls: newTaskCalls()}
	rt.calls.calls[int64(1)] = true
	out, ok := rt.rewrite([]byte(strings.Join(taskReply, "\n")))
	if !ok || bytes.ContainsAny(out, "\r\n") || !bytes.Contains(out, []byte(TaskMetaKey)) {
		t.Fatalf("rewritten to %s", out)
	}
	return string(out)
}

// Only the data of an event answering a call with a task changes, whatever
// ends the lines and however the stream is cut into reads.
func TestTasksStreamRewrite(t *testing.T) {
	kept := []string{
		": ping", "",
		"event: message", "id: s_1", "retry: 50", `data: {"jsonrpc":"2.0",`, `data:  "method":"notifications/progress","params":{}}`, ": between", "",
		`data: {"jsonrpc":"2.0","id":9,"result":{"resultType":"task","taskId":"not ours"}}`, "",
		// The SDK takes no message from an event of another name.
		"event: other", `data: {"jsonrpc":"2.0","id":2,"result":{"resultType":"task","taskId":"y"}}`, "",
		"id: s_2", "data: ", "",
	}
	reply := []string{": before", "event: message", "id: s_3", "data: " + taskReply[0], "retry: 9", "data:" + taskReply[1], ": after", ""}
	answered := []string{": before", "event: message", "id: s_3", "data: " + rewritten(t), "retry: 9", ": after", ""}
	for name, eol := range map[string]string{"LF": "\n", "CRLF": "\r\n", "CR": "\r"} {
		text := func(lines ...[]string) string { return strings.Join(slices.Concat(lines...), eol) + eol }
		for _, n := range []int{1, 2, 7, 4096} {
			in, want := text(kept, reply, kept), text(kept, answered, kept)
			s := streamReply(io.NopCloser(inPieces{strings.NewReader(in), n}), 0)
			got, err := io.ReadAll(s)
			if err != nil || string(got) != want {
				t.Errorf("%s in %d: %v\n got %q\nwant %q", name, n, err, got, want)
			}
			if s.rt.calls.waiting(int64(1)) || !s.rt.calls.waiting(int64(2)) {
				t.Errorf("%s in %d: waiting %v", name, n, s.rt.calls.calls)
			}
		}
	}
}

// An event is passed on when it ends, with the stream still open.
func TestTasksStreamHoldsNothingBack(t *testing.T) {
	for name, eol := range map[string]string{"LF": "\n", "CRLF": "\r\n", "CR": "\r"} {
		t.Run(name, func(t *testing.T) {
			pr, pw := io.Pipe()
			s := streamReply(pr, 0)
			t.Cleanup(func() { _ = pw.Close() })
			got := make(chan string)
			go func() {
				defer close(got)
				b := make([]byte, 4096)
				for {
					n, err := s.Read(b)
					if n > 0 {
						got <- string(b[:n])
					}
					if err != nil {
						return
					}
				}
			}()
			for _, ev := range []struct{ in, want string }{
				{": ping" + eol + eol, ": ping" + eol + eol},
				{"data: " + taskReply[0] + eol + "data: " + taskReply[1] + eol + eol, "data: " + rewritten(t) + eol + eol},
				{"data: {}" + eol + eol, "data: {}" + eol + eol},
			} {
				go func() { _, _ = io.WriteString(pw, ev.in) }()
				var out string
				for len(out) < len(ev.want) {
					select {
					case p := <-got:
						out += p
					case <-time.After(3 * time.Second):
						t.Fatalf("held back: have %q of %q", out, ev.want)
					}
				}
				if out != ev.want {
					t.Fatalf("got %q, want %q", out, ev.want)
				}
			}
			_ = pw.Close()
			for range got {
			}
		})
	}
}

// An event over the bound goes on as it came, and the next is read again.
func TestTasksStreamEventOverTheBound(t *testing.T) {
	big := "data: {\"jsonrpc\":\"2.0\",\"id\":2,\"result\":{\"resultType\":\"task\",\"taskId\":\"" + strings.Repeat("y", 200) + "\"}}\n\n"
	small := "data: " + taskReply[0] + taskReply[1] + "\n\n"
	for _, n := range []int{1, 7, 4096} {
		s := streamReply(io.NopCloser(inPieces{strings.NewReader(big + small), n}), 120)
		got, err := io.ReadAll(s)
		if want := big + "data: " + rewritten(t) + "\n\n"; err != nil || string(got) != want {
			t.Errorf("in %d: %v\n got %q\nwant %q", n, err, got, want)
		}
	}
}

type closed struct {
	io.Reader
	n int
}

func (c *closed) Close() error { c.n++; return nil }

// A stream's end passes on what is left, as the SDK would read it, and
// keeps the call only if it can be resumed; Close closes the inner body.
func TestTasksStreamEnd(t *testing.T) {
	last := "id: s_1\ndata: " + taskReply[0] + taskReply[1]
	got, err := io.ReadAll(streamReply(io.NopCloser(strings.NewReader(last)), 0))
	if want := "id: s_1\ndata: " + rewritten(t); err != nil || string(got) != want {
		t.Errorf("at the end of the stream: %v %q", err, got)
	}
	cut := io.ErrUnexpectedEOF
	got, err = io.ReadAll(streamReply(io.NopCloser(io.MultiReader(strings.NewReader(last), iotest.ErrReader(cut))), 0))
	if !errors.Is(err, cut) || string(got) != last {
		t.Errorf("a cut event: %v %q", err, got)
	}
	for _, tc := range []struct {
		in     string
		resume bool
	}{{": ping\n\n", false}, {"id: s_1\n\n", true}} {
		inner := &closed{Reader: strings.NewReader(tc.in)}
		s := streamReply(inner, 0)
		s.call = int64(1)
		if _, err := io.ReadAll(s); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		if waiting := s.rt.calls.waiting(int64(1)); waiting != tc.resume || (s.rt.calls.resumed("s_1") != nil) != tc.resume || inner.n != 1 {
			t.Errorf("%q: waiting %v, resume %v, closed %d", tc.in, waiting, s.rt.calls.resume, inner.n)
		}
	}
}

// A reply over the transport's MaxEventSize fails as it does without the
// rewriting.
func TestTasksEventOverMaxEventSizeFailsTheSame(t *testing.T) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "big", Version: "0"}, nil)
	srv.AddTool(&sdk.Tool{Name: "big", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: strings.Repeat("x", 1<<16)}}}, nil
		})
	hs := serve(t, streamable(srv, &sdk.StreamableHTTPOptions{Stateless: true}))
	st := &sdk.StreamableClientTransport{Endpoint: hs.URL, MaxEventSize: 4096}
	for name, tr := range map[string]sdk.Transport{"without": st, "with": taskReplies(st)} {
		cs, err := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "0"}, nil).Connect(context.Background(), tr, nil)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_, err = cs.CallTool(ctx, &sdk.CallToolParams{Name: "big"})
		cancel()
		_ = cs.Close()
		if err == nil || !strings.Contains(err.Error(), "exceeded 4096 bytes") {
			t.Errorf("%s the rewriting: %v", name, err)
		}
	}
}

// Two calls in flight each get their own task, the later answered first.
func TestTasksCallsAnsweredInTheOtherOrder(t *testing.T) {
	for name, overWire := range map[string]bool{"over HTTP": true, "over a wrapped connection": false} {
		t.Run(name, func(t *testing.T) {
			f := newTasksFixture(t)
			close(f.release)
			f.srv.AddTool(&sdk.Tool{Name: "echo", InputSchema: map[string]any{"type": "object"}},
				func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
					return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(req.Params.Arguments)}}}, nil
				})
			arrived, second := make(chan struct{}), make(chan struct{})
			f.srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
				return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
					if cr, ok := req.(*sdk.CallToolRequest); ok && bytes.Contains(cr.Params.Arguments, []byte("first")) {
						close(arrived)
						<-second
					}
					return next(ctx, method, req)
				}
			})
			var r *Remote
			if overWire {
				hs := serve(t, streamable(f.srv, nil))
				r = overHTTP(t, &sdk.StreamableClientTransport{Endpoint: hs.URL})
			} else {
				r = f.connect(t, WithTasks())
			}
			var echo agenttool.Tool
			for _, tl := range r.Tools() {
				if tl.Name() == "echo" {
					echo = tl
				}
			}
			call := func(who string) agenttool.TaskState {
				res, err := echo.Execute(withTasks(context.Background()), agenttool.Call{ID: who, Args: json.RawMessage(`{"who":"` + who + `"}`)})
				if err != nil || res.Task == nil {
					t.Errorf("%s: %+v %v", who, res, err)
					return agenttool.TaskState{}
				}
				<-res.Task.Done()
				st, _ := res.Task.State(context.Background())
				return st
			}
			first := make(chan agenttool.TaskState)
			go func() { first <- call("first") }()
			<-arrived
			b := call("second")
			close(second)
			a := <-first
			for who, st := range map[string]agenttool.TaskState{"first": a, "second": b} {
				if st.Result == nil || !strings.Contains(st.Result.Output.Text, who) {
					t.Errorf("%s ended %+v", who, st)
				}
			}
		})
	}
}

func callCount(c *taskCalls) (waiting, resume int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls), len(c.resume)
}

func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("never: %s", what)
		}
	}
}

// capture keeps the connection its transport makes.
type capture struct {
	sdk.Transport
	conn sdk.Connection
}

func (c *capture) Connect(ctx context.Context) (sdk.Connection, error) {
	conn, err := c.Transport.Connect(ctx)
	c.conn = conn
	return conn, err
}

// However a call ends, the connection keeps nothing of it.
func TestTasksKeepNoEndedCall(t *testing.T) {
	// held is told the call has arrived; the tool then waits for it to end.
	held := make(chan struct{}, 8)
	release := make(chan struct{})
	newServer := func() *sdk.Server {
		srv := sdk.NewServer(&sdk.Implementation{Name: "ends", Version: "0"}, nil)
		add := func(name string, fn sdk.ToolHandler) {
			srv.AddTool(&sdk.Tool{Name: name, InputSchema: map[string]any{"type": "object"}}, fn)
		}
		add("ok", func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{}, nil
		})
		wait := func(ctx context.Context) {
			held <- struct{}{}
			select {
			case <-ctx.Done():
			case <-release:
			case <-time.After(10 * time.Second): // a failing test still ends
			}
		}
		add("hold", func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			wait(ctx)
			return &sdk.CallToolResult{}, nil
		})
		add("hold-closed", func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			// Long enough for the test to see the stream waiting.
			req.Extra.CloseSSEStream(sdk.CloseSSEStreamArgs{RetryAfter: 300 * time.Millisecond})
			if tok := req.Params.GetProgressToken(); tok != nil {
				// Said once the stream is resumed, which sends the reply's
				// headers.
				time.Sleep(600 * time.Millisecond)
				_ = req.Session.NotifyProgress(ctx, &sdk.ProgressNotificationParams{ProgressToken: tok, Progress: 1})
			}
			wait(ctx)
			return &sdk.CallToolResult{}, nil
		})
		return srv
	}
	t.Cleanup(func() { close(release) })
	client := func(t *testing.T, tr sdk.Transport) *sdk.ClientSession {
		t.Helper()
		cs, err := sdk.NewClient(&sdk.Implementation{Name: "c", Version: "0"}, nil).Connect(context.Background(), tr, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}
	call := func(cs *sdk.ClientSession, ctx context.Context, name string, meta ...sdk.Meta) <-chan error {
		done := make(chan error, 1)
		params := &sdk.CallToolParams{Name: name}
		if len(meta) > 0 {
			params.Meta = meta[0]
		}
		go func() {
			_, err := cs.CallTool(ctx, params)
			done <- err
		}()
		return done
	}
	// ends cancels a held call, when its stream waits to be resumed or, with
	// resumed, once it has been.
	ends := func(t *testing.T, cs *sdk.ClientSession, calls *taskCalls, name string, resumed bool) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var meta []sdk.Meta
		if resumed {
			meta = []sdk.Meta{{"progressToken": "p"}}
		}
		done := call(cs, ctx, name, meta...)
		<-held
		if name == "hold-closed" {
			toResume := func(want int) func() bool {
				return func() bool {
					_, n := callCount(calls)
					return n == want
				}
			}
			eventually(t, "a stream to resume", toResume(1))
			if resumed {
				eventually(t, "the stream resumed", toResume(0))
			}
		} else if n, _ := callCount(calls); n != 1 {
			t.Fatalf("%d calls waiting", n)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("%s: %v", name, err)
		}
		eventually(t, name+" forgotten", func() bool {
			n, r := callCount(calls)
			return n == 0 && r == 0
		})
	}
	empty := func(t *testing.T, calls *taskCalls, after string) {
		t.Helper()
		if n, r := callCount(calls); n != 0 || r != 0 {
			t.Fatalf("after %s: %d waiting, %d to resume", after, n, r)
		}
	}

	t.Run("over a wrapped connection", func(t *testing.T) {
		st, ct := sdk.NewInMemoryTransports()
		ss, err := newServer().Connect(context.Background(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ss.Close() })
		tr := &capture{Transport: taskReplies(ct)}
		cs := client(t, tr)
		calls := tr.conn.(*tasksConn).calls
		if err := <-call(cs, context.Background(), "ok"); err != nil {
			t.Fatal(err)
		}
		empty(t, calls, "a reply")
		ends(t, cs, calls, "hold", false)
	})

	t.Run("over HTTP", func(t *testing.T) {
		h := streamable(newServer(), &sdk.StreamableHTTPOptions{EventStore: sdk.NewMemoryEventStore(nil)})
		var fault atomic.Value
		fault.Store("")
		hs := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			body, _ := io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
			if bytes.Contains(body, []byte(`"tools/call"`)) {
				switch fault.Load() {
				case "refused":
					w.WriteHeader(http.StatusServiceUnavailable)
					return
				case "cut":
					panic(http.ErrAbortHandler)
				case "no reply":
					w.Header().Set("Content-Type", "text/event-stream")
					return
				}
			}
			h.ServeHTTP(w, r)
		}))
		tr := taskReplies(&sdk.StreamableClientTransport{Endpoint: hs.URL}).(*sdk.StreamableClientTransport)
		calls := tr.HTTPClient.Transport.(*tasksRoundTripper).calls
		cs := client(t, tr)
		if err := <-call(cs, context.Background(), "ok"); err != nil {
			t.Fatal(err)
		}
		empty(t, calls, "a reply")
		for _, f := range []string{"refused", "cut", "no reply"} {
			fault.Store(f)
			if err := <-call(cs, context.Background(), "ok"); err == nil {
				t.Fatalf("%s: no error", f)
			}
			empty(t, calls, f)
		}
		fault.Store("")
		ends(t, cs, calls, "hold", false)
		ends(t, cs, calls, "hold-closed", false)
		ends(t, cs, calls, "hold-closed", true)
		if err := <-call(cs, context.Background(), "ok"); err != nil {
			t.Fatal(err)
		}
		empty(t, calls, "a reply after those")
	})
}

// Against a server of 2026-07-28 the notification that a call was given up
// names its protocol version and method, as every request must.
func TestTasksCancelledNotificationHeaders(t *testing.T) {
	f := newTasksFixture(t)
	release := make(chan struct{})
	f.srv.AddTool(&sdk.Tool{Name: "hold", InputSchema: map[string]any{"type": "object"}},
		func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			select {
			case <-ctx.Done():
			case <-release:
			}
			return &sdk.CallToolResult{}, nil
		})
	var rs requests
	hs := serve(t, rs.around(streamable(f.srv, &sdk.StreamableHTTPOptions{Stateless: true})))
	t.Cleanup(func() { close(release) })
	r := overHTTP(t, &sdk.StreamableClientTransport{Endpoint: hs.URL})
	for _, tl := range r.Tools() {
		if tl.Name() != "hold" {
			continue
		}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if _, err := tl.Execute(ctx, agenttool.Call{ID: "c"}); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal(err)
		}
	}
	eventually(t, "the notification", func() bool { return len(rs.all("notifications/cancelled")) > 0 })
	q := rs.all("notifications/cancelled")[0]
	if v, m := q.header.Get("Mcp-Protocol-Version"), q.header.Get("Mcp-Method"); v != "2026-07-28" || m != "notifications/cancelled" {
		t.Fatalf("Mcp-Protocol-Version %q, Mcp-Method %q", v, m)
	}
}

// A restarted session over HTTP, on the same transport dialled again, is
// as the first was.
func TestTasksReconnectOverStreamableHTTP(t *testing.T) {
	release := make(chan struct{})
	close(release)
	srv := newTasksServer(t, release, make(chan bool, 16), withListChanged())
	var rs requests
	hs := serve(t, rs.around(streamable(srv, nil)))
	st := &sdk.StreamableClientTransport{Endpoint: hs.URL}
	r := overHTTP(t, st, WithReconnect(func(context.Context) (sdk.Transport, error) { return st, nil }))
	call := func() {
		t.Helper()
		res, err := slowTool(t, r).Execute(withTasks(context.Background()), agenttool.Call{ID: "c"})
		if err != nil || res.Task == nil {
			t.Fatalf("%+v %v", res, err)
		}
		if state := waitDone(t, res.Task); state.Status != agenttool.TaskCompleted {
			t.Fatalf("task ended %+v", state)
		}
	}
	call()
	first := r.current()
	for ss := range srv.Sessions() {
		_ = ss.Close()
	}
	select {
	case <-first.ended:
	case <-time.After(10 * time.Second):
		t.Fatal("the session did not end")
	}
	call()
	if r.current() == first || st.HTTPClient != nil {
		t.Fatal("no second session, or the caller's transport was changed")
	}
	srv.AddTool(&sdk.Tool{Name: "late", InputSchema: map[string]any{"type": "object"}},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{}, nil
		})
	eventually(t, "the tool added after the restart", func() bool {
		return slices.ContainsFunc(r.Tools(), func(tl agenttool.Tool) bool { return tl.Name() == "late" })
	})
	gets := map[string]bool{}
	for _, q := range rs.all("") {
		session := q.header.Get("Mcp-Session-Id")
		if session != "" && q.header.Get("Mcp-Protocol-Version") == "" {
			t.Errorf("%s %s without Mcp-Protocol-Version", q.method, q.rpc)
		}
		if q.method == http.MethodGet {
			gets[session] = true
		}
	}
	if len(gets) != 2 {
		t.Errorf("standalone streams of %d sessions", len(gets))
	}
}
