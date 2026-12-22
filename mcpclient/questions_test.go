package mcpclient

//lint:file-ignore SA1019 these tests have a server ask for roots and sampling, which are deprecated and still asked

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

const nameForm = `{"type":"object","properties":{"name":{"type":"string"},"env":{"type":"string","enum":["dev","prod"]}},"required":["name"]}`

func nameQuestion(msg string) *sdk.ElicitParams {
	return &sdk.ElicitParams{Message: msg, RequestedSchema: json.RawMessage(nameForm)}
}

func textResult(s string) *sdk.CallToolResult {
	return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: s}}}
}

func needs(state string, reqs sdk.InputRequestMap) *sdk.CallToolResult {
	return &sdk.CallToolResult{InputRequests: reqs, RequestState: state}
}

// ask asks one question a round, rounds times, and then reports what
// reached it.
func ask(rounds int) sdk.ToolHandler {
	return func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		n := 0
		_, _ = fmt.Sscanf(req.Params.RequestState, "secret-state-%d", &n)
		if n < rounds {
			return needs(fmt.Sprintf("secret-state-%d", n+1), sdk.InputRequestMap{fmt.Sprintf("q%d", n): nameQuestion("who?\nsecond line")}), nil
		}
		out := "args " + string(req.Params.Arguments) + " state " + req.Params.RequestState
		for k, v := range req.Params.InputResponses {
			if r, ok := v.(*sdk.ElicitResult); ok {
				content, _ := json.Marshal(r.Content)
				out += " " + k + "=" + r.Action + string(content)
			}
		}
		return textResult(out), nil
	}
}

func asking(schema string, h sdk.ToolHandler) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "asker", Version: "1"}, nil)
	s.AddTool(&sdk.Tool{Name: "ask", InputSchema: json.RawMessage(schema)}, h)
	return s
}

var tokenIn = regexp.MustCompile(`"request":"([0-9a-f]{32})"`)

func token(t *testing.T, text string) string {
	t.Helper()
	m := tokenIn.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no token in %q", text)
	}
	return m[1]
}

// run calls ask with args, under an elicitor that must not be asked.
func run(t *testing.T, s *Remote, args string) (string, error) {
	t.Helper()
	ctx := agenttool.ContextWithElicitor(context.Background(), func(context.Context, agenttool.Elicitation) (agenttool.Answer, error) {
		t.Error("the elicitor was asked")
		return agenttool.Answer{Action: agenttool.ActionCancel}, nil
	})
	res, err := lookup(t, s, "ask").Execute(ctx, agenttool.Call{ID: "c", Args: json.RawMessage(args)})
	return res.Output.Text, err
}

// reply is args with an answer to the request.
func reply(args, request, answers string) string {
	rest := strings.TrimSuffix(strings.TrimPrefix(args, "{"), "}")
	if rest != "" {
		rest += ","
	}
	return `{` + rest + `"mcp_continue":{"request":"` + request + `","answers":` + answers + `}}`
}

const accept = `{"q0":{"action":"accept","content":{"name":"ada"}}}`

func asResults(t *testing.T, server *sdk.Server, opts ...QuestionOption) *Remote {
	return connect(t, server, WithQuestionsAsResults(opts...))
}

func TestQuestionsAsResultsRounds(t *testing.T) {
	s := asResults(t, asking(`{"type":"object","properties":{"n":{"type":"number"}},"additionalProperties":false}`, ask(2)))
	if p := string(lookup(t, s, "ask").Parameters()); !strings.Contains(p, `"mcp_continue"`) {
		t.Errorf("parameters = %s", p)
	}
	first, err := run(t, s, `{"n":1}`)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"  | question \"q0\": who?\n  | second line\n", "  |   name (string, required)\n", "  |   env (string, optional) one of: dev, prod\n", "same arguments", "ask whoever"} {
		if !strings.Contains(first, want) {
			t.Errorf("result lacks %q:\n%s", want, first)
		}
	}
	if strings.Contains(first, "secret-state") {
		t.Errorf("the requestState is shown:\n%s", first)
	}
	// The number in another form is the same argument.
	second, err := run(t, s, reply(`{"n":1.0}`, token(t, first), accept))
	if err != nil {
		t.Fatal(err)
	}
	// The first call's bytes are sent, whatever form the retry wrote.
	done, err := run(t, s, reply(`{"n":1e0}`, token(t, second), `{"q1":{"action":"decline"}}`))
	if want := `args {"n":1} state secret-state-2 q1=declinenull`; err != nil || done != want {
		t.Errorf("done = %q, %v; want %q", done, err, want)
	}
}

