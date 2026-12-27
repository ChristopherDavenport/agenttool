package mcpserver

import (
	"context"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

// sayingTask is a fakeTask that says what it is about.
type sayingTask struct {
	*fakeTask
	about string
}

func (s sayingTask) About() string { return s.about }

// What a task is about crosses MCP: with the call's result, before any read of
// the task, whether it is the server's own or one a tool handed back; and with a
// read, for a client that finds the task again, which holds to what the started
// record says when that says it.
func TestWhatATaskIsAboutOverMCP(t *testing.T) {
	adopted := agenttool.NewFunc("task", "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		return agenttool.Result{Task: sayingTask{newFakeTask(t, "job"), "scout: look\naround"}}, nil
	})
	own := agenttool.NewFunc("task", "", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		return agenttool.RunAsTask(agenttool.ContextWithTaskAbout(ctx, "scout: look"), agenttool.Text("on it"), func(ctx context.Context) (agenttool.Result, error) {
			<-ctx.Done()
			return agenttool.Result{}, ctx.Err()
		})
	})
	silent := agenttool.NewFunc("task", "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		return agenttool.Result{Task: newFakeTask(t, "job")}, nil
	})
	for name, c := range map[string]struct {
		tool agenttool.Tool
		want string
	}{"the server's own": {own, "scout: look"}, "handed back": {adopted, "scout: look"}, "one that does not say": {silent, ""}} {
		t.Run(name, func(t *testing.T) {
			srv, err := NewServer("about", "0", c.tool)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := AddTasks(srv, TasksOptions{}); err != nil {
				t.Fatal(err)
			}
			r := (&tasksFixture{srv: srv}).connect(t, mcpclient.WithTasks())
			task := callTask(t, r, "task").Task
			defer func() { _ = task.Cancel(context.Background()) }()
			if got := agenttool.AboutOf(task); got != c.want {
				t.Errorf("the handle is about %q, want %q", got, c.want)
			}
			for recorded, want := range map[string]string{"": c.want, "scout: the first": "scout: the first"} {
				again, err := agenttool.ResumeTaskOf(context.Background(), remoteTool(t, r, "task"), agenttool.Background{ID: task.ID(), About: recorded})
				if err != nil {
					t.Fatal(err)
				}
				if got := agenttool.AboutOf(again); got != want {
					t.Errorf("found again by a record that says %q, it is about %q, want %q", recorded, got, want)
				}
			}
		})
	}
}
