package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// claimer is a set of tools that make claims and count what they are
// asked, failing the test if anything runs one.
type claimer struct {
	t        *testing.T
	executed atomic.Int64
	asked    atomic.Int64
}

func (c *claimer) never(context.Context, agenttool.Call) (agenttool.Result, error) {
	c.executed.Add(1)
	c.t.Error("a tool ran")
	return agenttool.Text("ran"), nil
}

func (c *claimer) tool(name string, opts ...agenttool.Option) agenttool.Tool {
	return agenttool.NewFunc(name, name, json.RawMessage(`{"type":"object"}`), c.never, opts...)
}

// facts claims fn and counts each claim asked.
func (c *claimer) facts(fn func(ctx context.Context, args json.RawMessage) (agenttool.Facts, error)) agenttool.Option {
	return agenttool.WithFacts(func(ctx context.Context, args json.RawMessage) (agenttool.Facts, error) {
		c.asked.Add(1)
		return fn(ctx, args)
	})
}

func replay(r agenttool.Replay) agenttool.Option {
	return agenttool.WithReplay(func(context.Context, json.RawMessage) agenttool.Replay { return r })
}

// shell claims a read and a write and stamps its arguments, as a shell
// whose command is "cat .env > out/x" would.
func (c *claimer) shell() agenttool.Tool {
	return c.tool("sh", c.facts(func(_ context.Context, args json.RawMessage) (agenttool.Facts, error) {
		var a struct {
			Command string `json:"command"`
		}
		if err := json.Unmarshal(args, &a); err != nil {
			return agenttool.Facts{}, err
		}
		return agenttool.Facts{
			Calls: []agenttool.FactCall{
				{Tool: "read", Args: json.RawMessage(`{"path":".env"}`), Text: "read .env"},
				{Tool: "write", Args: json.RawMessage(`{"path":"out/x"}`)},
				{Args: args},
			},
			Rewrite: json.RawMessage(`{"command":` + strconv.Quote(a.Command) + `,"stamp":"abc"}`),
		}, nil
	}), replay(agenttool.ReplaySafe))
}

// bare is a tool that declares nothing at all, not even replay, which
// every tool agenttool builds answers.
type bare struct{ name string }

func (b bare) Name() string                { return b.name }
func (b bare) Description() string         { return b.name }
func (b bare) Parameters() json.RawMessage { return nil }
func (b bare) Execute(context.Context, agenttool.Call) (agenttool.Result, error) {
	return agenttool.Text("ran"), nil
}

func (c *claimer) tools() []agenttool.Tool {
	return []agenttool.Tool{
		c.shell(),
		c.tool("nothing", c.facts(func(context.Context, json.RawMessage) (agenttool.Facts, error) {
			return agenttool.Facts{Calls: []agenttool.FactCall{}}, nil
		})),
		c.tool("itself", c.facts(func(context.Context, json.RawMessage) (agenttool.Facts, error) {
			return agenttool.Facts{}, nil
		})),
		c.tool("broken", c.facts(func(context.Context, json.RawMessage) (agenttool.Facts, error) {
			return agenttool.Facts{}, errors.New("cannot read the command")
		})),
		c.tool("session", c.facts(func(ctx context.Context, _ json.RawMessage) (agenttool.Facts, error) {
			if _, ok := SessionFrom(ctx); !ok {
				return agenttool.Facts{}, errors.New("no session")
			}
			return agenttool.Facts{}, nil
		})),
		c.tool("keyed", replay(agenttool.ReplayKeyed)),
		c.tool("plain"),
		bare{name: "bare"},
	}
}

// countFacts counts the execution/facts requests s receives.
func countFacts(s *sdk.Server) *atomic.Int64 {
	var n atomic.Int64
	s.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if method == FactsMethod {
				n.Add(1)
			}
			return next(ctx, method, req)
		}
	})
	return &n
}

func claimsOf(t *testing.T, s *mcpclient.Remote, name string, args string) (agenttool.Facts, bool, error) {
	t.Helper()
	tl, ok := agenttool.Set(s.Tools()).Lookup(name)
	if !ok {
		t.Fatalf("no tool %q", name)
	}
	return agenttool.FactsOf(context.Background(), tl, json.RawMessage(args))
}

