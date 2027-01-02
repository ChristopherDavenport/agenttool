package mcpserver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// saysKey is the idempotency key of the call, as the call has it and as
// the context does.
func saysKey(ctx context.Context, call agenttool.Call) agenttool.Result {
	on, _ := agenttool.CallFrom(ctx)
	return agenttool.Text(fmt.Sprintf("%q %q", call.IdempotencyKey, on.IdempotencyKey))
}

// keyTool answers with its call's idempotency key, after asking when asks
// is set.
func keyTool(asks bool) agenttool.Tool {
	return agenttool.NewFunc("deploy", "says its call's key", nil, func(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
		if asks {
			ask, ok := agenttool.ElicitorFrom(ctx)
			if !ok {
				return agenttool.Result{}, errors.New("no elicitor")
			}
			if _, err := ask(ctx, confirm); err != nil {
				return agenttool.Result{}, err
			}
		}
		return saysKey(ctx, call), nil
	}, replay(agenttool.ReplayKeyed))
}

// sentKeys records what each tools/call s receives has under
// idempotencyKeyMetaKey, "none" without it.
func sentKeys(s *sdk.Server) func() []string {
	var mu sync.Mutex
	var sent []string
	s.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if method == "tools/call" {
				got := "none"
				if v, ok := req.GetParams().GetMeta()[idempotencyKeyMetaKey]; ok {
					got = fmt.Sprint(v)
				}
				mu.Lock()
				sent = append(sent, got)
				mu.Unlock()
			}
			return next(ctx, method, req)
		}
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), sent...)
	}
}

func deployKeyed(t *testing.T, s *mcpclient.Remote, ctx context.Context, key string) (agenttool.Result, error) {
	t.Helper()
	tl, ok := agenttool.Set(s.Tools()).Lookup("deploy")
	if !ok {
		t.Fatal("no deploy tool")
	}
	return tl.Execute(ctx, agenttool.Call{ID: "call_1", Args: json.RawMessage(`{}`), IdempotencyKey: key})
}

// TestIdempotencyKeyCrosses: a call's key reaches the served tool when
// the host takes the server's claims, and is not sent otherwise.
func TestIdempotencyKeyCrosses(t *testing.T) {
	const key = "run_1/call_1"
	claims := []mcpclient.Option{mcpclient.WithClaims()}
	for _, tc := range []struct {
		name string
		opts []mcpclient.Option
		// plain serves the tool without the facts capability.
		plain bool
		key   string
		sent  string
		says  string
	}{
		{name: "claims", opts: claims, key: key, sent: key, says: `"run_1/call_1" "run_1/call_1"`},
		{name: "claims and hints", opts: []mcpclient.Option{mcpclient.WithClaims(), mcpclient.WithFactsHints()}, key: key, sent: key, says: `"run_1/call_1" "run_1/call_1"`},
		{name: "a call without a key", opts: claims, sent: "none", says: `"" ""`},
		{name: "no claims", key: key, sent: "none", says: `"" ""`},
		{name: "hints alone", opts: []mcpclient.Option{mcpclient.WithFactsHints()}, key: key, sent: "none", says: `"" ""`},
		{name: "a server without the capability", opts: claims, plain: true, key: key, sent: "none", says: `"" ""`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var srv *sdk.Server
			if tc.plain {
				srv = sdk.NewServer(&sdk.Implementation{Name: "plain", Version: "1"}, nil)
				h, err := Handler(keyTool(false))
				if err != nil {
					t.Fatal(err)
				}
				srv.AddTool(Definition(keyTool(false)), h)
			} else {
				srv = newServer(t, "keys", keyTool(false))
			}
			sent := sentKeys(srv)
			res, err := deployKeyed(t, roundTrip(t, srv, tc.opts...), context.Background(), tc.key)
			if err != nil || res.Output.Text != tc.says {
				t.Errorf("the tool said %q, %v; want %q", res.Output.Text, err, tc.says)
			}
			if got := sent(); !reflect.DeepEqual(got, []string{tc.sent}) {
				t.Errorf("sent %q, want %q", got, tc.sent)
			}
		})
	}
}

// TestIdempotencyKeyRefused: a key the server cannot take fails the call
// before the tool runs, rather than being dropped.
func TestIdempotencyKeyRefused(t *testing.T) {
	var ran atomic.Int64
	tool := agenttool.NewFunc("deploy", "says its call's key", nil, func(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
		ran.Add(1)
		return agenttool.Text(call.IdempotencyKey), nil
	})
	cs := rawClient(t, newServer(t, "keys", tool), nil, nil)
	const notString = `the call was not run: its idempotency key, "io.github.christopherdavenport.agenttool/idempotency-key" in _meta, is not a string`
	longest := strings.Repeat("k", 256)
	for _, tc := range []struct {
		name    string
		key     any
		isError bool
		text    string
		runs    int64
	}{
		{name: "a number", key: 7, isError: true, text: notString},
		{name: "null", key: nil, isError: true, text: notString},
		{name: "an object", key: map[string]any{"k": "v"}, isError: true, text: notString},
		{name: "257 bytes", key: longest + "k", isError: true, text: "the call was not run: its idempotency key is 257 bytes, more than 256"},
		{name: "256 bytes", key: longest, text: longest, runs: 1},
	} {
		before := ran.Load()
		res, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "deploy", Meta: sdk.Meta{idempotencyKeyMetaKey: tc.key}})
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		text := ""
		for _, c := range res.Content {
			if tx, ok := c.(*sdk.TextContent); ok {
				text += tx.Text
			}
		}
		if res.IsError != tc.isError || text != tc.text {
			t.Errorf("%s: isError %v, %q; want %v, %q", tc.name, res.IsError, text, tc.isError, tc.text)
		}
		if got := ran.Load() - before; got != tc.runs {
			t.Errorf("%s: the tool ran %d times, want %d", tc.name, got, tc.runs)
		}
	}
}

