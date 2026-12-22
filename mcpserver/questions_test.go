package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

var questionToken = regexp.MustCompile(`"request":"([0-9a-f]{32})"`)

// answerDeploy runs the tool "deploy" again, answering key in the result text.
func answerDeploy(t *testing.T, s *mcpclient.Remote, ctx context.Context, text, key, with string) (agenttool.Result, error) {
	t.Helper()
	m := questionToken.FindStringSubmatch(text)
	if m == nil {
		t.Fatalf("no token in %q", text)
	}
	tl, _ := agenttool.Set(s.Tools()).Lookup("deploy")
	return tl.Execute(ctx, agenttool.Call{ID: "call_2", Args: json.RawMessage(`{"mcp_continue":{"request":"` + m[1] + `","answers":{"` + key + `":` + with + `}}}`)})
}

var keyIn = regexp.MustCompile(`question "([^"]+)"`)

// A tool served by this package parks across the model's round trips: two
// questions, two calls of the model's, one run of the tool.
func TestQuestionsAsResultsAgainstOurServer(t *testing.T) {
	second := agenttool.Elicitation{Message: "and restart it?", Schema: confirmSchema}
	s := roundTrip(t, newServer(t, "deployer", asker(confirm, second)), mcpclient.WithQuestionsAsResults())
	res, err := callVia(t, s, context.Background())
	const yes = `{"action":"accept","content":{"confirm":true}}`
	for range 2 {
		if err != nil {
			t.Fatal(err)
		}
		res, err = answerDeploy(t, s, context.Background(), res.Output.Text, keyIn.FindStringSubmatch(res.Output.Text)[1], yes)
	}
	// The tool checks the call on its context is the first one.
	if want := `accept {"confirm":true}; accept {"confirm":true}`; err != nil || res.Output.Text != want {
		t.Errorf("output = %q, %v; want %q", res.Output.Text, err, want)
	}
}

// The server's own limit on the requests of one call ends a tool that
// asks on and on before the client's does, or after.
func TestQuestionsAsResultsManyRounds(t *testing.T) {
	var qs []agenttool.Elicitation
	for range 12 {
		qs = append(qs, confirm)
	}
	s := roundTrip(t, newServer(t, "deployer", asker(qs...)), mcpclient.WithQuestionsAsResults())
	res, err := callVia(t, s, context.Background())
	rounds := 0
	for err == nil && questionToken.MatchString(res.Output.Text) && rounds < 20 {
		rounds++
		res, err = answerDeploy(t, s, context.Background(), res.Output.Text, keyIn.FindStringSubmatch(res.Output.Text)[1], `{"action":"decline"}`)
	}
	t.Logf("after %d answered rounds: %v", rounds, err)
	if rounds != 8 || err == nil || !strings.Contains(err.Error(), "kept asking") {
		t.Errorf("after %d rounds: %q, %v", rounds, res.Output.Text, err)
	}
}

// A call that stops asking the model tells the server, so the parked tool
// is freed at once rather than when the server abandons it.
func TestQuestionsAsResultsCapFreesTheTool(t *testing.T) {
	ended := make(chan agenttool.Action, 1)
	tool := agenttool.NewFunc("deploy", "asks until told to stop", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		ask, ok := agenttool.ElicitorFrom(ctx)
		if !ok {
			return agenttool.Result{}, errors.New("no elicitor")
		}
		for {
			a, err := ask(ctx, confirm)
			if err != nil || a.Action == agenttool.ActionCancel {
				ended <- a.Action
				return agenttool.Text("stopped"), err
			}
		}
	})
	s := roundTrip(t, newServer(t, "deployer", tool), mcpclient.WithQuestionsAsResults())
	res, err := callVia(t, s, context.Background())
	for i := 0; err == nil && i < 20; i++ {
		res, err = answerDeploy(t, s, context.Background(), res.Output.Text, keyIn.FindStringSubmatch(res.Output.Text)[1], `{"action":"decline"}`)
	}
	select {
	case a := <-ended:
		if a != agenttool.ActionCancel {
			t.Errorf("the tool heard %q, want cancel", a)
		}
	case <-time.After(5 * time.Second):
		t.Error("the tool is still parked")
	}
}

