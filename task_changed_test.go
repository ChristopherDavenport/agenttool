package agenttool

import (
	"context"
	"testing"
	"time"
)

// TestChangedIsNeverMissed follows the safe order (channel, State, wait)
// against a task that flips status as fast as it can: a caller whose
// State read shows the old status is woken.
func TestChangedIsNeverMissed(t *testing.T) {
	tasks := &LocalTasks{AskThroughTask: true}
	release := make(chan struct{})
	task, _ := tasks.Start(context.Background(), func(ctx context.Context) (Result, error) {
		ask, _ := ElicitorFrom(ctx)
		for {
			select {
			case <-release:
				return Text("ok"), nil
			default:
			}
			if _, err := ask(ctx, Elicitation{Message: "q"}); err != nil {
				return Result{}, err
			}
		}
	})
	n, ok := task.(TaskNotifier)
	if !ok {
		t.Fatal("a local task is not a TaskNotifier")
	}
	ctx := context.Background()
	answerer := task.(TaskAnswerer)
	for i := 0; i < 2000; i++ {
		ch := n.Changed()
		st, _ := task.State(ctx)
		if st.Status == TaskInputRequired {
			for k := range st.Questions {
				_ = answerer.Answer(ctx, k, Answer{Action: ActionAccept})
			}
		}
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("iteration %d: a change was missed (state %+v)", i, st)
		}
	}
	close(release)
	for {
		st, _ := task.State(ctx)
		if st.Status.Terminal() {
			break
		}
		for k := range st.Questions {
			_ = answerer.Answer(ctx, k, Answer{Action: ActionAccept})
		}
		select {
		case <-n.Changed():
		case <-task.Done():
		}
	}
	select {
	case <-n.Changed():
	default:
		t.Fatal("Changed after the end is not closed")
	}
}

func TestAQuestionClosesChanged(t *testing.T) {
	tasks := &LocalTasks{AskThroughTask: true}
	task, _ := tasks.Start(context.Background(), func(ctx context.Context) (Result, error) {
		ask, _ := ElicitorFrom(ctx)
		_, err := ask(ctx, Elicitation{Message: "which?"})
		return Text("ok"), err
	})
	n := task.(TaskNotifier)
	ch := n.Changed()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("the question did not close Changed")
	}
	st, _ := task.State(context.Background())
	if st.Status != TaskInputRequired || len(st.Questions) != 1 {
		t.Fatalf("state %+v", st)
	}
	ch = n.Changed()
	for k := range st.Questions {
		_ = task.(TaskAnswerer).Answer(context.Background(), k, Answer{Action: ActionAccept})
	}
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("the answer did not close Changed")
	}
	<-task.Done()
}

// plainTask has no Changed: it is polled by whoever cares.
type plainTask struct{ done chan struct{} }

func (plainTask) ID() string { return "p" }
func (plainTask) State(context.Context) (TaskState, error) {
	return TaskState{Status: TaskWorking}, nil
}
func (p plainTask) Done() <-chan struct{}      { return p.done }
func (plainTask) Cancel(context.Context) error { return nil }

func TestATaskWithoutChangedIsUnaffected(t *testing.T) {
	var task Task = plainTask{done: make(chan struct{})}
	if _, ok := task.(TaskNotifier); ok {
		t.Fatal("plainTask implements TaskNotifier")
	}
	if st, err := task.State(context.Background()); err != nil || st.Status != TaskWorking {
		t.Fatalf("%+v %v", st, err)
	}
}