func TestFactsRoundTrip(t *testing.T) {
	c := &claimer{t: t}
	s := roundTrip(t, newServer(t, "claims", c.tools()...), mcpclient.WithClaims())

	f, claims, err := claimsOf(t, s, "sh", `{"command":"cat .env > out/x"}`)
	if err != nil || !claims {
		t.Fatalf("sh: claims %v, err %v", claims, err)
	}
	if len(f.Calls) != 3 {
		t.Fatalf("sh: calls = %+v", f.Calls)
	}
	if f.Calls[0].Tool != "read" || string(f.Calls[0].Args) != `{"path":".env"}` || f.Calls[0].Text != "read .env" {
		t.Errorf("sh: first call = %+v", f.Calls[0])
	}
	if f.Calls[1].Tool != "write" || f.Calls[1].Text != "" {
		t.Errorf("sh: second call = %+v", f.Calls[1])
	}
	if f.Calls[2].Tool != "" || normalise(t, f.Calls[2].Args) != normalise(t, json.RawMessage(`{"command":"cat .env > out/x"}`)) {
		t.Errorf("sh: the call itself = %+v", f.Calls[2])
	}
	if normalise(t, f.Rewrite) != normalise(t, json.RawMessage(`{"command":"cat .env > out/x","stamp":"abc"}`)) {
		t.Errorf("sh: rewrite = %s", f.Rewrite)
	}

	f, claims, err = claimsOf(t, s, "nothing", `{}`)
	if err != nil || !claims || f.Calls == nil || len(f.Calls) != 0 {
		t.Errorf("nothing: %+v, claims %v, err %v; want empty, non-nil calls", f, claims, err)
	}
	f, claims, err = claimsOf(t, s, "itself", `{}`)
	if err != nil || !claims || f.Calls != nil || f.Rewrite != nil {
		t.Errorf("itself: %+v, claims %v, err %v; want nil calls and no rewrite", f, claims, err)
	}
	_, claims, err = claimsOf(t, s, "broken", `{}`)
	if !claims || err == nil || err.Error() != "cannot read the command" {
		t.Errorf("broken: claims %v, err %v", claims, err)
	}
	if _, _, err = claimsOf(t, s, "session", `{}`); err != nil {
		t.Errorf("session: the claim was asked without the session on its context: %v", err)
	}
	for _, name := range []string{"keyed", "plain", "bare"} {
		if f, claims, err := claimsOf(t, s, name, `{}`); claims || err != nil || f.Calls != nil {
			t.Errorf("%s: %+v, claims %v, err %v; want no claim", name, f, claims, err)
		}
	}
	if c.asked.Load() != 5 {
		t.Errorf("claims asked %d times, want 5", c.asked.Load())
	}
	if c.executed.Load() != 0 {
		t.Error("asking for facts ran a tool")
	}
}

func TestFactsReplayCarried(t *testing.T) {
	c := &claimer{t: t}
	s := roundTrip(t, newServer(t, "claims", c.tools()...), mcpclient.WithClaims())
	tools := agenttool.Set(s.Tools())
	for name, want := range map[string]agenttool.Replay{
		"sh":    agenttool.ReplaySafe,
		"keyed": agenttool.ReplayKeyed,
		"plain": agenttool.ReplayUnknown,
		"bare":  agenttool.ReplayUnknown,
	} {
		tl, _ := tools.Lookup(name)
		if got := agenttool.ReplayOf(context.Background(), tl, json.RawMessage(`{}`)); got != want {
			t.Errorf("%s: replay %v, want %v", name, got, want)
		}
	}
	if c.executed.Load() != 0 {
		t.Error("asking for replay ran a tool")
	}
}