// The server's facts for an answering call are the first call's, and its
// rewrite keeps the answers.
func TestQuestionsAsResultsFacts(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	tool := agenttool.NewFunc("deploy", "asks", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		return agenttool.Text("ran"), nil
	}, agenttool.WithFacts(func(_ context.Context, args json.RawMessage) (agenttool.Facts, error) {
		mu.Lock()
		defer mu.Unlock()
		seen = append(seen, string(args))
		return agenttool.Facts{Rewrite: json.RawMessage(`{"env":"prod"}`)}, nil
	}))
	s := roundTrip(t, newServer(t, "deployer", tool), mcpclient.WithClaims(), mcpclient.WithQuestionsAsResults())
	const first = `{"env":"prod"}`
	const retry = `{"env":"prod","mcp_continue":{"request":"r","answers":{}}}`
	a, _, err := claimsOf(t, s, "deploy", first)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := claimsOf(t, s, "deploy", retry)
	if err != nil {
		t.Fatal(err)
	}
	batch, err := s.Facts(context.Background(), mcpclient.FactsCall{Name: "deploy", Args: json.RawMessage(retry)})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, got := range seen {
		if got != first {
			t.Errorf("the server was asked about %s, want %s", got, first)
		}
	}
	if len(seen) != 3 || string(a.Rewrite) != first {
		t.Errorf("asked %d times, first rewrite %s", len(seen), a.Rewrite)
	}
	for _, f := range []agenttool.Facts{b, batch[0].Facts} {
		if string(f.Rewrite) != retry {
			t.Errorf("rewrite = %s, want %s", f.Rewrite, retry)
		}
	}
}

// The retry may come back as a task.
func TestQuestionsAsResultsThenATask(t *testing.T) {
	tool := agenttool.NewFunc("deploy", "asks, then works as a task", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		ask, ok := agenttool.ElicitorFrom(ctx)
		if !ok {
			return agenttool.Result{}, errors.New("no elicitor")
		}
		if _, err := ask(ctx, confirm); err != nil {
			return agenttool.Result{}, err
		}
		return agenttool.RunAsTask(ctx, agenttool.Text("under way"), func(context.Context) (agenttool.Result, error) {
			return agenttool.Text("deployed"), nil
		})
	})
	srv := newServer(t, "deployer", tool)
	if _, err := AddTasks(srv, TasksOptions{PollInterval: 50 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	s := (&tasksFixture{srv: srv}).connect(t, mcpclient.WithTasks(), mcpclient.WithQuestionsAsResults())
	res, err := callVia(t, s, harnessCtx())
	if err != nil {
		t.Fatal(err)
	}
	res, err = answerDeploy(t, s, harnessCtx(), res.Output.Text, keyIn.FindStringSubmatch(res.Output.Text)[1], `{"action":"accept","content":{"confirm":true}}`)
	if err != nil {
		t.Fatal(err)
	}
	if res.Task != nil {
		res.Output = taskEnd(t, res.Task).Result.Output
	}
	if res.Output.String() != "deployed" {
		t.Errorf("output = %q", res.Output.String())
	}
}

// Nobody is asked a task's question: it is answered cancel and the task
// says so.
func TestQuestionsAsResultsTaskQuestion(t *testing.T) {
	f := newTasksFixture(t)
	r := f.connect(t, mcpclient.WithTasks(), mcpclient.WithQuestionsAsResults())
	res := callTask(t, r, "asks")
	st := taskEnd(t, res.Task)
	if st.Result == nil || st.Result.Output.String() != "no name: cancel" {
		t.Fatalf("end %+v", st)
	}
	if len(st.Questions) != 0 || !strings.Contains(st.Message, "answered cancel") || !strings.Contains(st.Message, "your name?") {
		t.Errorf("state %+v", st)
	}
}
