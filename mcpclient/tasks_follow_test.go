package mcpclient

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// pollers is the number of goroutines a Remote has started that follow a
// task.
func pollers() int {
	buf := make([]byte, 1<<20)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			buf = buf[:n]
			break
		}
		buf = make([]byte, 2*len(buf))
	}
	return strings.Count(string(buf), "created by github.com/ChristopherDavenport/agenttool/mcpclient.(*Remote).")
}

// noPollers waits for the pollers of earlier tests, whose remotes are
// closed, to be gone.
func noPollers(t *testing.T) {
	t.Helper()
	eventually(t, "the pollers of earlier tests to end", func() bool { return pollers() == 0 })
}

// followedScript is a working task "t1" polled once a minute, so that the
// reads a test counts on are the ones it asks for.
func followedScript() *scriptedTasks {
	return &scriptedTasks{task: wireTask{TaskID: "t1", Status: "working", PollIntervalMs: 60000, CreatedAt: testNow(), LastUpdatedAt: testNow()}}
}

func resumeT1(t *testing.T, r *Remote) agenttool.Task {
	t.Helper()
	task, err := r.ResumeTask(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func TestATaskFoundAgainHasOneHandleAndOnePoller(t *testing.T) {
	noPollers(t)
	r := newScriptedRemote(t, followedScript())
	first := resumeT1(t, r)
	for range 4 {
		if again := resumeT1(t, r); again != first {
			t.Fatalf("another handle: %p, %p", again, first)
		}
	}
	if n := pollers(); n != 1 {
		t.Fatalf("%d pollers", n)
	}
}

func TestACallsOwnTaskIsTheOneFoundAgain(t *testing.T) {
	noPollers(t)
	f := newTasksFixture(t)
	r := f.connect(t, WithTasks())
	res, err := slowTool(t, r).Execute(withTasks(context.Background()), agenttool.Call{})
	if err != nil || res.Task == nil {
		t.Fatalf("%+v %v", res, err)
	}
	again, err := r.ResumeTask(context.Background(), res.Task.ID())
	if err != nil {
		t.Fatal(err)
	}
	if again != res.Task {
		t.Error("finding the call's task gave another handle")
	}
	if n := pollers(); n != 1 {
		t.Errorf("%d pollers", n)
	}
	close(f.release)
	if st := waitDone(t, res.Task); st.Status != agenttool.TaskCompleted {
		t.Fatalf("end %+v", st)
	}
}

func TestResumesAtOnceMakeOneHandle(t *testing.T) {
	noPollers(t)
	const n = 8
	st := followedScript()
	hold := make(chan struct{})
	st.hold, st.held = hold, make(chan struct{}, n)
	r := newScriptedRemote(t, st)
	tasks := make([]agenttool.Task, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			task, err := r.ResumeTask(context.Background(), "t1")
			if err != nil {
				t.Error(err)
			}
			tasks[i] = task
		}()
	}
	for range n {
		wakes(t, st.held, "every read to be out")
	}
	close(hold)
	wg.Wait()
	for _, task := range tasks[1:] {
		if task != tasks[0] {
			t.Fatal("two handles")
		}
	}
	if got := pollers(); got != 1 {
		t.Fatalf("%d pollers", got)
	}
}

func TestOneQuestionOfATaskFoundAgainIsDeclinedOnce(t *testing.T) {
	st := followedScript()
	st.set("input_required", "k1")
	st.keepAsking = true
	r := newScriptedRemote(t, st, WithQuestionsAsResults())
	for range 3 {
		resumeT1(t, r)
	}
	eventually(t, "the question to be declined", func() bool { return st.updated() > 0 })
	// The answer kicks the poll, which reads the question again.
	time.Sleep(200 * time.Millisecond)
	if n := st.updated(); n != 1 {
		t.Fatalf("declined %d times", n)
	}
}

func TestAHandleFoundAgainTakesTheRead(t *testing.T) {
	st := followedScript()
	r := newScriptedRemote(t, st)
	task := resumeT1(t, r)
	changed := task.(agenttool.TaskNotifier).Changed()

	st.say("half way")
	resumeT1(t, r)
	wakes(t, changed, "the read")
	if got, err := task.State(context.Background()); err != nil || got.Message != "half way" {
		t.Fatalf("state %+v %v", got, err)
	}

	st.set("completed")
	resumeT1(t, r)
	select {
	case <-task.Done():
	default:
		t.Fatal("the end a resume read did not end the handle")
	}
}

// heldResume starts a resume of t1 whose tasks/get the server holds, with the
// task as it is now, until release is called, which returns what the resume
// returned.
func heldResume(t *testing.T, r *Remote, st *scriptedTasks) (release func() agenttool.Task) {
	t.Helper()
	hold := make(chan struct{})
	st.mu.Lock()
	st.hold, st.held = hold, make(chan struct{}, 8)
	held := st.held
	st.mu.Unlock()
	got := make(chan agenttool.Task, 1)
	go func() {
		task, err := r.ResumeTask(context.Background(), "t1")
		if err != nil {
			t.Error(err)
		}
		got <- task
	}()
	wakes(t, held, "the resume's read")
	st.mu.Lock()
	st.hold = nil
	st.mu.Unlock()
	return func() agenttool.Task {
		close(hold)
		return <-got
	}
}

// message is the message of the last read the handle took.
func message(task agenttool.Task) string { return task.(*remoteTask).snapshot().Message }

// A read that a resume began before an answer does not bring back what the
// answer settled.
func TestAResumesReadFromBeforeAnAnswerIsNotTaken(t *testing.T) {
	st := followedScript()
	r := newScriptedRemote(t, st)
	task := resumeT1(t, r)
	st.say("old")
	release := heldResume(t, r, st)

	// The poll the answer kicks is held too, so no newer read lands.
	poll := make(chan struct{})
	defer close(poll)
	st.mu.Lock()
	st.hold = poll
	st.mu.Unlock()
	if err := task.(agenttool.TaskAnswerer).Answer(context.Background(), "k1", agenttool.Answer{Action: agenttool.ActionAccept}); err != nil {
		t.Fatal(err)
	}
	release()
	if m := message(task); m != "" {
		t.Fatalf("the old read was taken: %q", m)
	}
}

func TestAResumesReadOlderThanThePollsIsNotTaken(t *testing.T) {
	st := followedScript()
	r := newScriptedRemote(t, st)
	task := resumeT1(t, r)
	st.say("old")
	release := heldResume(t, r, st)

	st.say("new")
	if got, err := task.State(context.Background()); err != nil || got.Message != "new" {
		t.Fatalf("state %+v %v", got, err)
	}
	release()
	if m := message(task); m != "new" {
		t.Fatalf("message %q", m)
	}
}

func TestAResumesReadOlderThanAHandleMadeSinceIsNotTaken(t *testing.T) {
	st := followedScript()
	r := newScriptedRemote(t, st)
	st.say("old")
	release := heldResume(t, r, st)

	st.say("new")
	task := resumeT1(t, r)
	if older := release(); older != task {
		t.Fatal("two handles")
	}
	if m := message(task); m != "new" {
		t.Fatalf("message %q", m)
	}
}

// followed is the number of handles the remote holds.
func followed(r *Remote) int {
	r.followedMu.Lock()
	defer r.followedMu.Unlock()
	return len(r.followed)
}

// A handle that has ended is not held, however it ended.
func TestAnEndedHandleIsNotHeld(t *testing.T) {
	for _, tc := range []struct {
		name string
		end  func(*testing.T, *Remote, *scriptedTasks, agenttool.Task)
		// again is whether the task can be found once more.
		again bool
	}{
		{"completed", func(t *testing.T, _ *Remote, st *scriptedTasks, task agenttool.Task) {
			st.set("completed")
			if _, err := task.State(context.Background()); err != nil {
				t.Fatal(err)
			}
		}, true},
		{"lost, by the handle's own read", func(t *testing.T, _ *Remote, st *scriptedTasks, task agenttool.Task) {
			st.lose(true)
			if _, err := task.State(context.Background()); err != nil {
				t.Fatal(err)
			}
			st.lose(false)
		}, true},
		{"lost, by a resume's read", func(t *testing.T, r *Remote, st *scriptedTasks, task agenttool.Task) {
			st.lose(true)
			if _, err := r.ResumeTask(context.Background(), "t1"); !errors.Is(err, agenttool.ErrTaskLost) {
				t.Fatalf("resume of a lost task: %v", err)
			}
			select {
			case <-task.Done():
			default:
				t.Fatal("the held handle goes on")
			}
			if got, _ := task.State(context.Background()); got.Status != agenttool.TaskFailed || !errors.Is(got.Err, agenttool.ErrTaskLost) {
				t.Fatalf("held: %+v", got)
			}
			st.lose(false)
		}, true},
		{"detached, at close", func(t *testing.T, r *Remote, _ *scriptedTasks, _ agenttool.Task) {
			_ = r.Close()
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := followedScript()
			r := newScriptedRemote(t, st)
			task := resumeT1(t, r)
			if n := followed(r); n != 1 {
				t.Fatalf("%d held", n)
			}
			tc.end(t, r, st, task)
			waitDone(t, task)
			if n := followed(r); n != 0 {
				t.Fatalf("%d held after the end", n)
			}
			if !tc.again {
				return
			}
			st.set("working")
			next := resumeT1(t, r)
			if next == task {
				t.Fatal("the ended handle was given again")
			}
			select {
			case <-next.Done():
				t.Fatal("the new handle has ended")
			default:
			}
		})
	}
}

// The handle that keeps output is found again as one.
func TestAHandleFoundAgainIsOfTheSameKind(t *testing.T) {
	st := followedScript()
	r := newScriptedRemote(t, st)
	first := r.newRemoteTask(st.task, sdk.Meta{TaskOutputMetaKey: handBlobURI})
	again := resumeT1(t, r)
	if _, ok := again.(agenttool.TaskOutput); !ok || again != first {
		t.Fatalf("found %T, held %T", again, first)
	}
}