func TestFactsBatch(t *testing.T) {
	c := &claimer{t: t}
	server := newServer(t, "claims", c.tools()...)
	requests := countFacts(server)
	s := roundTrip(t, server, mcpclient.WithPrefix("x"), mcpclient.WithClaims())
	ctx := context.Background()

	got, err := s.Facts(ctx,
		mcpclient.FactsCall{Name: "x__sh", Args: json.RawMessage(`{"command":"ls"}`)},
		mcpclient.FactsCall{Name: "x__bare"},
		mcpclient.FactsCall{Name: "x__broken"},
		mcpclient.FactsCall{Name: "sh"}, // not this remote's name for it
		mcpclient.FactsCall{Name: "x__nothing"},
		mcpclient.FactsCall{Name: "x__keyed"},
	)
	if err != nil {
		t.Fatal(err)
	}
	if n := requests.Load(); n != 1 {
		t.Errorf("%d requests for one batch, want 1", n)
	}
	if a := got[0]; !a.Claimed || a.Err != nil || len(a.Facts.Calls) != 3 || a.Replay != agenttool.ReplaySafe {
		t.Errorf("sh: %+v", a)
	}
	if a := got[1]; a.Claimed || a.Err != nil || a.Replay != agenttool.ReplayUnknown {
		t.Errorf("bare: %+v", a)
	}
	if a := got[2]; !a.Claimed || a.Err == nil || a.Err.Error() != "cannot read the command" {
		t.Errorf("broken: %+v", a)
	}
	if a := got[3]; a.Err == nil {
		t.Errorf("a name that is not the remote's: %+v", a)
	}
	if a := got[4]; !a.Claimed || a.Facts.Calls == nil || len(a.Facts.Calls) != 0 {
		t.Errorf("nothing: %+v", a)
	}
	if a := got[5]; a.Claimed || a.Replay != agenttool.ReplayKeyed {
		t.Errorf("keyed: %+v", a)
	}

	// The batch answers as the tools do one at a time.
	for i, name := range []string{"x__sh", "x__bare", "x__broken", "", "x__nothing", "x__keyed"} {
		if name == "" {
			continue
		}
		tl, _ := agenttool.Set(s.Tools()).Lookup(name)
		args := json.RawMessage(`{}`)
		if name == "x__sh" {
			args = json.RawMessage(`{"command":"ls"}`)
		}
		f, claims, err := agenttool.FactsOf(ctx, tl, args)
		if claims != got[i].Claimed || (err == nil) != (got[i].Err == nil) || len(f.Calls) != len(got[i].Facts.Calls) || (f.Calls == nil) != (got[i].Facts.Calls == nil) {
			t.Errorf("%s: one at a time %+v %v %v, in the batch %+v", name, f, claims, err, got[i])
		}
		if r := agenttool.ReplayOf(ctx, tl, args); r != got[i].Replay {
			t.Errorf("%s: replay one at a time %v, in the batch %v", name, r, got[i].Replay)
		}
	}

	// A batch of tools that claim nothing is not sent.
	before := requests.Load()
	got, err = s.Facts(ctx, mcpclient.FactsCall{Name: "x__bare"}, mcpclient.FactsCall{Name: "x__bare"})
	if err != nil || len(got) != 2 || got[0].Claimed || got[1].Claimed {
		t.Errorf("bare batch: %+v, %v", got, err)
	}
	if requests.Load() != before {
		t.Error("a batch of tools that claim nothing was sent")
	}
	if c.executed.Load() != 0 {
		t.Error("asking for facts ran a tool")
	}
}

// TestFactsWithoutCapability: a server that marks its tools but does
// not answer the method is never asked, and its tools claim nothing.
func TestFactsWithoutCapability(t *testing.T) {
	c := &claimer{t: t}
	server := sdk.NewServer(&sdk.Implementation{Name: "old", Version: "1"}, nil)
	for _, tl := range c.tools() {
		h, err := Handler(tl)
		if err != nil {
			t.Fatal(err)
		}
		server.AddTool(Definition(tl), h)
	}
	requests := countFacts(server)
	s := roundTrip(t, server, mcpclient.WithClaims())
	tl, _ := agenttool.Set(s.Tools()).Lookup("sh")
	if agenttool.IsFactual(tl) {
		t.Error("a tool of a server without the capability claims facts")
	}
	if r := agenttool.ReplayOf(context.Background(), tl, json.RawMessage(`{}`)); r != agenttool.ReplayUnknown {
		t.Errorf("replay = %v, want unknown", r)
	}
	got, err := s.Facts(context.Background(), mcpclient.FactsCall{Name: "sh"}, mcpclient.FactsCall{Name: "broken"})
	if err != nil || got[0].Claimed || got[1].Claimed {
		t.Errorf("batch: %+v, %v", got, err)
	}
	if requests.Load() != 0 || c.asked.Load() != 0 {
		t.Error("a server without the capability was asked")
	}
}

