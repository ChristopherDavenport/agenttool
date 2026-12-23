package agenttool_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
)

func waitDone(t *testing.T, task agenttool.Task) agenttool.TaskState {
	t.Helper()
	select {
	case <-task.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("task did not end")
	}
	st, err := task.State(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func waitStatus(t *testing.T, task agenttool.Task, want agenttool.TaskStatus) agenttool.TaskState {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		st, _ := task.State(context.Background())
		if st.Status == want {
			return st
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("task never reached %s", want)
	return agenttool.TaskState{}
}

func TestRunAsTaskWithoutTasksRunsInTheCall(t *testing.T) {
	res, err := agenttool.RunAsTask(context.Background(), agenttool.Text("started"), func(context.Context) (agenttool.Result, error) {
		return agenttool.Text("done"), nil
	})
	if err != nil || res.Task != nil || res.Output.Text != "done" {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestRunAsTaskHandsBackATask(t *testing.T) {
	release := make(chan struct{})
	tasks := &agenttool.LocalTasks{}
	callCtx, endCall := context.WithCancel(agenttool.ContextWithTasks(context.Background(), tasks))
	res, err := agenttool.RunAsTask(callCtx, agenttool.Text("started"), func(ctx context.Context) (agenttool.Result, error) {
		agenttool.SetTaskMessage(ctx, "halfway")
		<-release
		return agenttool.Text("done"), nil
	})
	if err != nil || res.Task == nil || res.Output.Text != "started" {
		t.Fatalf("got %+v, %v", res, err)
	}
	endCall() // the call is over; its work is not
	if st := waitStatus(t, res.Task, agenttool.TaskWorking); st.Message != "halfway" && st.Message != "" {
		t.Fatalf("message %q", st.Message)
	}
	if got, ok := tasks.Get(res.Task.ID()); !ok || got.ID() != res.Task.ID() {
		t.Fatal("Get does not find the task")
	}
	close(release)
	st := waitDone(t, res.Task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || st.Result.Output.Text != "done" {
		t.Fatalf("state %+v", st)
	}
}

func TestATaskThatErrsIsCompletedWithTheErrorResult(t *testing.T) {
	task, _ := (&agenttool.LocalTasks{}).Start(context.Background(), func(context.Context) (agenttool.Result, error) {
		return agenttool.Result{}, errors.New("no such file")
	})
	st := waitDone(t, task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil || !strings.Contains(st.Result.Output.Text, "no such file") {
		t.Fatalf("state %+v", st)
	}
	// The error the work returned is on the state too, beside the result.
	if st.Err == nil || st.Err.Error() != "no such file" {
		t.Errorf("err = %v, want the work's error on a completed task", st.Err)
	}
	if !st.Result.IsError {
		t.Error("the error result is not marked IsError")
	}
}

// TestATaskEndsCompletedWithTheFlagTheWorkSet: a work function that
// returns an error result with no Go error ends completed, with no Err
// and the flag kept; one that returns a plain result is not flagged.
func TestATaskEndsCompletedWithTheFlagTheWorkSet(t *testing.T) {
	for _, tc := range []struct {
		name    string
		res     agenttool.Result
		isError bool
	}{
		{"flagged", agenttool.Result{Output: agenttool.Text("Error: exit 3").Output, IsError: true}, true},
		{"plain", agenttool.Text("fine"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task, _ := (&agenttool.LocalTasks{}).Start(context.Background(), func(context.Context) (agenttool.Result, error) {
				return tc.res, nil
			})
			st := waitDone(t, task)
			if st.Status != agenttool.TaskCompleted || st.Err != nil || st.Result == nil {
				t.Fatalf("state %+v", st)
			}
			if st.Result.IsError != tc.isError {
				t.Errorf("IsError = %v, want %v", st.Result.IsError, tc.isError)
			}
		})
	}
}

// TestATaskThatErrsKeepsItsDetails: a work function that returns a record
// (and Terminate) beside its error ends the task completed with the error
// result, which keeps both, as the same call run inline does.
func TestATaskThatErrsKeepsItsDetails(t *testing.T) {
	type partial struct{ Done int }
	task, _ := (&agenttool.LocalTasks{}).Start(context.Background(), func(context.Context) (agenttool.Result, error) {
		return agenttool.Result{Details: partial{Done: 3}, Terminate: true}, errors.New("stopped at 3")
	})
	st := waitDone(t, task)
	if st.Status != agenttool.TaskCompleted || st.Result == nil {
		t.Fatalf("state %+v", st)
	}
	if !strings.Contains(st.Result.Output.Text, "stopped at 3") {
		t.Errorf("output %q, want the error", st.Result.Output.Text)
	}
	if got, ok := st.Result.Details.(partial); !ok || got.Done != 3 {
		t.Errorf("details %#v, want the record the work returned", st.Result.Details)
	}
	if !st.Result.Terminate {
		t.Errorf("terminate dropped from the error result")
	}
}

func TestATaskThatPanicsHasFailed(t *testing.T) {
	task, _ := (&agenttool.LocalTasks{}).Start(context.Background(), func(context.Context) (agenttool.Result, error) {
		panic("boom")
	})
	st := waitDone(t, task)
	var pe *agenttool.PanicError
	if st.Status != agenttool.TaskFailed || !errors.As(st.Err, &pe) || st.Result != nil {
		t.Fatalf("state %+v", st)
	}
}

func TestCancelEndsATask(t *testing.T) {
	task, _ := (&agenttool.LocalTasks{}).Start(context.Background(), func(ctx context.Context) (agenttool.Result, error) {
		<-ctx.Done()
		return agenttool.Result{}, ctx.Err()
	})
	if err := task.Cancel(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := waitDone(t, task); st.Status != agenttool.TaskCancelled {
		t.Fatalf("state %+v", st)
	}
}

func TestAQuestionThroughTheTaskIsInputRequired(t *testing.T) {
	tasks := &agenttool.LocalTasks{AskThroughTask: true}
	task, _ := tasks.Start(context.Background(), func(ctx context.Context) (agenttool.Result, error) {
		ask, ok := agenttool.ElicitorFrom(ctx)
		if !ok {
			return agenttool.Result{}, errors.New("no elicitor")
		}
		a, err := ask(ctx, agenttool.Elicitation{Message: "which branch?", Schema: json.RawMessage(`{"type":"object"}`)})
		if err != nil {
			return agenttool.Result{}, err
		}
		return agenttool.Text("on " + string(a.Content)), nil
	})
	st := waitStatus(t, task, agenttool.TaskInputRequired)
	if len(st.Questions) != 1 {
		t.Fatalf("questions %+v", st.Questions)
	}
	for key, q := range st.Questions {
		if q.Message != "which branch?" {
			t.Fatalf("question %+v", q)
		}
		if err := task.(agenttool.TaskAnswerer).Answer(context.Background(), key, agenttool.Answer{Action: agenttool.ActionAccept, Content: json.RawMessage(`"main"`)}); err != nil {
			t.Fatal(err)
		}
	}
	st = waitDone(t, task)
	if st.Status != agenttool.TaskCompleted || st.Result.Output.Text != `on "main"` || len(st.Questions) != 0 {
		t.Fatalf("state %+v", st)
	}
}

// records is a recorder that keeps the Background records written.
type records struct {
	mu  sync.Mutex
	got []agenttool.Background
}

func (r *records) fn(_ context.Context, rec *agenttool.Record) error {
	if rec.NS != agenttool.BackgroundNS {
		return nil
	}
	var b agenttool.Background
	if err := json.Unmarshal(rec.Data, &b); err != nil {
		return err
	}
	r.mu.Lock()
	r.got = append(r.got, b)
	r.mu.Unlock()
	return nil
}

func (r *records) list() []agenttool.Background {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]agenttool.Background(nil), r.got...)
}

func TestStartWritesTheStartedRecordBeforeTheWorkRuns(t *testing.T) {
	rec := &records{}
	ctx := agenttool.ContextWithRecorder(context.Background(), rec.fn)
	seen := make(chan int, 1)
	task, err := (&agenttool.LocalTasks{}).Start(ctx, func(ctx context.Context) (agenttool.Result, error) {
		seen <- len(rec.list())
		if err := agenttool.SetTaskRef(ctx, json.RawMessage(`{"pgid":42}`)); err != nil {
			return agenttool.Result{}, err
		}
		return agenttool.Text("done"), nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n := <-seen; n != 1 {
		t.Fatalf("records before the work ran: %d, want the started one", n)
	}
	waitDone(t, task)
	got := rec.list()
	if len(got) != 3 {
		t.Fatalf("records %+v", got)
	}
	for i, want := range []string{agenttool.BackgroundStarted, agenttool.BackgroundStarted, agenttool.BackgroundEnded} {
		if got[i].Phase != want || got[i].ID != task.ID() || got[i].Kind != agenttool.BackgroundKindTask {
			t.Fatalf("record %d: %+v", i, got[i])
		}
	}
	if string(got[1].Ref) != `{"pgid":42}` || got[2].Reason != "completed" {
		t.Fatalf("ref %s, reason %q", got[1].Ref, got[2].Reason)
	}
}

func TestRunAsTaskFuncNamesTheTask(t *testing.T) {
	ctx := agenttool.ContextWithTasks(context.Background(), &agenttool.LocalTasks{})
	res, err := agenttool.RunAsTaskFunc(ctx, func(context.Context) (agenttool.Result, error) {
		return agenttool.Text("done"), nil
	}, func(task agenttool.Task) agenttool.Result {
		return agenttool.Text("started " + task.ID())
	})
	if err != nil || res.Task == nil || res.Output.Text != "started "+res.Task.ID() {
		t.Fatalf("got %+v, %v", res, err)
	}
	waitDone(t, res.Task)
}

func TestKeepOutputReadsWhatTheWorkWrote(t *testing.T) {
	release := make(chan struct{})
	written := make(chan struct{})
	tasks := &agenttool.LocalTasks{KeepOutput: 8}
	task, _ := tasks.Start(context.Background(), func(ctx context.Context) (agenttool.Result, error) {
		_, _ = io.WriteString(agenttool.TaskWriter(ctx), "line one\nline two\n")
		close(written)
		<-release
		return agenttool.Text("done"), nil
	})
	<-written
	out, ok := task.(agenttool.TaskOutput)
	if !ok {
		t.Fatal("no TaskOutput under KeepOutput")
	}
	text, next, err := out.Output(context.Background(), 0)
	if err != nil || string(text) != "ine two\n" || next != 18 {
		t.Fatalf("output %q next %d err %v", text, next, err)
	}
	if text, next, _ := out.Output(context.Background(), next); len(text) != 0 || next != 18 {
		t.Fatalf("nothing new: %q %d", text, next)
	}
	if _, ok := task.(agenttool.TaskAnswerer); !ok {
		t.Fatal("the output handle hides TaskAnswerer")
	}
	close(release)
	waitDone(t, task)
	plain, _ := (&agenttool.LocalTasks{}).Start(context.Background(), func(context.Context) (agenttool.Result, error) {
		return agenttool.Result{}, nil
	})
	if _, ok := plain.(agenttool.TaskOutput); ok {
		t.Fatal("TaskOutput without KeepOutput")
	}
	waitDone(t, plain)
}

// The output is read while the work runs and let go when it returns: no
// bytes, the count of all written as next. A goroutine the work leaves
// behind that writes after that changes nothing, and its write reports
// success.
func TestKeepOutputIsLetGoAtTheEnd(t *testing.T) {
	printed := make(chan struct{})
	release := make(chan struct{})
	resume := make(chan struct{})
	wrote := make(chan struct{})
	tasks := &agenttool.LocalTasks{KeepOutput: 64}
	task, _ := tasks.Start(context.Background(), func(ctx context.Context) (agenttool.Result, error) {
		w := agenttool.TaskWriter(ctx)
		_, _ = io.WriteString(w, "printed\n")
		go func() {
			<-resume
			n, err := io.WriteString(w, "late\n")
			if n != len("late\n") || err != nil {
				t.Errorf("late write: %d, %v; want %d, nil", n, err, len("late\n"))
			}
			close(wrote)
		}()
		close(printed)
		<-release
		return agenttool.Text("done"), nil
	})
	out := task.(agenttool.TaskOutput)
	total := int64(len("printed\n"))
	<-printed
	text, next, err := out.Output(context.Background(), 0)
	if err != nil || string(text) != "printed\n" || next != total {
		t.Fatalf("while running: %q, %d, %v", text, next, err)
	}
	close(release)
	if st := waitDone(t, task); st.Status != agenttool.TaskCompleted {
		t.Fatalf("status %s", st.Status)
	}
	gone := func(when string) {
		t.Helper()
		for _, since := range []int64{0, 3, total} {
			text, next, err := out.Output(context.Background(), since)
			if err != nil || len(text) != 0 || next != total {
				t.Fatalf("%s: Output(%d) = %q, %d, %v; want no bytes and %d", when, since, text, next, err, total)
			}
		}
	}
	gone("ended")
	close(resume)
	<-wrote
	gone("after the late write")
	if st, _ := task.State(context.Background()); st.Status != agenttool.TaskCompleted {
		t.Fatalf("status changed to %s", st.Status)
	}
}

// A running task states no TTL; an ended one the time it ran plus the
// owner's, so that Created plus TTL is its end plus the owner's TTL.
func TestTaskStatesItsTTLFromTheEnd(t *testing.T) {
	for _, ttl := range []time.Duration{0, time.Minute} {
		release := make(chan struct{})
		tasks := &agenttool.LocalTasks{TTL: ttl}
		task, err := tasks.Start(context.Background(), func(context.Context) (agenttool.Result, error) {
			<-release
			return agenttool.Text("done"), nil
		})
		if err != nil {
			t.Fatal(err)
		}
		if st, _ := task.State(context.Background()); st.TTL != 0 {
			t.Fatalf("ttl %v: running states %v", ttl, st.TTL)
		}
		close(release)
		st := waitDone(t, task)
		want := time.Duration(0)
		if ttl > 0 {
			want = st.Updated.Sub(st.Created) + ttl
		}
		if st.TTL != want {
			t.Fatalf("ttl %v: ended states %v, want %v", ttl, st.TTL, want)
		}
	}
}

func TestIsTaskResumerReadsTheDeclaration(t *testing.T) {
	wrap := func(tool agenttool.Tool) agenttool.Tool {
		return agenttool.Wrap(tool, func(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
			return tool.Execute(ctx, call)
		})
	}
	plain := agenttool.New("p", "p", func(context.Context, agenttool.NoArgs) (string, error) { return "", nil })
	if agenttool.IsTaskResumer(plain) || agenttool.IsTaskResumer(wrap(plain)) {
		t.Fatal("a tool built without WithTaskResumer resumes")
	}
	if _, err := agenttool.ResumeTaskOf(context.Background(), plain, agenttool.Background{ID: "x"}); !errors.Is(err, agenttool.ErrTaskLost) {
		t.Fatalf("err %v", err)
	}
	var got agenttool.Background
	resumer := agenttool.New("r", "r", func(context.Context, agenttool.NoArgs) (string, error) { return "", nil },
		agenttool.WithTaskResumer(func(_ context.Context, b agenttool.Background) (agenttool.Task, error) {
			got = b
			return nil, agenttool.ErrTaskLost
		}))
	if !agenttool.IsTaskResumer(resumer) || !agenttool.IsTaskResumer(wrap(resumer)) {
		t.Fatal("a resumer does not say so")
	}
	_, _ = agenttool.ResumeTaskOf(context.Background(), wrap(resumer), agenttool.Background{ID: "t1", Ref: json.RawMessage(`1`)})
	if got.ID != "t1" || string(got.Ref) != "1" {
		t.Fatalf("resumer got %+v", got)
	}
}

func TestACancelSaysWhy(t *testing.T) {
	rec := &records{}
	ctx := agenttool.ContextWithRecorder(context.Background(), rec.fn)
	var inTask string
	task, _ := (&agenttool.LocalTasks{}).Start(ctx, func(ctx context.Context) (agenttool.Result, error) {
		inTask, _ = agenttool.TaskIDFrom(ctx)
		<-ctx.Done()
		return agenttool.Result{}, ctx.Err()
	})
	_ = task.Cancel(agenttool.ContextWithCancelReason(context.Background(), "session closed"))
	st := waitDone(t, task)
	if st.Status != agenttool.TaskCancelled || st.Message != "session closed" || inTask != task.ID() {
		t.Fatalf("state %+v, task id in the work %q", st, inTask)
	}
	got := rec.list()
	if end := got[len(got)-1]; end.Reason != "cancelled: session closed" {
		t.Fatalf("ended record %+v", end)
	}
	if _, ok := agenttool.TaskIDFrom(context.Background()); ok {
		t.Fatal("a task id outside a task")
	}
}