func TestQuestionsAsResultsRefusals(t *testing.T) {
	s := asResults(t, asking(`{"type":"object"}`, ask(1)))
	first, err := run(t, s, `{"a":"x"}`)
	if err != nil {
		t.Fatal(err)
	}
	id := token(t, first)
	for name, tc := range map[string]struct{ args, want string }{
		"invalid content": {reply(`{"a":"x"}`, id, `{"q0":{"action":"accept","content":{"env":"qa","name":"n"}}}`), `\"env\"`},
		"missing field":   {reply(`{"a":"x"}`, id, `{"q0":{"action":"accept","content":{}}}`), "requires"},
		"unknown key":     {reply(`{"a":"x"}`, id, `{"zz":{"action":"decline"}}`), "no question"},
		"no answer":       {reply(`{"a":"x"}`, id, `{}`), "no question is answered"},
		"changed args":    {reply(`{"a":"y"}`, id, accept), "arguments must be the same"},
		"missing args":    {reply(`{}`, id, accept), "arguments must be the same"},
		"huge number":     {reply(`{"a":1e9999999}`, id, accept), "arguments must be the same"},
		"wrong token":     {reply(`{"a":"x"}`, strings.Repeat("0", 32), accept), "no longer waiting"},
	} {
		if _, err := run(t, s, tc.args); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	// A caller that never saw the token starts a question of its own.
	other, err := run(t, s, `{"a":"x"}`)
	if err != nil || token(t, other) == id {
		t.Errorf("a fresh call: %q, %v", other, err)
	}
	// The state was kept through every refusal. The answers as a string
	// are read too.
	quoted, _ := json.Marshal(accept)
	done, err := run(t, s, reply(`{"a":"x"}`, id, string(quoted)))
	if err != nil || !strings.Contains(done, `q0=accept{"name":"ada"}`) {
		t.Errorf("done = %q, %v", done, err)
	}
	if _, err := run(t, s, reply(`{"a":"x"}`, id, accept)); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
		t.Errorf("reused: %v", err)
	}
}

func TestQuestionsAsResultsExpiryAndCap(t *testing.T) {
	s := asResults(t, asking(`{"type":"object"}`, ask(1)), QuestionTTL(time.Millisecond))
	first, err := run(t, s, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	if _, err := run(t, s, reply(`{}`, token(t, first), accept)); err == nil || !strings.Contains(err.Error(), "no longer waiting") {
		t.Errorf("expired: %v", err)
	}

	s = asResults(t, asking(`{"type":"object"}`, ask(1)))
	var ids []string
	for range maxWaiting + 1 {
		text, err := run(t, s, `{}`)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, token(t, text))
	}
	if _, err := run(t, s, reply(`{}`, ids[0], accept)); err == nil {
		t.Error("the oldest was not dropped")
	}
	if _, err := run(t, s, reply(`{}`, ids[1], accept)); err != nil {
		t.Errorf("the second: %v", err)
	}
}

func TestQuestionsAsResultsKeepsAsking(t *testing.T) {
	s := asResults(t, asking(`{"type":"object"}`, ask(100)))
	text, err := run(t, s, `{}`)
	for i := 0; err == nil && i < maxRounds; i++ {
		text, err = run(t, s, reply(`{}`, token(t, text), fmt.Sprintf(`{"q%d":{"action":"decline"}}`, i)))
		if i < maxRounds-1 && err != nil {
			t.Fatalf("round %d: %v", i+2, err)
		}
	}
	if err == nil || !strings.Contains(err.Error(), "kept asking") {
		t.Errorf("err = %v", err)
	}
}

