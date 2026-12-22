package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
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
