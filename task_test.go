package agenttool_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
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
