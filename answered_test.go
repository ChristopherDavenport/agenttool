package agenttool

import (
	"context"
	"testing"
)

// TestAnAnsweredQuestionIsGoneOnceAnswerReturns: a reader that answers a
// task's question and reads the task next does not find the question there,
// whether or not the work has run since.
func TestAnAnsweredQuestionIsGoneOnceAnswerReturns(t *testing.T) {
	for range 500 {
		lt := &LocalTasks{AskThroughTask: true}
		task, err := lt.Start(t.Context(), func(ctx context.Context) (Result, error) {
			ask, _ := ElicitorFrom(ctx)
			a, err := ask(ctx, Elicitation{Message: "?"})
			return Text(string(a.Action)), err
		})
		if err != nil {
			t.Fatal(err)
		}
		var st TaskState
		for len(st.Questions) == 0 {
			ch := task.(TaskNotifier).Changed()
			if st, _ = task.State(t.Context()); len(st.Questions) == 0 {
				<-ch
			}
		}
		for key := range st.Questions {
			if err := task.(TaskAnswerer).Answer(t.Context(), key, Answer{Action: ActionAccept}); err != nil {
				t.Fatal(err)
			}
		}
		if st, _ := task.State(t.Context()); len(st.Questions) != 0 || st.Status == TaskInputRequired {
			t.Fatalf("after the answer: %+v", st)
		}
		<-task.Done()
		if st, _ := task.State(t.Context()); st.Result == nil || st.Result.Output.Text != "accept" {
			t.Fatalf("end: %+v", st)
		}
	}
}
