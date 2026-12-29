package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

// refTask is a fakeTask with a ref.
type refTask struct {
	*fakeTask
	ref string
}

func (r refTask) Ref() json.RawMessage { return json.RawMessage(r.ref) }

// A task's ref crosses MCP with the call's result and with a read, whether the
// task is the server's own or one a tool handed back, and what is no ref does
// not.
func TestATasksRefOverMCP(t *testing.T) {
	const ref = `{"kind":"job","n":9007199254740991}`
	handed := func(ref string) agenttool.Tool {
		return agenttool.NewFunc("task", "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
			return agenttool.Result{Task: refTask{newFakeTask(t, "job"), ref}}, nil
		})
	}
	own := agenttool.NewFunc("task", "", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		return agenttool.RunAsTask(agenttool.ContextWithTaskRef(ctx, json.RawMessage(ref)), agenttool.Text("on it"), func(ctx context.Context) (agenttool.Result, error) {
			if got := agenttool.TaskRefFrom(ctx); got != nil {
				t.Errorf("the work has the ref %s on its context", got)
			}
			<-ctx.Done()
			return agenttool.Result{}, ctx.Err()
		})
	})
	for name, c := range map[string]struct {
		tool agenttool.Tool
		want string
	}{
		"the server's own": {own, ref},
		"handed back":      {handed(ref), ref},
		"none":             {handed(""), ""},
		"no JSON":          {handed("{"), ""},
		"too long":         {handed(`"` + strings.Repeat("x", 5000) + `"`), ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, f := handing(t, TasksOptions{}, nil)
			if err := AddTools(f.srv, c.tool); err != nil {
				t.Fatal(err)
			}
			r := f.connect(t, mcpclient.WithTasks())
			task := callTask(t, r, "task").Task
			defer func() { _ = task.Cancel(context.Background()) }()
			if got := string(agenttool.TaskRefOf(task)); !sameJSON(got, c.want) {
				t.Errorf("the handle's ref is %q, want %q", got, c.want)
			}
			if got := string(agenttool.TaskRefOf(resume(t, r, task.ID()))); !sameJSON(got, c.want) {
				t.Errorf("found again, its ref is %q, want %q", got, c.want)
			}
		})
	}
}

func sameJSON(a, b string) bool {
	if a == "" || b == "" {
		return a == b
	}
	var x, y any
	return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && fmt.Sprint(x) == fmt.Sprint(y)
}

// A client that looks for a task with the started record it kept gives the
// server the ref, and is told what the server did about it.
func TestFindTaskIsGivenTheRefAndSaysWhatItDid(t *testing.T) {
	var got []string
	_, f := handing(t, TasksOptions{FindTask: func(ctx context.Context, id string) (agenttool.Task, error) {
		ref := agenttool.LostTaskRefFrom(ctx)
		got = append(got, id+" "+string(ref))
		if ref == nil {
			return nil, agenttool.ErrTaskLost
		}
		return nil, fmt.Errorf("%w: its process was ended", agenttool.ErrTaskLost)
	}}, nil)
	r := f.connect(t, mcpclient.WithTasks())
	tool := remoteTool(t, r, "hand")
	_, err := agenttool.ResumeTaskOf(context.Background(), tool, agenttool.Background{ID: "t1", Ref: json.RawMessage(`{"pgid":7}`)})
	if !errors.Is(err, agenttool.ErrTaskLost) || !strings.HasSuffix(err.Error(), "its process was ended") {
		t.Errorf("resumed with a ref: %v; want lost, and what was done", err)
	}
	_, err = agenttool.ResumeTaskOf(context.Background(), tool, agenttool.Background{ID: "t2"})
	if !errors.Is(err, agenttool.ErrTaskLost) || !strings.HasSuffix(err.Error(), `Task not found: "t2"`) {
		t.Errorf("resumed without one: %v; want lost and no more", err)
	}
	if want := []string{`t1 {"pgid":7}`, "t2 "}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("the finder was asked %q, want %q", got, want)
	}
}

// A finder's words reach the client as one bounded line that prints.
func TestTheFindersWordsAreOneLine(t *testing.T) {
	_, f := handing(t, TasksOptions{FindTask: func(context.Context, string) (agenttool.Task, error) {
		return nil, fmt.Errorf("%w: it\x1b[2J ran\non\xff %s", agenttool.ErrTaskLost, strings.Repeat("é", 5000))
	}}, nil)
	_, err := agenttool.ResumeTaskOf(context.Background(), remoteTool(t, f.connect(t, mcpclient.WithTasks()), "hand"), agenttool.Background{ID: "t1"})
	if !errors.Is(err, agenttool.ErrTaskLost) || !strings.Contains(err.Error(), ": it[2J ran on éé") || !strings.HasSuffix(err.Error(), "é…") {
		t.Fatalf("%.200q", fmt.Sprint(err))
	}
	if n := len(err.Error()); n > 1500 {
		t.Errorf("the error has %d bytes", n)
	}
}

// A task a finder starts of its own does not take the ref the client sent for
// its own.
func TestATaskAFinderStartsHasNotTheClientsRef(t *testing.T) {
	local := &agenttool.LocalTasks{}
	_, f := handing(t, TasksOptions{FindTask: func(ctx context.Context, _ string) (agenttool.Task, error) {
		if agenttool.LostTaskRefFrom(ctx) == nil {
			t.Error("the finder was given no ref")
		}
		return local.Start(ctx, func(context.Context) (agenttool.Result, error) { return agenttool.Text("done"), nil })
	}}, nil)
	task, err := agenttool.ResumeTaskOf(context.Background(), remoteTool(t, f.connect(t, mcpclient.WithTasks()), "hand"),
		agenttool.Background{ID: "t1", Ref: json.RawMessage(`{"pgid":7}`)})
	if err != nil {
		t.Fatal(err)
	}
	if ref := agenttool.TaskRefOf(task); ref != nil {
		t.Errorf("its ref is %s", ref)
	}
}