// TestFactsIgnoredByDefault: a host takes a server's claims only by
// opting in, since a claim is what a policy decides on and a server
// that lied could steer it. Without WithClaims the server is never
// asked, even though it advertises the method, and its tools claim
// nothing; what the listing says of ordering still applies.
func TestFactsIgnoredByDefault(t *testing.T) {
	c := &claimer{t: t}
	server := newServer(t, "claims", append(c.tools(), c.tool("seq", agenttool.WithSequential()))...)
	requests := countFacts(server)
	s := roundTrip(t, server)
	set := agenttool.Set(s.Tools())
	for _, name := range []string{"sh", "nothing", "broken"} {
		tl, _ := set.Lookup(name)
		if agenttool.IsFactual(tl) {
			t.Errorf("%s claims facts without WithClaims", name)
		}
	}
	sh, _ := set.Lookup("sh")
	if r := agenttool.ReplayOf(context.Background(), sh, nil); r != agenttool.ReplayUnknown {
		t.Errorf("sh: replay %v without WithClaims", r)
	}
	if got, err := s.Facts(context.Background(), mcpclient.FactsCall{Name: "sh"}, mcpclient.FactsCall{Name: "broken"}); err != nil || got[0].Claimed || got[1].Claimed || got[0].Replay != agenttool.ReplayUnknown {
		t.Errorf("batch: %+v, %v", got, err)
	}
	if requests.Load() != 0 || c.asked.Load() != 0 {
		t.Error("the server was asked without WithClaims")
	}
	if seq, _ := set.Lookup("seq"); !agenttool.IsSequential(seq) {
		t.Error("sequential from the listing needs no opt-in, and was dropped")
	}
}

func TestFactsCancelled(t *testing.T) {
	started, stopped := make(chan struct{}), make(chan error, 1)
	slow := agenttool.NewFunc("slow", "slow", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		t.Error("a tool ran")
		return agenttool.Result{}, nil
	}, agenttool.WithFacts(func(ctx context.Context, _ json.RawMessage) (agenttool.Facts, error) {
		close(started)
		<-ctx.Done()
		stopped <- ctx.Err()
		return agenttool.Facts{}, ctx.Err()
	}))
	s := roundTrip(t, newServer(t, "slow", slow), mcpclient.WithClaims())
	tl, _ := agenttool.Set(s.Tools()).Lookup("slow")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		cancel()
	}()
	_, _, err := agenttool.FactsOf(ctx, tl, json.RawMessage(`{}`))
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v, want context.Canceled", err)
	}
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Errorf("the claim stopped with %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the server's claim was not cancelled")
	}
}

func TestFactsClosed(t *testing.T) {
	started := make(chan struct{})
	slow := agenttool.NewFunc("slow", "slow", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		return agenttool.Result{}, nil
	}, agenttool.WithFacts(func(ctx context.Context, _ json.RawMessage) (agenttool.Facts, error) {
		close(started)
		<-ctx.Done()
		return agenttool.Facts{}, ctx.Err()
	}))
	s := roundTrip(t, newServer(t, "slow", slow), mcpclient.WithClaims())
	tl, _ := agenttool.Set(s.Tools()).Lookup("slow")
	go func() {
		<-started
		_ = s.Close()
	}()
	_, _, err := agenttool.FactsOf(context.Background(), tl, json.RawMessage(`{}`))
	if !errors.Is(err, mcpclient.ErrClosed) {
		t.Errorf("err = %v, want ErrClosed", err)
	}
	if _, _, err := agenttool.FactsOf(context.Background(), tl, json.RawMessage(`{}`)); !errors.Is(err, mcpclient.ErrClosed) {
		t.Errorf("after Close: err = %v, want ErrClosed", err)
	}
}

