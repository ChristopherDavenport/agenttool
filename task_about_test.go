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
		strings.Repeat("é", 200):    strings.Repeat("é", 98) + "…",
	} {
		got := agenttool.AboutOf(about{s: in})
		if got != want || len(got) > 200 || !utf8.ValidString(got) {
			t.Errorf("about %q is %q, want %q", in, got, want)
		}
	}
	if got := agenttool.AboutOf(struct{ agenttool.Task }{}); got != "" {
		t.Errorf("a task that does not say is about %q", got)
	}
}

// A local task says what its tool put on the context, its started records hold
// it, one written again with a ref too, and a task its work starts says its own.
func TestALocalTaskSaysWhatItIsAbout(t *testing.T) {
	for name, keep := range map[string]int{"plain": 0, "with its output kept": 100} {
		t.Run(name, func(t *testing.T) {
			var recs []agenttool.Background
			ctx := agenttool.ContextWithRecorder(context.Background(), func(_ context.Context, rec *agenttool.Record) error {
				var b agenttool.Background
				if err := json.Unmarshal(rec.Data, &b); err != nil {
					return err
				}
				recs = append(recs, b)
				return nil
			})
			ctx = agenttool.ContextWithTasks(ctx, &agenttool.LocalTasks{KeepOutput: keep})
			inner := make(chan agenttool.Task, 1)
			res, err := agenttool.RunAsTask(agenttool.ContextWithTaskAbout(ctx, "make check\n-j8"), agenttool.Text("started"), func(ctx context.Context) (agenttool.Result, error) {
				if err := agenttool.SetTaskRef(ctx, json.RawMessage(`1`)); err != nil {
					return agenttool.Result{}, err
				}
				r, err := agenttool.RunAsTask(ctx, agenttool.Text("started"), func(context.Context) (agenttool.Result, error) { return agenttool.Text("done"), nil })
				if err != nil {
					return r, err
				}
				waitDone(t, r.Task)
				inner <- r.Task
				return agenttool.Text("done"), nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if got := agenttool.AboutOf(res.Task); got != "make check" {
				t.Errorf("the task is about %q", got)
			}
			waitDone(t, res.Task)
			if got := agenttool.AboutOf(<-inner); got != "" {
				t.Errorf("a task its work started is about %q", got)
			}
			var said []string
			for _, b := range recs {
				if b.ID == res.Task.ID() {
					said = append(said, b.Phase+" "+b.About)
				} else if b.About != "" {
					t.Errorf("the record of the inner task: %+v", b)
				}
			}
			if got := strings.Join(said, ", "); got != "started make check, started make check, ended " {
				t.Errorf("records: %s", got)
			}
		})
	}
}