func TestQuestionsAsResultsServerOwnsTheName(t *testing.T) {
	schema := `{"type":"object","properties":{"mcp_continue":{"type":"string"}}}`
	s := asResults(t, asking(schema, func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if r, ok := req.Params.InputResponses["q"].(*sdk.ElicitResult); ok {
			return textResult(r.Action + " " + string(req.Params.Arguments)), nil
		}
		return needs("s", sdk.InputRequestMap{"q": nameQuestion("who?")}), nil
	}))
	got, err := run(t, s, `{"mcp_continue":"theirs"}`)
	if err != nil || !strings.HasSuffix(got, `cancel {"mcp_continue":"theirs"}`) || !strings.Contains(got, "  | who?") {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestQuestionsAsResultsNotTheModels(t *testing.T) {
	results := func(req *sdk.CallToolRequest) string {
		var out []string
		for k, v := range req.Params.InputResponses {
			switch r := v.(type) {
			case *sdk.ElicitResult:
				out = append(out, k+"="+r.Action)
			case *sdk.ListRootsResult:
				out = append(out, fmt.Sprintf("%s=%d roots", k, len(r.Roots)))
			}
		}
		return strings.Join(out, " ")
	}
	once := func(reqs sdk.InputRequestMap) *sdk.Server {
		return asking(`{"type":"object"}`, func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			if req.Params.RequestState == "" {
				return needs("s", reqs), nil
			}
			return textResult(results(req)), nil
		})
	}
	refuse := RefuseQuestions(func(_ context.Context, q agenttool.Elicitation) bool { return strings.Contains(q.Message, "password") })
	for name, tc := range map[string]struct {
		reqs sdk.InputRequestMap
		want []string
		err  string
	}{
		"url":    {reqs: sdk.InputRequestMap{"u": &sdk.ElicitParams{Mode: "url", Message: "sign in", URL: "https://example.test/x", ElicitationID: "e"}}, want: []string{"URL", "  | sign in", "u=cancel"}},
		"refuse": {reqs: sdk.InputRequestMap{"p": nameQuestion("your password?")}, want: []string{"refused by this harness", "  | your password?", "p=decline"}},
		"roots":  {reqs: sdk.InputRequestMap{"r": &sdk.ListRootsParams{}}, want: []string{"r=1 roots"}},
		"sample": {reqs: sdk.InputRequestMap{"m": &sdk.CreateMessageParams{MaxTokens: 1}}, err: "sampling/createMessage"},
	} {
		t.Run(name, func(t *testing.T) {
			s := connect(t, once(tc.reqs), WithQuestionsAsResults(refuse), WithRoots(&sdk.Root{URI: "file:///w"}))
			got, err := run(t, s, `{}`)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("err = %v", err)
				}
				return
			}
			if err != nil || strings.Contains(got, "mcp_continue") || strings.Contains(got, "example.test") {
				t.Errorf("got %q, %v", got, err)
			}
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("%q lacks %q", got, w)
				}
			}
		})
	}
	t.Run("more than shown", func(t *testing.T) {
		reqs := sdk.InputRequestMap{}
		for i := range maxShown + 2 {
			reqs[fmt.Sprintf("q%02d", i)] = nameQuestion("who?")
		}
		s := asResults(t, once(reqs))
		first, err := run(t, s, `{}`)
		if err != nil || !strings.Contains(first, "and 2 more") || strings.Contains(first, "q08") {
			t.Fatalf("first = %q, %v", first, err)
		}
		done, err := run(t, s, reply(`{}`, token(t, first), `{"q00":{"action":"decline"}}`))
		if err != nil || !strings.Contains(done, "q00=decline") || strings.Count(done, "=cancel") != 2 || strings.Contains(done, "q01") {
			t.Errorf("done = %q, %v", done, err)
		}
	})
	t.Run("load shedding", func(t *testing.T) {
		n := 0
		s := asResults(t, asking(`{"type":"object"}`, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			n++
			return needs("s", sdk.InputRequestMap{}), nil
		}))
		if _, err := run(t, s, `{}`); err == nil || n != maxShed+1 {
			t.Errorf("err = %v after %d requests", err, n)
		}
	})
}

func TestQuestionsAsResultsOlderServer(t *testing.T) {
	s := connect(t, eliciting(nil), WithQuestionsAsResults(), older)
	got, err := run(t, s, `{}`)
	if err != nil || !strings.Contains(got, "could not be answered") || !strings.Contains(got, "  | delete the branch?") || !strings.Contains(got, "cancel") {
		t.Errorf("got %q, %v", got, err)
	}
}

func TestQuestionsAsResultsOff(t *testing.T) {
	s := connect(t, asking(`{"type":"object"}`, ask(1)), WithElicitation())
	if p := string(lookup(t, s, "ask").Parameters()); strings.Contains(p, "mcp_continue") {
		t.Errorf("parameters = %s", p)
	}
}

func TestQuestionsAsResultsResource(t *testing.T) {
	server := sdk.NewServer(&sdk.Implementation{Name: "r", Version: "1"}, nil)
	server.AddResource(&sdk.Resource{Name: "r", URI: "test://r"}, func(context.Context, *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{InputRequests: sdk.InputRequestMap{"k": nameQuestion("who?")}}, nil
	})
	s := asResults(t, server)
	_, err := s.ResourceTools()[1].Execute(context.Background(), agenttool.Call{ID: "c", Args: json.RawMessage(`{"uri":"test://r"}`)})
	if err == nil || !strings.Contains(err.Error(), "needs input") || !strings.Contains(err.Error(), "who?") {
		t.Errorf("err = %v", err)
	}
}