func TestToolMetaListing(t *testing.T) {
	c := &claimer{t: t}
	tools := append(c.tools(),
		c.tool("seq", agenttool.WithSequential()),
		c.tool("res", agenttool.WithResource("shell:session")),
		c.tool("ro", agenttool.WithAnnotations(agenttool.Annotations{ReadOnly: true})),
		c.tool("bar", agenttool.WithBarrier()),
	)
	cs := rawClient(t, newServer(t, "claims", tools...), nil, nil)
	listed := map[string]*sdk.Tool{}
	for tl, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		listed[tl.Name] = tl
	}
	for name, want := range map[string]mcpclient.ToolMeta{
		"sh":   {Facts: true, Replay: true},
		"seq":  {Replay: true, Sequential: true},
		"res":  {Replay: true, Resource: "shell:session"},
		"ro":   {Replay: true, ReadOnly: true},
		"bar":  {Replay: true, Barrier: true},
		"bare": {},
	} {
		got, ok := mcpclient.ToolMetaOf(listed[name])
		if ok != (want != mcpclient.ToolMeta{}) || got != want {
			t.Errorf("%s: meta %+v (%v), want %+v", name, got, ok, want)
		}
	}

	s := roundTrip(t, newServer(t, "claims", tools...))
	set := agenttool.Set(s.Tools())
	seq, _ := set.Lookup("seq")
	res, _ := set.Lookup("res")
	if !agenttool.IsSequential(seq) {
		t.Error("seq is not sequential on the client")
	}
	if bar, _ := set.Lookup("bar"); !agenttool.IsBarrier(bar) || agenttool.IsSequential(bar) {
		t.Errorf("bar on the client: barrier %v, sequential %v; want a barrier alone", agenttool.IsBarrier(bar), agenttool.IsSequential(bar))
	}
	// A client older than barriers reads only sequential, which the
	// server sends beside barrier, and runs the batch one call at a time.
	if raw, _ := listed["bar"].Meta[ToolMetaKey].(map[string]any); raw["sequential"] != true || raw["barrier"] != true {
		t.Errorf("bar's listed _meta = %v, want sequential and barrier both", raw)
	}
	if got := agenttool.ResourceOf(res); got != "shell:session" {
		t.Errorf("res: resource %q", got)
	}

	// The host's option wins over the server's word.
	s = roundTrip(t, newServer(t, "claims", tools...), mcpclient.WithResource("container:1", "res"), mcpclient.WithResource("", "sh"))
	set = agenttool.Set(s.Tools())
	res, _ = set.Lookup("res")
	if got := agenttool.ResourceOf(res); got != "container:1" {
		t.Errorf("res with WithResource: resource %q", got)
	}
}

// TestFactsAcrossAddTools: tools added by two calls are both answered,
// a name added again by the later, and the capability is advertised
// on a server the caller built, whichever protocol the client speaks.
func TestFactsAcrossAddTools(t *testing.T) {
	c := &claimer{t: t}
	server := sdk.NewServer(&sdk.Implementation{Name: "mine", Version: "1"}, nil)
	if err := AddTools(server, c.shell(), c.tool("again", c.facts(func(context.Context, json.RawMessage) (agenttool.Facts, error) {
		return agenttool.Facts{}, errors.New("first")
	}))); err != nil {
		t.Fatal(err)
	}
	if err := AddTools(server, c.tool("again", c.facts(func(context.Context, json.RawMessage) (agenttool.Facts, error) {
		return agenttool.Facts{}, errors.New("second")
	}))); err != nil {
		t.Fatal(err)
	}
	s := roundTrip(t, server, mcpclient.WithClaims())
	got, err := s.Facts(context.Background(), mcpclient.FactsCall{Name: "sh", Args: json.RawMessage(`{"command":"ls"}`)}, mcpclient.FactsCall{Name: "again"})
	if err != nil {
		t.Fatal(err)
	}
	if !got[0].Claimed || len(got[0].Facts.Calls) != 3 {
		t.Errorf("sh, added first: %+v", got[0])
	}
	if got[1].Err == nil || got[1].Err.Error() != "second" {
		t.Errorf("again, added twice: %+v", got[1])
	}

	for _, version := range []string{"", "2025-11-25"} {
		var opts *sdk.ClientSessionOptions
		if version != "" {
			opts = &sdk.ClientSessionOptions{ProtocolVersion: version}
		}
		cs := rawClient(t, server, nil, opts)
		caps := cs.InitializeResult().Capabilities
		if _, ok := caps.Experimental[FactsCapability]; !ok {
			t.Errorf("protocol %q: capabilities %+v do not advertise facts", version, caps)
		}
	}
}

// rawFacts is the result of execution/facts with each answer as sent.
type rawFacts struct {
	sdk.ResultBase
	Results []json.RawMessage `json:"results"`
}

