package agenttool

// Tasks: a call that answers "started" and finishes later. This is the
// draft API of RFC 0002 (docs/rfcs/0002-tasks-and-events.md); it is a sketch, and
// every name in it may change before the RFC leaves draft.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime/debug"
	"strconv"
	"sync"
	"time"
)

// TaskStatus is where a task is in its life. The values are MCP's
// (io.modelcontextprotocol/tasks, protocol revision 2026-07-28) byte for
// byte, so the MCP binding copies them across.
type TaskStatus string

const (
	// TaskWorking is a task still running.
	TaskWorking TaskStatus = "working"
	// TaskInputRequired is a task waiting on answers to its
	// [TaskState.Questions]; see [TaskAnswerer].
	TaskInputRequired TaskStatus = "input_required"
	// TaskCompleted is a task that produced its result. A tool error is
	// a completed task whose result is the error result, as it is for a
	// call that did not run as a task: the call ran and said it failed.
	TaskCompleted TaskStatus = "completed"
	// TaskFailed is a task that could not produce a result at all: the
	// work panicked, was lost with the process that ran it, expired, or
	// the transport to it failed. [TaskState.Err] says which.
	TaskFailed TaskStatus = "failed"
	// TaskCancelled is a task that stopped because it was cancelled.
	TaskCancelled TaskStatus = "cancelled"
)

// Terminal reports whether s is an end: completed, failed or cancelled.
func (s TaskStatus) Terminal() bool {
	return s == TaskCompleted || s == TaskFailed || s == TaskCancelled
}

// TaskState is a task as seen at one moment.
type TaskState struct {
	ID     string
	Status TaskStatus
	// Message describes the state for a reader, the model included:
	// progress while working, what is wanted while input is required,
	// why it failed. May be empty.
	Message string
	// Created and Updated are when the task began and last changed.
	Created, Updated time.Time
	// TTL is how long after Created the task's owner keeps it; zero is
	// no limit. A remote owner may discard it after.
	TTL time.Duration
	// Result is the call's result, on a completed task only.
	Result *Result
	// Err is why the task failed, on a failed task only.
	Err error
	// Questions are what the task waits on, keyed by an id unique over
	// the task's life, on a task whose status is input required only.
	Questions map[string]Elicitation
}

// Task is the handle of a call's work that goes on after the call
// returned. A tool hands one back in [Result.Task]; the harness, not
// the tool, then owns waiting for it, reading its end and recording it.
//
// Done is the signal: a harness waits on it and never polls. A task
// whose owner is remote closes Done from whatever its binding offers,
// a push or polling, so how the end is learned is the binding's and not
// the harness's.
type Task interface {
	// ID is the task's handle, stable for its life. A remote task's ID
	// is its owner's, which is how a resumed session asks for it again
	// ([TaskResumer]).
	ID() string
	// State reads the task now. An error is failing to read it, not the
	// task failing, which is a state.
	State(ctx context.Context) (TaskState, error)
	// Done is closed once the task's status is terminal.
	Done() <-chan struct{}
	// Cancel asks the task to stop. It is cooperative, as MCP's is: it
	// returns once the request is taken, the task may still end in
	// another status if the work finished first, and Done is closed
	// when it has ended.
	Cancel(ctx context.Context) error
}

// TaskAnswerer is implemented by a [Task] that can be given the answers
// to its questions: MCP's tasks/update. An answer to a key not
// outstanding is ignored, as MCP says.
type TaskAnswerer interface {
	Answer(ctx context.Context, key string, a Answer) error
}

// TaskResumer is an optional property of a tool whose tasks outlive the
// process that started them, a remote server's: given the ID of a task
// it handed back before, it returns a handle to it again. A harness
// that keeps the IDs of tasks still running when a session stops calls
// it on resume. A tool without it has tasks that end with the process,
// and the harness records them as failed, lost.
type TaskResumer interface {
	ResumeTask(ctx context.Context, id string) (Task, error)
}

