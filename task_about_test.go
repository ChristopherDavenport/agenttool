package agenttool_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agenttool"
)

// about is a task that says s.
type about struct {
	agenttool.Task
	s string
}

func (a about) About() string { return a.s }

func TestWhatATaskIsAboutIsOneLine(t *testing.T) {
	for in, want := range map[string]string{
		"":                          "",
		" \n\t\n":                   "",
		"make check":                "make check",
		"\n  make \t check \nx":     "make check",
		"a\x1b[2Jb\u202ec\r\u2028d": "a[2Jbc d",
		"a\xffb":                    "a\ufffdb",
		strings.Repeat("é", 200):    strings.Repeat("é", 98) + "…",
		// No more of it is looked at than a line can come from.
		strings.Repeat("\n", 5000) + "late": "",
		strings.Repeat(" ", 4095) + "é":     "",
		strings.Repeat("x", 64<<20):         strings.Repeat("x", 197) + "…",
	} {
		got := agenttool.AboutOf(about{s: in})
		if got != want || len(got) > 200 || !utf8.ValidString(got) {
			t.Errorf("about %.40q is %q, want %q", in, got, want)
		}
	}
	if got := agenttool.AboutOf(struct{ agenttool.Task }{}); got != "" {
		t.Errorf("a task that does not say is about %q", got)
	}
}

// bareTasks is a harness's Tasks that runs the work on the call's own values and
// has its task say nothing.
type bareTasks struct{}

func (bareTasks) Start(ctx context.Context, fn agenttool.TaskFunc) (agenttool.Task, error) {
	l := &agenttool.LocalTasks{}
	return l.Start(context.Background(), func(context.Context) (agenttool.Result, error) { return fn(context.WithoutCancel(ctx)) })
}

// A task says what its tool put on the context, and one that its work starts, a
// sub-agent's, does not: under a Tasks, whatever harness's it is, and with none,
// where the work runs in the call.
func TestTheWorkDoesNotGetWhatItsTaskIsAbout(t *testing.T) {
	immediate := map[string]func(context.Context, agenttool.TaskFunc) (agenttool.Result, error){
		"RunAsTask": func(ctx context.Context, fn agenttool.TaskFunc) (agenttool.Result, error) {
			return agenttool.RunAsTask(ctx, agenttool.Text("on it"), fn)
		},
		"RunAsTaskFunc": func(ctx context.Context, fn agenttool.TaskFunc) (agenttool.Result, error) {
			return agenttool.RunAsTaskFunc(ctx, fn, func(agenttool.Task) agenttool.Result { return agenttool.Text("on it") })
		},
	}
	for name, c := range map[string]struct {
		tasks agenttool.Tasks
		want  string
	}{
		"no tasks":               {nil, ""},
		"local tasks":            {&agenttool.LocalTasks{}, "make check"},
		"with their output kept": {&agenttool.LocalTasks{KeepOutput: 100}, "make check"},
		"another harness's":      {bareTasks{}, ""},
	} {
		for as, run := range immediate {
			t.Run(name+", "+as, func(t *testing.T) {
				inner := make(chan agenttool.Task, 1)
				ctx := agenttool.ContextWithTasks(context.Background(), c.tasks)
				res, err := run(agenttool.ContextWithTaskAbout(ctx, "make check\n-j8"), func(ctx context.Context) (agenttool.Result, error) {
					r, err := run(agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{}), func(context.Context) (agenttool.Result, error) { return agenttool.Text("done"), nil })
					inner <- r.Task
					return agenttool.Text("done"), err
				})
				if err != nil {
					t.Fatal(err)
				}
				if res.Task != nil {
					if got := agenttool.AboutOf(res.Task); got != c.want {
						t.Errorf("the task is about %q, want %q", got, c.want)
					}
					waitDone(t, res.Task)
				}
				child := <-inner
				waitDone(t, child)
				if got := agenttool.AboutOf(child); got != "" {
					t.Errorf("a task its work started is about %q", got)
				}
			})
		}
	}
}

// So it is for a tool that starts its task itself.
func TestStartedWorkDoesNotGetWhatItsTaskIsAbout(t *testing.T) {
	got := make(chan string, 1)
	task, err := (&agenttool.LocalTasks{}).Start(agenttool.ContextWithTaskAbout(context.Background(), "make check"), func(ctx context.Context) (agenttool.Result, error) {
		got <- agenttool.TaskAboutFrom(ctx)
		return agenttool.Text("done"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if in := <-got; in != "" || agenttool.AboutOf(task) != "make check" {
		t.Errorf("the work is given %q, and the task is about %q", in, agenttool.AboutOf(task))
	}
}

// The record has the call the task came from, and no second copy of its words.
func TestWhatATaskIsAboutIsNotRecorded(t *testing.T) {
	var recorded strings.Builder
	ctx := agenttool.ContextWithRecorder(context.Background(), func(_ context.Context, rec *agenttool.Record) error {
		recorded.Write(rec.Data)
		return nil
	})
	ctx = agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{})
	res, err := agenttool.RunAsTask(agenttool.ContextWithTaskAbout(ctx, "make check"), agenttool.Text("on it"), func(ctx context.Context) (agenttool.Result, error) {
		return agenttool.Text("done"), agenttool.SetTaskRef(ctx, json.RawMessage(`1`))
	})
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, res.Task)
	if got := recorded.String(); strings.Contains(got, "make check") || !strings.Contains(got, agenttool.BackgroundStarted) {
		t.Errorf("records: %s", got)
	}
}

// A ref given as the task starts is on its handle and in its one started
// record, and the work does not get it.
func TestATaskStartedWithItsRef(t *testing.T) {
	rec := &records{}
	ctx := agenttool.ContextWithTasks(agenttool.ContextWithRecorder(context.Background(), rec.fn), &agenttool.LocalTasks{})
	res, err := agenttool.RunAsTask(agenttool.ContextWithTaskRef(ctx, json.RawMessage(`{"pgid":7}`)), agenttool.Text("on it"), func(ctx context.Context) (agenttool.Result, error) {
		if got := agenttool.TaskRefFrom(ctx); got != nil {
			t.Errorf("the work has the ref %s", got)
		}
		return agenttool.Text("done"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	waitDone(t, res.Task)
	if got := string(agenttool.TaskRefOf(res.Task)); got != `{"pgid":7}` {
		t.Errorf("the handle's ref is %q", got)
	}
	got := rec.list()
	if len(got) != 2 || got[0].Phase != agenttool.BackgroundStarted || string(got[0].Ref) != `{"pgid":7}` {
		t.Errorf("records %+v, want one started with the ref, and the end", got)
	}
}