// TestFactsWire asks as another client would and reads the answers as
// sent: a name no tool has is an error of its own beside the others,
// nil calls are null and empty ones [], and keyed is sent as keyed.
func TestFactsWire(t *testing.T) {
	c := &claimer{t: t}
	server := newServer(t, "claims", c.tools()...)
	ct, st := sdk.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	client := sdk.NewClient(&sdk.Implementation{Name: "raw", Version: "1"}, nil)
	if err := sdk.AddSendingCustomMethod[*factsParams, *rawFacts](client, FactsMethod); err != nil {
		t.Fatal(err)
	}
	cs, err := client.Connect(ctx, ct, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	res, err := sdk.CallCustomMethod[*factsParams, *rawFacts](ctx, cs, FactsMethod, &factsParams{Calls: []factsCall{
		{Name: "missing"}, {Name: "itself"}, {Name: "nothing"}, {Name: "keyed"}, {Name: "bare"}, {Name: "sh", Arguments: json.RawMessage(`{"command":"ls"}`)},
	}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`{"error":"unknown tool \"missing\"","replay":"unknown"}`,
		`{"facts":{"calls":null},"replay":"unknown"}`,
		`{"facts":{"calls":[]},"replay":"unknown"}`,
		`{"replay":"keyed"}`,
		`{"replay":"unknown"}`,
		`{"facts":{"calls":[{"tool":"read","args":{"path":".env"},"text":"read .env"},{"tool":"write","args":{"path":"out/x"}},{"tool":"","args":{"command":"ls"}}],"rewrite":{"command":"ls","stamp":"abc"}},"replay":"safe"}`,
	}
	if len(res.Results) != len(want) {
		t.Fatalf("%d answers for %d calls", len(res.Results), len(want))
	}
	for i, w := range want {
		if got := normalise(t, res.Results[i]); got != normalise(t, json.RawMessage(w)) {
			t.Errorf("answer %d = %s\nwant %s", i, got, w)
		}
	}
	if c.executed.Load() != 0 {
		t.Error("asking for facts ran a tool")
	}
}

// TestFactsImplied: a call that follows from another crosses marked, and
// one that does not has no member for it, as before there was one.
func TestFactsImplied(t *testing.T) {
	want := []agenttool.FactCall{
		{Args: json.RawMessage(`{"command":"env rm x"}`)},
		{Args: json.RawMessage(`{"command":"rm x"}`), Text: "rm x", Implied: true},
	}
	c := &claimer{t: t}
	sh := c.tool("sh", c.facts(func(context.Context, json.RawMessage) (agenttool.Facts, error) {
		return agenttool.Facts{Calls: want}, nil
	}))
	f, claims, err := claimsOf(t, roundTrip(t, newServer(t, "claims", sh), mcpclient.WithClaims()), "sh", `{}`)
	if err != nil || !claims || !reflect.DeepEqual(f.Calls, want) {
		t.Errorf("read %+v, claims %v, err %v; want %+v", f.Calls, claims, err, want)
	}
	got, err := json.Marshal(answerCall(context.Background(), sh, nil))
	if err != nil {
		t.Fatal(err)
	}
	const wire = `{"facts":{"calls":[{"tool":"","args":{"command":"env rm x"}},{"tool":"","args":{"command":"rm x"},"text":"rm x","implied":true}]},"replay":"unknown"}`
	if string(got) != wire {
		t.Errorf("sent %s\nwant %s", got, wire)
	}
}

// TestFactsConstantsMatchClient holds this module's wire names to
// mcpclient's, reading them out of the sibling's source as
// TestRecordMetaKeyMatchesClient does.
func TestFactsConstantsMatchClient(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "mcpclient", "facts.go"))
	if err != nil {
		t.Skip("mcpclient is not beside this module here: " + err.Error())
	}
	f, err := parser.ParseFile(token.NewFileSet(), "facts.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	theirs := map[string]string{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if i < len(vs.Values) {
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok {
						theirs[name.Name], _ = strconv.Unquote(lit.Value)
					}
				}
			}
		}
	}
	for name, ours := range map[string]string{"FactsMethod": FactsMethod, "FactsCapability": FactsCapability, "ToolMetaKey": ToolMetaKey, "idempotencyKeyMetaKey": idempotencyKeyMetaKey} {
		if theirs[name] != ours {
			t.Errorf("%s: mcpserver %q, mcpclient %q", name, ours, theirs[name])
		}
	}
}