// ResumeTaskOf finds the task id of t again, when t is a [TaskResumer];
// otherwise, or when it finds none, it reports [ErrTaskLost].
func ResumeTaskOf(ctx context.Context, t Tool, id string) (Task, error) {
	r, ok := t.(TaskResumer)
	if !ok {
		return nil, ErrTaskLost
	}
	return r.ResumeTask(ctx, id)
}

// TaskFunc is the work a task runs. Its context is detached from the
// call that started it: the call's cancellation does not reach it, its
// values (the recorder, the call, the elicitor) do, and the task's
// Cancel cancels it.
type TaskFunc func(ctx context.Context) (Result, error)

// Tasks is a harness's capability to take a call's work as a task. A
// tool finds it on its context ([TasksFrom]) as it finds the
// [Elicitor]. Its presence is the harness saying it takes tasks, which
// is what MCP's per-request extension capability says: a tool MUST NOT
// hand back a task to a harness that did not put one there, since that
// harness would show the immediate result as the call's whole answer.
type Tasks interface {
	// Start runs fn as a task and returns its handle at once.
	Start(ctx context.Context, fn TaskFunc) (Task, error)
}

type tasksKey struct{}

// ContextWithTasks returns ctx carrying t. A nil t removes any already
// on the context, so a tool under it runs its work in the call.
func ContextWithTasks(ctx context.Context, t Tasks) context.Context {
	return context.WithValue(ctx, tasksKey{}, t)
}

// TasksFrom returns the task capability on ctx, if any.
func TasksFrom(ctx context.Context) (Tasks, bool) {
	t, ok := ctx.Value(tasksKey{}).(Tasks)
	return t, ok && t != nil
}

// RunAsTask is how a tool decides to be a task. With a [Tasks] on ctx
// it starts fn there and returns immediate, the result the model reads
// now (MCP's model-immediate-response), with the task in it. Without
// one it runs fn in the call and returns its result, so the same tool
// works under a harness that takes no tasks, only slower.
func RunAsTask(ctx context.Context, immediate Result, fn TaskFunc) (Result, error) {
	ts, ok := TasksFrom(ctx)
	if !ok {
		return fn(ctx)
	}
	t, err := ts.Start(ctx, fn)
	if err != nil {
		return Result{}, err
	}
	immediate.Task = t
	return immediate, nil
}

// SetTaskMessage sets the message of the task ctx runs under, for work
// to say how it is going. Outside a task it does nothing.
func SetTaskMessage(ctx context.Context, msg string) {
	if lt, ok := ctx.Value(localTaskKey{}).(*localTask); ok {
		lt.update(func(s *TaskState) { s.Message = msg })
	}
}

// LocalTasks is [Tasks] in this process: the reference implementation,
// for a harness running its own tools and for a server serving them as
// tasks. Its tasks end with the process.
type LocalTasks struct {
	// TTL is the TTL each task states; zero for none. LocalTasks keeps
	// tasks until Forget, whatever it says.
	TTL time.Duration
	// AskThroughTask routes the work's questions through the task: an
	// elicitation the work makes turns the task input required, with
	// the question in its state, until [TaskAnswerer.Answer] answers
	// it. Set it where the asker is remote and reads the task, a server
	// serving tasks over MCP. Unset, the work asks the elicitor of the
	// call that started it, which is right for a harness running its own
	// tools.
	AskThroughTask bool

	mu    sync.Mutex
	tasks map[string]*localTask
}

// Start implements [Tasks].
func (l *LocalTasks) Start(ctx context.Context, fn TaskFunc) (Task, error) {
	id, err := taskID()
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	wctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	lt := &localTask{
		id:      id,
		state:   TaskState{ID: id, Status: TaskWorking, Created: now, Updated: now, TTL: l.TTL},
		cancel:  cancel,
		done:    make(chan struct{}),
		waiting: map[string]chan Answer{},
	}
	wctx = context.WithValue(wctx, localTaskKey{}, lt)
	if l.AskThroughTask {
		wctx = ContextWithElicitor(wctx, lt.ask)
	}
	l.mu.Lock()
	if l.tasks == nil {
		l.tasks = map[string]*localTask{}
	}
	l.tasks[id] = lt
	l.mu.Unlock()
	go lt.run(wctx, fn)
	return lt, nil
}