// A call that becomes a task has its key, in the work as in the call.
func TestIdempotencyKeyWithATask(t *testing.T) {
	tool := agenttool.NewFunc("deploy", "works as a task", nil, func(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
		return agenttool.RunAsTask(ctx, agenttool.Text("under way"), func(context.Context) (agenttool.Result, error) {
			return agenttool.Text(call.IdempotencyKey), nil
		})
	})
	srv := newServer(t, "keys", tool)
	if _, err := AddTasks(srv, TasksOptions{PollInterval: 50 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	sent := sentKeys(srv)
	r := (&tasksFixture{srv: srv}).connect(t, mcpclient.WithTasks(), mcpclient.WithClaims())
	res, err := deployKeyed(t, r, harnessCtx(), "k1")
	if err != nil || res.Task == nil {
		t.Fatalf("%+v, %v; want a task", res, err)
	}
	if st := taskEnd(t, res.Task); st.Result == nil || st.Result.Output.String() != "k1" {
		t.Errorf("end %+v, want k1", st)
	}
	if got := sent(); !reflect.DeepEqual(got, []string{"k1"}) {
		t.Errorf("sent %q, want k1", got)
	}
}

// Every request of a call that asks carries the first one's key: the
// SDK's retry with the answer, and the model's own with
// WithQuestionsAsResults, whatever key the answering call has.
func TestIdempotencyKeyAcrossQuestions(t *testing.T) {
	const says = `"k1" "k1"`
	t.Run("elicitation", func(t *testing.T) {
		srv := newServer(t, "keys", keyTool(true))
		sent := sentKeys(srv)
		s := roundTrip(t, srv, mcpclient.WithClaims(), mcpclient.WithElicitation())
		host := &answering{content: `{"confirm":true}`}
		res, err := deployKeyed(t, s, agenttool.ContextWithElicitor(context.Background(), host.elicit), "k1")
		if err != nil || res.Output.Text != says {
			t.Errorf("the tool said %q, %v; want %q", res.Output.Text, err, says)
		}
		if got := sent(); !reflect.DeepEqual(got, []string{"k1", "k1"}) {
			t.Errorf("sent %q, want k1 twice", got)
		}
	})
	t.Run("questions as results", func(t *testing.T) {
		srv := newServer(t, "keys", keyTool(true))
		sent := sentKeys(srv)
		s := roundTrip(t, srv, mcpclient.WithClaims(), mcpclient.WithQuestionsAsResults())
		res, err := deployKeyed(t, s, context.Background(), "k1")
		if err != nil {
			t.Fatal(err)
		}
		m, q := questionToken.FindStringSubmatch(res.Output.Text), keyIn.FindStringSubmatch(res.Output.Text)
		if m == nil || q == nil {
			t.Fatalf("no question in %q", res.Output.Text)
		}
		tl, _ := agenttool.Set(s.Tools()).Lookup("deploy")
		res, err = tl.Execute(context.Background(), agenttool.Call{ID: "call_2", IdempotencyKey: "k2",
			Args: json.RawMessage(`{"mcp_continue":{"request":"` + m[1] + `","answers":{"` + q[1] + `":{"action":"accept","content":{"confirm":true}}}}}`)})
		if err != nil || res.Output.Text != says {
			t.Errorf("the tool said %q, %v; want %q", res.Output.Text, err, says)
		}
		if got := sent(); !reflect.DeepEqual(got, []string{"k1", "k1"}) {
			t.Errorf("sent %q, want k1 twice", got)
		}
	})
}

// A long key reaches the tool behind a relay as the one digest, which the
// relay is given as its call's key and sends on as it is.
func TestIdempotencyKeyThroughARelay(t *testing.T) {
	key := strings.Repeat("k", 300)
	sum := sha256.Sum256([]byte(key))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	far := newServer(t, "far", keyTool(false))
	farSent := sentKeys(far)
	near := newServer(t, "near", roundTrip(t, far, mcpclient.WithClaims()).Tools()...)
	nearSent := sentKeys(near)
	s := roundTrip(t, near, mcpclient.WithClaims())
	tl, ok := agenttool.Set(s.Tools()).Lookup("deploy")
	if !ok {
		t.Fatal("no deploy tool")
	}
	if got := agenttool.ReplayOf(context.Background(), tl, json.RawMessage(`{}`)); got != agenttool.ReplayKeyed {
		t.Errorf("replay %v, want keyed", got)
	}
	res, err := deployKeyed(t, s, context.Background(), key)
	if want := fmt.Sprintf("%q %q", digest, digest); err != nil || res.Output.Text != want {
		t.Errorf("the tool said %q, %v; want %q", res.Output.Text, err, want)
	}
	for hop, sent := range map[string][]string{"near": nearSent(), "far": farSent()} {
		if !reflect.DeepEqual(sent, []string{digest}) {
			t.Errorf("%s was sent %q, want %q", hop, sent, digest)
		}
	}
}