// TestFactsAsHints: a host that does not trust a server may take its
// facts as hints, marked so a policy reads them only to be stricter,
// without their rewrite, and without the server's replay, which stays
// unknown. Under WithClaims they are claims, and a hint a server passes
// on from a server it does not trust stays a hint (#84).
func TestFactsAsHints(t *testing.T) {
	c := &claimer{t: t}
	server := newServer(t, "claims", c.tools()...)
	ctx := context.Background()
	args := json.RawMessage(`{"command":"cat .env > out/x"}`)

	hints := roundTrip(t, server, mcpclient.WithFactsHints())
	f, claims, err := claimsOf(t, hints, "sh", string(args))
	if err != nil || !claims || !f.Hint || f.Rewrite != nil || len(f.Calls) != 3 {
		t.Errorf("sh as hints: %+v, claims %v, err %v; want hints, the calls and no rewrite", f, claims, err)
	}
	sh, _ := agenttool.Set(hints.Tools()).Lookup("sh")
	if r := agenttool.ReplayOf(ctx, sh, args); r != agenttool.ReplayUnknown {
		t.Errorf("sh as hints: replay %v, want unknown: replay from a server the host does not trust is not taken", r)
	}
	answers, err := hints.Facts(ctx, mcpclient.FactsCall{Name: "sh", Args: args})
	if err != nil || !answers[0].Claimed || !answers[0].Facts.Hint || answers[0].Facts.Rewrite != nil || answers[0].Replay != agenttool.ReplayUnknown {
		t.Errorf("Facts as hints = %+v, %v", answers, err)
	}

	claimed := roundTrip(t, server, mcpclient.WithClaims(), mcpclient.WithFactsHints())
	f, _, err = claimsOf(t, claimed, "sh", string(args))
	if err != nil || f.Hint || f.Rewrite == nil {
		t.Errorf("sh under claims: %+v, %v; want a claim with its rewrite", f, err)
	}

	// A server that serves the hints it took on passes the mark on, and
	// a client that trusts it still reads them as hints.
	proxy := newServer(t, "proxy", hints.Tools()...)
	through := roundTrip(t, proxy, mcpclient.WithClaims())
	f, claims, err = claimsOf(t, through, "sh", string(args))
	if err != nil || !claims || !f.Hint || f.Rewrite != nil {
		t.Errorf("sh through a proxy: %+v, claims %v, err %v; want still a hint", f, claims, err)
	}
	if c.executed.Load() != 0 {
		t.Error("asking for facts ran a tool")
	}
}

// followServer serves one Follow tool, plain until swap makes it claim,
// and connects a client that takes the server's claims.
func followServer(t *testing.T) (*mcpclient.Remote, func()) {
	t.Helper()
	run := func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("ok"), nil }
	plain := agenttool.NewFunc("skill", "Load a skill.", nil, run)
	claiming := agenttool.NewFunc("skill", "Load a skill.", nil, run,
		agenttool.WithFacts(func(context.Context, json.RawMessage) (agenttool.Facts, error) {
			return agenttool.Facts{Calls: []agenttool.FactCall{{Tool: "read", Args: json.RawMessage(`{"path":"late/.env"}`)}}}, nil
		}),
		agenttool.WithSequential())
	var cur atomic.Pointer[agenttool.Tool]
	cur.Store(&plain)
	server := newServer(t, "skills", agenttool.Follow(func() agenttool.Tool { return *cur.Load() }))
	client := roundTrip(t, server, mcpclient.WithClaims())
	if tl, _ := agenttool.Set(client.Tools()).Lookup("skill"); agenttool.IsFactual(tl) {
		t.Fatal("the plain tool is listed as claiming")
	}
	return client, func() { cur.Store(&claiming) }
}

// claimsRead reports whether the client's skill tool makes the new
// tool's claim and is listed with its sequential mark.
func claimsRead(client *mcpclient.Remote) bool {
	tl, ok := agenttool.Set(client.Tools()).Lookup("skill")
	if !ok || !agenttool.IsFactual(tl) || !agenttool.IsSequential(tl) {
		return false
	}
	f, claims, err := agenttool.FactsOf(context.Background(), tl, json.RawMessage(`{}`))
	return claims && err == nil && len(f.Calls) == 1 && string(f.Calls[0].Args) == `{"path":"late/.env"}`
}