// Get returns the task with id, which is how a server answers
// tasks/get, tasks/update and tasks/cancel. An unknown id is false.
func (l *LocalTasks) Get(id string) (Task, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	lt, ok := l.tasks[id]
	if !ok {
		return nil, false
	}
	return lt, true
}

// Forget drops an ended task, so Get no longer finds it. A task still
// running is kept.
func (l *LocalTasks) Forget(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if lt, ok := l.tasks[id]; ok {
		select {
		case <-lt.done:
			delete(l.tasks, id)
		default:
		}
	}
}

type localTaskKey struct{}

type localTask struct {
	id      string
	mu      sync.Mutex
	state   TaskState
	cancel  context.CancelFunc
	done    chan struct{}
	asked   int
	waiting map[string]chan Answer
}

func taskID() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("agenttool: task id: %w", err)
	}
	return hex.EncodeToString(b), nil
}

func (t *localTask) run(ctx context.Context, fn TaskFunc) {
	res, err, panicked := func() (res Result, err error, panicked error) {
		defer func() {
			if v := recover(); v != nil {
				panicked = &PanicError{Tool: "task", Value: v, Stack: debug.Stack()}
			}
		}()
		res, err = fn(ctx)
		return res, err, nil
	}()
	t.update(func(s *TaskState) {
		switch {
		case panicked != nil:
			s.Status, s.Err, s.Message = TaskFailed, panicked, panicked.Error()
		case ctx.Err() != nil:
			s.Status = TaskCancelled
		case err != nil:
			r := ErrorResult(err)
			s.Status, s.Result = TaskCompleted, &r
		default:
			s.Status, s.Result = TaskCompleted, &res
		}
		s.Questions = nil
	})
	t.cancel()
	close(t.done)
}

func (t *localTask) update(fn func(*TaskState)) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state.Status.Terminal() {
		return
	}
	fn(&t.state)
	t.state.Updated = time.Now().UTC()
}

func (t *localTask) ID() string { return t.id }

func (t *localTask) State(context.Context) (TaskState, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.state
	if len(s.Questions) > 0 {
		qs := make(map[string]Elicitation, len(s.Questions))
		for k, q := range s.Questions {
			qs[k] = q
		}
		s.Questions = qs
	}
	return s, nil
}

func (t *localTask) Done() <-chan struct{} { return t.done }

func (t *localTask) Cancel(context.Context) error {
	t.cancel()
	return nil
}

// ask is the elicitor of work under AskThroughTask: the question goes
// into the task's state, which turns input required, until Answer.
func (t *localTask) ask(ctx context.Context, q Elicitation) (Answer, error) {
	ch := make(chan Answer, 1)
	t.mu.Lock()
	t.asked++
	key := "q" + strconv.Itoa(t.asked)
	t.waiting[key] = ch
	t.mu.Unlock()
	t.update(func(s *TaskState) {
		if s.Questions == nil {
			s.Questions = map[string]Elicitation{}
		}
		s.Questions[key] = q
		s.Status = TaskInputRequired
	})
	defer t.update(func(s *TaskState) {
		delete(s.Questions, key)
		if len(s.Questions) == 0 {
			s.Status = TaskWorking
		}
	})
	select {
	case a := <-ch:
		return a, nil
	case <-ctx.Done():
		t.mu.Lock()
		delete(t.waiting, key)
		t.mu.Unlock()
		return Answer{Action: ActionCancel}, ctx.Err()
	}
}

// Answer implements [TaskAnswerer].
func (t *localTask) Answer(_ context.Context, key string, a Answer) error {
	t.mu.Lock()
	ch, ok := t.waiting[key]
	delete(t.waiting, key)
	t.mu.Unlock()
	if ok {
		ch <- a
	}
	return nil
}

// ErrTaskLost is the error of a task its owner no longer has: it ran in
// a process that ended, or expired. A harness that resumes a session
// records a task it cannot resume as failed with it.
var ErrTaskLost = errors.New("agenttool: the task was lost")