func TestSameJSONNumbers(t *testing.T) {
	long := strings.Repeat("1", maxNumber+1)
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"1", "1.0", true},
		{"100", "1e2", true},
		{"1e9999999", "1e9999999", true}, // the same text costs nothing
		{"1e9999999", "10e9999998", false},
		{"1e401", "10e400", false},
		{long, long + ".0", false},
	} {
		a, _ := decodeArgs(json.RawMessage(tc.a))
		b, _ := decodeArgs(json.RawMessage(tc.b))
		if got := sameJSON(a, b); got != tc.want {
			t.Errorf("sameJSON(%.20s, %.20s) = %v", tc.a, tc.b, got)
		}
	}
}

func TestQuestionsAsResultsShedDoesNotResendAnswers(t *testing.T) {
	var got []string
	s := asResults(t, asking(`{"type":"object"}`, func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		got = append(got, fmt.Sprintf("%s:%d", req.Params.RequestState, len(req.Params.InputResponses)))
		switch req.Params.RequestState {
		case "":
			return needs("one", sdk.InputRequestMap{"q0": nameQuestion("who?")}), nil
		case "one":
			return needs("two", sdk.InputRequestMap{}), nil
		}
		return textResult("done"), nil
	}))
	first, err := run(t, s, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if done, err := run(t, s, reply(`{}`, token(t, first), accept)); err != nil || done != "done" {
		t.Fatalf("done = %q, %v", done, err)
	}
	if want := ":0 one:1 two:0"; strings.Join(got, " ") != want {
		t.Errorf("requests = %q, want %q", got, want)
	}
}

func TestQuestionsAsResultsOneRetryATime(t *testing.T) {
	var sent atomic.Int32
	s := asResults(t, asking(`{"type":"object"}`, func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if req.Params.RequestState == "" {
			return needs("s", sdk.InputRequestMap{"q0": nameQuestion("who?")}), nil
		}
		sent.Add(1)
		return textResult("done"), nil
	}))
	first, err := run(t, s, `{}`)
	if err != nil {
		t.Fatal(err)
	}
	tl, args := lookup(t, s, "ask"), json.RawMessage(reply(`{}`, token(t, first), accept))
	var wg sync.WaitGroup
	var done atomic.Int32
	for range 16 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := tl.Execute(context.Background(), agenttool.Call{ID: "c", Args: args})
			switch {
			case err == nil:
				done.Add(1)
			case !errors.Is(err, errNoQuestion):
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if sent.Load() != 1 || done.Load() != 1 {
		t.Errorf("sent %d, succeeded %d; want 1 of each", sent.Load(), done.Load())
	}
}

// closing calls ask with args and closes the remote while the server holds
// the request.
func closing(t *testing.T, s *Remote, started chan struct{}, args string) error {
	t.Helper()
	tl := lookup(t, s, "ask")
	done := make(chan error, 1)
	go func() {
		_, err := tl.Execute(context.Background(), agenttool.Call{ID: "c", Args: json.RawMessage(args)})
		done <- err
	}()
	<-started
	go func() { _ = s.Close() }()
	return <-done
}

func TestClosedDuringACall(t *testing.T) {
	want := `mcp: call "ask": ` + ErrClosed.Error()
	holding := func(started chan struct{}) *sdk.Server {
		return asking(`{"type":"object"}`, func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			if req.Params.RequestState == "" && string(req.Params.Arguments) == `{"ask":true}` {
				return needs("s", sdk.InputRequestMap{"q0": nameQuestion("who?")}), nil
			}
			started <- struct{}{}
			<-ctx.Done()
			return nil, ctx.Err()
		})
	}
	t.Run("off leaves the error as it was", func(t *testing.T) {
		started := make(chan struct{}, 1)
		err := closing(t, connect(t, holding(started)), started, `{}`)
		if !errors.Is(err, ErrClosed) || err.Error() != want {
			t.Errorf("err = %v, want %q", err, want)
		}
		if noticed("", err) != err {
			t.Error("an empty notice changed the error")
		}
	})
	t.Run("an answer lost is said", func(t *testing.T) {
		started := make(chan struct{}, 1)
		s := asResults(t, holding(started))
		first, err := run(t, s, `{"ask":true}`)
		if err != nil {
			t.Fatal(err)
		}
		err = closing(t, s, started, reply(`{"ask":true}`, token(t, first), accept))
		if !errors.Is(err, ErrClosed) || !strings.Contains(err.Error(), "no longer waiting") {
			t.Errorf("err = %v", err)
		}
	})
}