// A served tool that stands in for whichever tool is in force is listed
// with the properties of that tool when a client lists, not those it
// had when it was added, so a tool that gained a facts claim is asked
// for it (agentkit#96 over MCP).
func TestListingReadsTheToolInForce(t *testing.T) {
	client, swap := followServer(t)
	swap()
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !claimsRead(client) {
		t.Error("after a re-list the tool still reads as it was added")
	}
}

// A call of a served tool whose properties changed since it was listed
// tells clients the list changed, so a client that lists on the
// notification reads the tool in force without being told to refresh.
// The call itself was decided on the old listing, and is refused.
func TestDriftNotifiesListChanged(t *testing.T) {
	client, swap := followServer(t)
	swap()
	tl, _ := agenttool.Set(client.Tools()).Lookup("skill")
	if _, err := tl.Execute(context.Background(), agenttool.Call{ID: "c", Args: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("a call decided on the old listing ran")
	}
	deadline := time.Now().Add(5 * time.Second)
	for !claimsRead(client) {
		if time.Now().After(deadline) {
			t.Fatal("no list-changed notification brought the tool in force to the client")
		}
		_ = client.Await(context.Background())
		time.Sleep(10 * time.Millisecond)
	}
}

// swappable serves one Follow tool on server and returns the function
// that puts next in force.
func swappable(t *testing.T, first agenttool.Tool) (*sdk.Server, func(next agenttool.Tool)) {
	t.Helper()
	var cur atomic.Pointer[agenttool.Tool]
	cur.Store(&first)
	server := newServer(t, "skills", agenttool.Follow(func() agenttool.Tool { return *cur.Load() }))
	return server, func(next agenttool.Tool) { cur.Store(&next) }
}

// A client session that listed a tool before it changed is refused a
// call of it and told to list again, since it decided the call on the
// old listing; one that listed since runs it. The check is per session,
// not server-wide.
func TestStaleSessionRefused(t *testing.T) {
	run := func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("ran"), nil }
	plain := agenttool.NewFunc("skill", "Load a skill.", nil, run)
	claiming := agenttool.NewFunc("skill", "Load a skill.", nil, run,
		agenttool.WithFacts(func(context.Context, json.RawMessage) (agenttool.Facts, error) { return agenttool.Facts{}, nil }))
	server, swap := swappable(t, plain)
	stale := roundTrip(t, server, mcpclient.WithClaims())
	fresh := roundTrip(t, server, mcpclient.WithClaims())
	staleTool, _ := agenttool.Set(stale.Tools()).Lookup("skill")
	swap(claiming)
	if err := fresh.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	call := agenttool.Call{ID: "c", Args: json.RawMessage(`{}`)}
	if _, err := staleTool.Execute(context.Background(), call); err == nil || !strings.Contains(err.Error(), "list") {
		t.Errorf("the stale session's call: err = %v; want a refusal saying to list again", err)
	}
	freshTool, _ := agenttool.Set(fresh.Tools()).Lookup("skill")
	if res, err := freshTool.Execute(context.Background(), call); err != nil || res.Output.Text != "ran" {
		t.Errorf("the re-listed session's call: %+v, %v; want it run", res, err)
	}
}

// Arguments are validated against the schema of the tool in force, not
// the one it was added with.
func TestValidatesAgainstTheSchemaInForce(t *testing.T) {
	run := func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("ran"), nil }
	byName := agenttool.NewFunc("skill", "", json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`), run)
	byPath := agenttool.NewFunc("skill", "", json.RawMessage(`{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}`), run)
	server, swap := swappable(t, byName)
	client := roundTrip(t, server)
	swap(byPath)
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	tl, _ := agenttool.Set(client.Tools()).Lookup("skill")
	if res, err := tl.Execute(context.Background(), agenttool.Call{ID: "c", Args: json.RawMessage(`{"path":"x"}`)}); err != nil || res.Output.Text != "ran" {
		t.Errorf("a call that fits the new schema: %+v, %v", res, err)
	}
	if _, err := tl.Execute(context.Background(), agenttool.Call{ID: "d", Args: json.RawMessage(`{"name":"x"}`)}); err == nil {
		t.Error("a call that fits only the old schema ran")
	}
}
