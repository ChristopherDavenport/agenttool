package mcpserver

// The questions that are for a person, a page to open, over a real client
// and server.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

var signIn = agenttool.Elicitation{Message: "sign in first", URL: "https://example.test/signin?state=abc"}

var yourName = agenttool.Elicitation{Message: "your name?", Schema: json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`)}

// personal is what no result may tell the model of signIn.
var personal = []string{"example.test"}

func nothingPersonal(t *testing.T, where, text string) {
	t.Helper()
	for _, s := range personal {
		if strings.Contains(text, s) {
			t.Errorf("%s says %q: %s", where, s, text)
		}
	}
}

// askingAll is a tool that asks every question at once, as a task when its
// caller takes one, and reports each answer in the questions' order.
func askingAll(answers chan<- string, qs ...agenttool.Elicitation) agenttool.Tool {
	work := func(ctx context.Context) (agenttool.Result, error) {
		ask, ok := agenttool.ElicitorFrom(ctx)
		if !ok {
			return agenttool.Result{}, errors.New("no elicitor")
		}
		out := make([]string, len(qs))
		var wg sync.WaitGroup
		for i, q := range qs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				a, err := ask(ctx, q)
				out[i] = fmt.Sprintf("%s by=%s note=%s", a.Action, a.By, a.Note)
				if err != nil {
					out[i] = "error: " + err.Error()
				}
			}()
		}
		wg.Wait()
		if answers != nil {
			answers <- strings.Join(out, "; ")
		}
		return agenttool.Text(strings.Join(out, "; ")), nil
	}
	return agenttool.NewFunc("deploy", "asks before it deploys", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		return agenttool.RunAsTask(ctx, agenttool.Text("started"), work)
	})
}

func personServer(t *testing.T, tool agenttool.Tool) *tasksFixture {
	t.Helper()
	srv := newServer(t, "person", tool)
	ts, err := AddTasks(srv, TasksOptions{PollInterval: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	return &tasksFixture{srv: srv, ts: ts}
}

// taskOf calls deploy as a task through a client made with opts.
func taskOf(t *testing.T, f *tasksFixture, opts ...mcpclient.Option) agenttool.Task {
	t.Helper()
	r := f.connect(t, append([]mcpclient.Option{mcpclient.WithTasks()}, opts...)...)
	return callTask(t, r, "deploy").Task
}

// asked waits for the task to wait on exactly n questions.
func asked(t *testing.T, task agenttool.Task, n int) agenttool.TaskState {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st, err := task.State(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if st.Status == agenttool.TaskInputRequired && len(st.Questions) == n {
			return st
		}
		if st.Status.Terminal() || time.Now().After(deadline) {
			t.Fatalf("the task does not wait on %d questions: %+v", n, st)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// ends waits for the task's end, failing on any question seen on the way.
func ends(t *testing.T, task agenttool.Task) agenttool.TaskState {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		st, err := task.State(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if len(st.Questions) > 0 {
			t.Fatalf("the harness is handed a question: %+v", st.Questions)
		}
		nothingPersonal(t, "the task's message", st.Message)
		select {
		case <-task.Done():
			st, err := task.State(context.Background())
			if err != nil || st.Result == nil {
				t.Fatalf("end: %+v %v", st, err)
			}
			nothingPersonal(t, "the task's message", st.Message)
			return st
		case <-deadline:
			t.Fatalf("the task does not end: %+v", st)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func answerAll(t *testing.T, task agenttool.Task, st agenttool.TaskState, a agenttool.Answer) {
	t.Helper()
	for key := range st.Questions {
		if err := task.(agenttool.TaskAnswerer).Answer(context.Background(), key, a); err != nil {
			t.Fatal(err)
		}
	}
}

func onlyQuestion(st agenttool.TaskState) agenttool.Elicitation {
	for _, q := range st.Questions {
		return q
	}
	return agenttool.Elicitation{}
}

// A form is the harness's too without WithQuestionsAsResults, and is
// answered cancel with it, beside a page that waits.
func TestTaskPageBesideAForm(t *testing.T) {
	task := taskOf(t, personServer(t, askingAll(nil, yourName, signIn)), mcpclient.WithQuestionsAsResults(), mcpclient.WithURLQuestions())
	st := asked(t, task, 1)
	if onlyQuestion(st).URL != signIn.URL {
		t.Fatalf("question = %+v", onlyQuestion(st))
	}
	time.Sleep(300 * time.Millisecond) // the form's cancel has arrived
	st = asked(t, task, 1)
	if !strings.Contains(st.Message, "your name?") {
		t.Errorf("message = %q", st.Message)
	}
	answerAll(t, task, st, agenttool.Answer{Action: agenttool.ActionAccept, By: agenttool.ByHuman})
	if got, want := ends(t, task).Result.Output.Text, "cancel by=policy note=; accept by=human note="; got != want {
		t.Errorf("the tool was answered %q, want %q", got, want)
	}

	task = taskOf(t, personServer(t, askingAll(nil, yourName, signIn)))
	st = asked(t, task, 2)
	answerAll(t, task, st, agenttool.Answer{Action: agenttool.ActionDecline})
	if got, want := ends(t, task).Result.Output.Text, "decline by= note=; decline by= note="; got != want {
		t.Errorf("the tool was answered %q, want %q", got, want)
	}
}

func TestTaskURL(t *testing.T) {
	opts := []mcpclient.Option{mcpclient.WithQuestionsAsResults(), mcpclient.WithURLQuestions()}
	for _, action := range []agenttool.Action{agenttool.ActionAccept, agenttool.ActionDecline, agenttool.ActionCancel} {
		t.Run(string(action), func(t *testing.T) {
			task := taskOf(t, personServer(t, askingAll(nil, signIn)), opts...)
			st := asked(t, task, 1)
			if q := onlyQuestion(st); q.URL != signIn.URL || q.Message != signIn.Message {
				t.Fatalf("question = %+v", q)
			}
			nothingPersonal(t, "the task's message", st.Message)
			answerAll(t, task, st, agenttool.Answer{Action: action, By: agenttool.ByHuman})
			if got, want := ends(t, task).Result.Output.Text, string(action)+" by=human note="; got != want {
				t.Errorf("the tool was answered %q, want %q", got, want)
			}
		})
	}
	for name, tc := range map[string]struct {
		url  string
		opts []mcpclient.Option
	}{
		"no option": {signIn.URL, []mcpclient.Option{mcpclient.WithQuestionsAsResults()}},
		"a file":    {"file:///example.test/passwd", opts},
		"a script":  {"javascript:alert('example.test')", opts},
		"no host":   {"https:///example.test", opts},
	} {
		t.Run(name, func(t *testing.T) {
			q := agenttool.Elicitation{Message: "sign in first", URL: tc.url}
			st := ends(t, taskOf(t, personServer(t, askingAll(nil, q)), tc.opts...))
			if got := st.Result.Output.Text; got != "cancel by=policy note=" {
				t.Errorf("the tool was answered %q", got)
			}
		})
	}
}

// person is an elicitor that answers action, by a human, and keeps what it
// was asked.
type person struct {
	mu     sync.Mutex
	action agenttool.Action
	asked  []agenttool.Elicitation
	calls  []string
}

func (p *person) ctx() context.Context {
	return agenttool.ContextWithElicitor(context.Background(), func(ctx context.Context, q agenttool.Elicitation) (agenttool.Answer, error) {
		p.mu.Lock()
		defer p.mu.Unlock()
		c, _ := agenttool.CallFrom(ctx)
		p.asked, p.calls = append(p.asked, q), append(p.calls, c.ID)
		return agenttool.Answer{Action: p.action, By: agenttool.ByHuman}, nil
	})
}

func TestCallURL(t *testing.T) {
	opts := []mcpclient.Option{mcpclient.WithQuestionsAsResults(), mcpclient.WithURLQuestions()}
	for _, action := range []agenttool.Action{agenttool.ActionAccept, agenttool.ActionDecline, agenttool.ActionCancel} {
		t.Run(string(action), func(t *testing.T) {
			s := roundTrip(t, newServer(t, "person", askingAll(nil, signIn)), opts...)
			p := &person{action: action}
			res, err := callVia(t, s, p.ctx())
			if err != nil {
				t.Fatal(err)
			}
			if len(p.asked) != 1 || p.asked[0].URL != signIn.URL || p.asked[0].Message != signIn.Message || p.calls[0] != "call_1" {
				t.Fatalf("the person was asked %+v under %v", p.asked, p.calls)
			}
			text := res.Output.Text
			nothingPersonal(t, "the result", text)
			for _, want := range []string{"page", "answered " + string(action), string(action) + " by=human note="} {
				if !strings.Contains(text, want) {
					t.Errorf("result lacks %q: %s", want, text)
				}
			}
		})
	}
	t.Run("nobody there", func(t *testing.T) {
		s := roundTrip(t, newServer(t, "person", askingAll(nil, signIn)), opts...)
		res, err := callVia(t, s, context.Background())
		if err != nil {
			t.Fatal(err)
		}
		nothingPersonal(t, "the result", res.Output.Text)
		for _, want := range []string{"page", "answered cancel", "cancel by=policy note="} {
			if !strings.Contains(res.Output.Text, want) {
				t.Errorf("result lacks %q: %s", want, res.Output.Text)
			}
		}
	})
	t.Run("not a web address", func(t *testing.T) {
		q := agenttool.Elicitation{Message: "open", URL: "file:///example.test/passwd"}
		s := roundTrip(t, newServer(t, "person", askingAll(nil, q)), opts...)
		p := &person{action: agenttool.ActionAccept}
		res, err := callVia(t, s, p.ctx())
		if err != nil {
			t.Fatal(err)
		}
		nothingPersonal(t, "the result", res.Output.Text)
		if len(p.asked) != 0 || !strings.Contains(res.Output.Text, "cancel by=policy") {
			t.Errorf("asked %+v; result %s", p.asked, res.Output.Text)
		}
	})
}

// overStatelessHTTP serves server with no session, so that only the
// client's requests say anything of it.
func overStatelessHTTP(t *testing.T, server *sdk.Server, opts ...mcpclient.Option) *mcpclient.Remote {
	t.Helper()
	hs := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return server }, &sdk.StreamableHTTPOptions{Stateless: true}))
	t.Cleanup(hs.Close)
	s, err := mcpclient.Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: hs.URL}, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func heard(t *testing.T, answers <-chan string, want string) {
	t.Helper()
	select {
	case got := <-answers:
		if got != want {
			t.Errorf("the tool was answered %q, want %q", got, want)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the tool was not answered")
	}
}

// The server is told cancel when the call ends while the person has its
// page's question.
func TestCallEndsWhileAPageIsAsked(t *testing.T) {
	for name, connect := range map[string]func(*testing.T, *sdk.Server, ...mcpclient.Option) *mcpclient.Remote{
		"session":        roundTrip,
		"stateless HTTP": overStatelessHTTP,
	} {
		t.Run(name, func(t *testing.T) {
			answers := make(chan string, 1)
			s := connect(t, newServer(t, "person", askingAll(answers, signIn)), mcpclient.WithQuestionsAsResults(), mcpclient.WithURLQuestions())
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ctx = agenttool.ContextWithElicitor(ctx, func(askCtx context.Context, _ agenttool.Elicitation) (agenttool.Answer, error) {
				cancel()
				<-askCtx.Done()
				return agenttool.Answer{}, askCtx.Err()
			})
			if _, err := callVia(t, s, ctx); !errors.Is(err, context.Canceled) {
				t.Errorf("err = %v", err)
			}
			heard(t, answers, "cancel by=policy note=")
		})
	}
}

// A remote closed meanwhile sends nothing: its session ends, and the server
// stops the tool. Over stateless HTTP, with no session to end, the tool
// waits until the server gives it up.
func TestCloseWhileAPageIsAsked(t *testing.T) {
	answers := make(chan string, 1)
	s := roundTrip(t, newServer(t, "person", askingAll(answers, signIn)), mcpclient.WithQuestionsAsResults(), mcpclient.WithURLQuestions())
	closed := make(chan error, 1)
	ctx := agenttool.ContextWithElicitor(context.Background(), func(askCtx context.Context, _ agenttool.Elicitation) (agenttool.Answer, error) {
		go func() { closed <- s.Close() }()
		<-askCtx.Done()
		return agenttool.Answer{}, askCtx.Err()
	})
	if _, err := callVia(t, s, ctx); !errors.Is(err, mcpclient.ErrClosed) {
		t.Errorf("err = %v", err)
	}
	heard(t, answers, "error: context canceled")
	<-closed
}
