package mcpserver

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ChristopherDavenport/agenttool"
)

// agedTask is a task that says its own times, whatever they are.
type agedTask struct {
	agenttool.Task
	created time.Time
}

func (a agedTask) State(context.Context) (agenttool.TaskState, error) {
	return agenttool.TaskState{ID: "theirs", Status: agenttool.TaskWorking, Created: a.created, Updated: a.created}, nil
}
func (agedTask) Done() <-chan struct{} { return nil }

// The interval a server states grows with the time it has had the task, from the
// least to PollInterval, whatever the task says of its age, and never passes a
// PollInterval below the least.
func TestPollIntervalGrowsWithTheTasksAge(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := func(most time.Duration) *TaskServer {
			return &TaskServer{opts: TasksOptions{PollInterval: most}, local: &agenttool.LocalTasks{},
				adopted: map[string]*adoptedTask{}, started: map[string]time.Time{}}
		}
		usual, quick := server(DefaultTaskPollInterval), server(50*time.Millisecond)
		began := time.Now()
		for _, ts := range []*TaskServer{usual, quick} {
			ts.started["own"] = began
			// Not through file, whose expiry would wait for the task's end.
			for id, created := range map[string]time.Time{"old": began.Add(-time.Hour), "future": began.Add(time.Hour), "silent": {}} {
				ts.adopted[id] = &adoptedTask{Task: agedTask{created: created}, id: id, at: began}
			}
		}
		stated := func(ts *TaskServer, id string) time.Duration {
			t.Helper()
			st := agenttool.TaskState{ID: id, Status: agenttool.TaskWorking, Created: began}
			if a := ts.adopted[id]; a != nil {
				var err error
				if st, err = a.State(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			return time.Duration(ts.wire(st, false).PollIntervalMs) * time.Millisecond
		}
		for _, c := range []struct{ age, want time.Duration }{
			{0, 100 * time.Millisecond},
			{time.Second, 100 * time.Millisecond},
			{3 * time.Second, 300 * time.Millisecond},
			{5 * time.Second, 500 * time.Millisecond},
			{time.Hour, 500 * time.Millisecond},
		} {
			time.Sleep(c.age - time.Since(began))
			for _, id := range []string{"own", "old", "future", "silent"} {
				if got := stated(usual, id); got != c.want {
					t.Errorf("%s, had for %v: %v, want %v", id, c.age, got, c.want)
				}
				if got := stated(quick, id); got != 50*time.Millisecond {
					t.Errorf("%s, had for %v, PollInterval 50ms: %v", id, c.age, got)
				}
			}
		}
		if got := stated(usual, "the host's"); got != DefaultTaskPollInterval {
			t.Errorf("a task no call started: %v, want the most", got)
		}
	})
}

// A task a call starts is asked about often at first, and what the server keeps
// of it for that goes with the task.
func TestACallsTaskIsPolledOftenAtFirst(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ts := &TaskServer{opts: TasksOptions{PollInterval: time.Minute, TTL: time.Minute}, local: &agenttool.LocalTasks{},
			adopted: map[string]*adoptedTask{}, started: map[string]time.Time{}}
		task, err := serverTasks{ts}.Start(context.Background(), func(context.Context) (agenttool.Result, error) { return agenttool.Text("done"), nil })
		if err != nil {
			t.Fatal(err)
		}
		if got := ts.pollInterval(task.ID()); got != MinTaskPollInterval {
			t.Errorf("polled after %v", got)
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if len(ts.started) != 0 {
			t.Errorf("%d kept", len(ts.started))
		}
	})
}
