package agenttool

// Tasks: a call that answers "started" and finishes later, as RFC 0002
// (docs/rfcs/0002-tasks-and-events.md) defines them.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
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
	// no limit. A remote owner may discard it after. It may change over
	// the task's life: [LocalTasks] states none while a task runs and,
	// once it has ended, the time it ran plus the time it is kept.
	TTL time.Duration
	// Result is the call's result, on a completed task. On a cancelled one
	// it is nil, or holds in its Details alone the owner's record of the end
	// ([Recordable]).
	Result *Result
	// Err is, for a failed task, why it failed; for a completed task, the
	// error its work returned beside its error result, nil when the work
	// succeeded. On a handle that stopped following its task before the
	// task ended, Err wraps [ErrTaskDetached] and Status is the last
	// status the handle saw, which is not terminal: the task may go on at
	// its owner.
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
//
// Experimental: RFC 0002 is a draft; the API may change in a minor
// version.
type Task interface {
	// ID is the task's handle, stable for its life. A remote task's ID
	// is its owner's, which is how a resumed session asks for it again
	// ([TaskResumer]).
	ID() string
	// State reads the task now. An error is failing to read it, not the
	// task failing, which is a state.
	State(ctx context.Context) (TaskState, error)
	// Done is closed once the task's status is terminal, or once the
	// handle can no longer follow it ([ErrTaskDetached]).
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

// TaskNotifier is implemented by a [Task] that says when its state
// changes, so a watcher need not poll [Task.State] for it. Like
// [TaskAnswerer] it is optional: whoever cares polls a task without it.
//
// Changed returns a channel that is closed once the task's state (its
// status, its message or its questions) has changed since the channel
// was obtained. The safe order for a caller is to get the channel, read
// State, then wait on the channel: a change after that State read closes
// the channel already obtained, so none is missed. A close may be
// spurious, the state read again being the same; a caller reads State
// and asks Changed again. Once the task has ended Changed returns a
// channel that is already closed, and State then no longer changes.
type TaskNotifier interface {
	Changed() <-chan struct{}
}

// TaskAbout is implemented by a [Task] that says what its work is, for
// whoever lists work in progress: the command that runs, the agent and what
// it was sent. It is fixed when the task starts, where [TaskState.Message]
// says where the work is now, and the handle has it: reading it asks nobody,
// as a remote task's State may. Read it with [AboutOf]: About called directly
// is the owner's text as it came, of any length and with anything in it.
type TaskAbout interface {
	About() string
}

// maxAbout is the most bytes of what a task is about, and aboutScan how much
// of what its owner says is looked at for them.
const (
	maxAbout  = 200
	aboutScan = 4 << 10
)

// AboutOf is what t says its work is, on one line: the first that is not
// blank, with nothing in it that does not print, cut to 200 bytes. It is ""
// for a task that does not say. It is the owner's text, as its message is, and
// may hold quotes, brackets or a harness's own markers: whoever shows it among
// other things, to a model or a person, quotes it.
func AboutOf(t Task) string {
	if a, ok := t.(TaskAbout); ok {
		return aboutLine(a.About())
	}
	return ""
}

func aboutLine(s string) string {
	if len(s) > aboutScan {
		n := aboutScan
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
	}
	for line := range strings.Lines(s) {
		line = strings.Map(func(r rune) rune {
			switch {
			case unicode.IsSpace(r):
				return ' '
			case !unicode.IsPrint(r):
				return -1
			}
			return r
		}, line)
		if line = strings.Join(strings.Fields(line), " "); line == "" {
			continue
		}
		if len(line) > maxAbout {
			n := maxAbout - len("…")
			for !utf8.RuneStart(line[n]) {
				n--
			}
			line = line[:n] + "…"
		}
		return line
	}
	return ""
}

type aboutKey struct{}

// ContextWithTaskAbout returns ctx carrying what the task started under it is
// about ([TaskAbout]). A tool gives it to the one [RunAsTask] or
// [RunAsTaskFunc] it is for, and keeps ctx for all else: whatever starts a task
// under it says the same. The work does not get it, so a task the work starts
// says its own.
func ContextWithTaskAbout(ctx context.Context, about string) context.Context {
	return context.WithValue(ctx, aboutKey{}, about)
}

// TaskAboutFrom is what [ContextWithTaskAbout] put on ctx, as the tool gave it,
// for a [Tasks] to have the task it starts say it; "" for none.
func TaskAboutFrom(ctx context.Context) string {
	about, _ := ctx.Value(aboutKey{}).(string)
	return about
}

// workOf is fn without what its task is about, and its ref, on its context,
// whatever the harness's Tasks is, and where there is none.
func workOf(fn TaskFunc) TaskFunc {
	return func(ctx context.Context) (Result, error) {
		return fn(ContextWithTaskRef(ContextWithTaskAbout(ctx, ""), nil))
	}
}

// TaskRef is implemented by a [Task] whose work can be found again, or ended,
// after the process that runs it ended: Ref is what its producer needs for that,
// fixed when the task starts, and what the harness that takes the task files in
// its started record ([Background.Ref]). It is opaque to all but the producer,
// which gets it back in [TaskResumer.ResumeTask]. Read it with [TaskRefOf].
type TaskRef interface {
	Ref() json.RawMessage
}

// maxTaskRef is the most bytes of a ref that is one: it goes in a record.
const maxTaskRef = 4 << 10

// TaskRefOf is t's ref, or nil for a task that has none, or whose ref is no
// JSON or more than 4 KiB of it.
func TaskRefOf(t Task) json.RawMessage {
	r, ok := t.(TaskRef)
	if !ok {
		return nil
	}
	ref := r.Ref()
	if len(ref) == 0 || len(ref) > maxTaskRef || !json.Valid(ref) {
		return nil
	}
	return ref
}

type refKey struct{}

// ContextWithTaskRef returns ctx carrying the ref of the task started under it
// ([TaskRef]), from a tool that knows it before the task starts, as
// [ContextWithTaskAbout] carries what it is about; a tool that learns it later
// uses [SetTaskRef], which only a harness in the same process hears of.
func ContextWithTaskRef(ctx context.Context, ref json.RawMessage) context.Context {
	return context.WithValue(ctx, refKey{}, ref)
}

// TaskRefFrom is what [ContextWithTaskRef] put on ctx; nil for none.
func TaskRefFrom(ctx context.Context) json.RawMessage {
	ref, _ := ctx.Value(refKey{}).(json.RawMessage)
	return ref
}

type lostRefKey struct{}

// ContextWithLostTaskRef returns ctx carrying the ref a started record has of a
// task that is looked for again (mcpclient's Remote.ResumeTask, mcpserver's
// TasksOptions.FindTask). It is apart from [ContextWithTaskRef], as it is the word
// of whoever keeps the record: a task started under ctx does not take it for its
// own.
func ContextWithLostTaskRef(ctx context.Context, ref json.RawMessage) context.Context {
	return context.WithValue(ctx, lostRefKey{}, ref)
}

// LostTaskRefFrom is what [ContextWithLostTaskRef] put on ctx; nil for none.
func LostTaskRefFrom(ctx context.Context) json.RawMessage {
	ref, _ := ctx.Value(lostRefKey{}).(json.RawMessage)
	return ref
}

// TaskResumer is an optional property of a tool whose tasks can be
// found again after the process that started them ended. On resuming a
// session, a harness hands it the latest started [Background] record of
// each task that has no ended one, and it returns a handle to the task
// again: a remote server's task by its ID, local work by the Ref its
// producer wrote ([SetTaskRef]). Work it cannot re-attach to, a process
// whose output went with the process that read it, it may end, and it
// then returns an error wrapping [ErrTaskLost] that says what it did,
// which the harness writes as the ended record's reason. A tool that
// does not resume, [IsTaskResumer] false, has tasks the harness records
// as lost.
type TaskResumer interface {
	ResumeTask(ctx context.Context, started Background) (Task, error)
}

// taskResumerDeclared is implemented by the tools this package builds
// and its wrappers, which are TaskResumers whether or not
// [WithTaskResumer] was given, so that IsTaskResumer can tell.
type taskResumerDeclared interface {
	taskResumerDeclared() bool
}

// IsTaskResumer reports whether t finds its tasks again: a tool built
// with [WithTaskResumer], a wrapper around one, or any other
// [TaskResumer]. Its presence alone says nothing for a tool this
// package built.
func IsTaskResumer(t Tool) bool {
	if d, ok := t.(taskResumerDeclared); ok {
		return d.taskResumerDeclared()
	}
	_, ok := t.(TaskResumer)
	return ok
}

// ResumeTaskOf finds the task started names again through t, when t
// resumes tasks ([IsTaskResumer]); otherwise it reports [ErrTaskLost].
func ResumeTaskOf(ctx context.Context, t Tool, started Background) (Task, error) {
	r, ok := t.(TaskResumer)
	if !ok || !IsTaskResumer(t) {
		return nil, ErrTaskLost
	}
	return r.ResumeTask(ctx, started)
}

// TaskFunc is the work a task runs. Its context is detached from the
// call that started it: the call's cancellation does not reach it, its
// values (the recorder, the call, the elicitor, the inbox) do, and the
// task's Cancel cancels it.
type TaskFunc func(ctx context.Context) (Result, error)

// Tasks is a harness's capability to take a call's work as a task. A
// tool finds it on its context ([TasksFrom]) as it finds the
// [Elicitor]. Its presence is the harness saying it takes tasks, which
// is what MCP's per-request extension capability says: a tool MUST NOT
// hand back a task to a harness that did not put one there, since that
// harness would show the immediate result as the call's whole answer.
//
// Experimental: RFC 0002 is a draft; the API may change in a minor
// version.
type Tasks interface {
	// Start runs fn as a task and returns its handle at once. It MUST
	// write the task's started [Background] record, beside the call on
	// ctx, before fn runs, so a session cut at any later point records
	// that the call's work began as this task (RFC 0002, Replay and
	// resume). It MUST give fn the values of ctx, detaching only its
	// cancellation.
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
	fn = workOf(fn)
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

// RunAsTaskFunc is [RunAsTask] for a tool whose immediate result names
// the task, or something the work learns as it starts: immediate is
// called with the handle once the task is started. Without a [Tasks] on
// ctx it runs fn in the call and immediate is not called.
func RunAsTaskFunc(ctx context.Context, fn TaskFunc, immediate func(Task) Result) (Result, error) {
	fn = workOf(fn)
	ts, ok := TasksFrom(ctx)
	if !ok {
		return fn(ctx)
	}
	t, err := ts.Start(ctx, fn)
	if err != nil {
		return Result{}, err
	}
	res := immediate(t)
	res.Task = t
	return res, nil
}

// SetTaskRef writes the started record of the task ctx runs under
// again, carrying ref: what the producer needs to find its work again,
// or end it, after the process that ran it ended (a process group, a
// job id), opaque to everyone else. A reader takes the latest started
// record. Outside a task it does nothing. The handle does not say it, so a
// harness across a wire never hears of it: a tool that knows its ref before
// the task starts gives it with [ContextWithTaskRef].
func SetTaskRef(ctx context.Context, ref json.RawMessage) error {
	lt, ok := ctx.Value(localTaskKey{}).(*localTask)
	if !ok {
		return nil
	}
	return WriteRecord(lt.rec, Background{Phase: BackgroundStarted, Kind: BackgroundKindTask, ID: lt.id, At: lt.state.Created, Ref: ref})
}

// BackgroundKindTask is the Kind of the [Background] records of a task.
const BackgroundKindTask = "task"

// TaskOutput is an optional property of a [Task] whose owner keeps what
// its work prints while it runs, so that it can be read while the work
// runs. It is no record of the task: an owner may let the bytes go when
// the task ends, as [LocalTasks] does, and what is delivered is the
// task's result. since is a byte offset into the whole output; Output
// returns what is still kept from there, and next, the offset after the
// last byte so far. When the owner no longer keeps since, text starts
// later, and next-len(text)-since bytes were dropped.
// It never blocks: a reader that wants to wait waits on Done or a timer.
// MCP has no channel for it in a message; a server that keeps a task's
// output serves it as a resource, read from an offset (RFC 0002, Output
// while it runs), and a remote task whose server keeps none shows its
// message instead.
type TaskOutput interface {
	Output(ctx context.Context, since int64) (text []byte, next int64, err error)
}

// TaskWriter is where the work of a task writes its output, as
// [SetTaskMessage] is where it says how it is going. Outside a task
// whose owner keeps output it is io.Discard. What is written can be read
// while the work runs. Once the work has returned, the output is sealed
// and let go: a write after that is dropped, and reports the length
// written with no error. What the work is to deliver goes in its result.
func TaskWriter(ctx context.Context) io.Writer {
	if b, ok := ctx.Value(outputKey{}).(*tail); ok {
		return b
	}
	return io.Discard
}

type outputKey struct{}

// tail keeps the newest max bytes written, counting all of them, until it
// is sealed, and then only the count. It holds up to 2*max: a write
// appends, and only when the buffer passes 2*max does it move the newest
// max bytes to the front, in place. So a full tail copies once per max
// bytes written and does not reallocate on each write. Output serves the
// newest max of what it holds.
type tail struct {
	mu     sync.Mutex
	buf    []byte
	total  int64
	max    int
	sealed bool
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.sealed {
		return len(p), nil
	}
	t.buf = append(t.buf, p...)
	if len(t.buf) > 2*t.max {
		n := copy(t.buf, t.buf[len(t.buf)-t.max:])
		t.buf = t.buf[:n]
	}
	t.total += int64(len(p))
	return len(p), nil
}

// seal ends the output: the kept bytes are let go and later writes are
// dropped. Output then returns no bytes, and the total as next.
func (t *tail) seal() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.sealed, t.buf = true, nil
}

// Output returns the kept bytes from since, which is raised to the first
// byte kept and lowered to the end, and the offset after the last byte
// written.
func (t *tail) Output(_ context.Context, since int64) ([]byte, int64, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	kept := min(len(t.buf), t.max)
	start := t.total - int64(kept)
	since = min(max(since, start), t.total)
	return append([]byte(nil), t.buf[len(t.buf)-int(t.total-since):]...), t.total, nil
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
	// TTL is how long an ended task is kept, as its state says it; zero
	// states none. A running task states none, and an ended one states
	// the time it ran plus TTL, so that Created plus [TaskState.TTL] is
	// its end plus TTL. LocalTasks keeps tasks until Forget, whatever it
	// says.
	TTL time.Duration
	// AskThroughTask routes the work's questions through the task: an
	// elicitation the work makes turns the task input required, with
	// the question in its state, until [TaskAnswerer.Answer] answers
	// it. Set it where the asker is remote and reads the task, a server
	// serving tasks over MCP. Unset, the work asks the elicitor of the
	// call that started it, which is right for a harness running its own
	// tools.
	AskThroughTask bool
	// KeepOutput is how many bytes of each task's output, what its work
	// writes to [TaskWriter], are kept for [TaskOutput] while the work
	// runs. Zero keeps none, and the handles do not implement TaskOutput.
	// When the work returns the output is sealed and its bytes let go:
	// Output returns none, with the count of all the work wrote as next,
	// which a write a goroutine the work left makes afterwards does not
	// change.
	KeepOutput int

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
	rec := context.WithoutCancel(ContextWithTaskRef(ContextWithTaskAbout(ctx, ""), nil))
	if err := WriteRecord(rec, Background{Phase: BackgroundStarted, Kind: BackgroundKindTask, ID: id, At: now, Ref: TaskRefFrom(ctx)}); err != nil {
		return nil, fmt.Errorf("agenttool: task %s: the started record: %w", id, err)
	}
	wctx, cancel := context.WithCancel(rec)
	lt := &localTask{
		id:      id,
		about:   aboutLine(TaskAboutFrom(ctx)),
		ref:     TaskRefFrom(ctx),
		state:   TaskState{ID: id, Status: TaskWorking, Created: now, Updated: now},
		keep:    l.TTL,
		cancel:  cancel,
		done:    make(chan struct{}),
		waiting: map[string]chan Answer{},
		rec:     rec,
	}
	lt.handle = lt
	if l.KeepOutput > 0 {
		lt.out = &tail{max: l.KeepOutput}
		lt.handle = &outputTask{lt}
		wctx = context.WithValue(wctx, outputKey{}, lt.out)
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
	return lt.handle, nil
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
	return lt.handle, true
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
	about   string
	ref     json.RawMessage
	mu      sync.Mutex
	state   TaskState
	cancel  context.CancelFunc
	done    chan struct{}
	asked   int
	waiting map[string]chan Answer
	// why is the reason the task was cancelled, from the first Cancel
	// that gave one.
	why string
	// keep is the owner's TTL: how long the task is kept once ended.
	keep time.Duration
	// rec carries the call and the recorder the records are written
	// with, without cancellation.
	rec context.Context
	// out keeps the output under KeepOutput, and handle is what Start
	// and Get return: the task, or the task with its output.
	out    *tail
	handle Task
	// changed is the channel Changed handed out since the last change,
	// nil when none was.
	changed chan struct{}
}

// outputTask is a local task whose owner keeps its output.
type outputTask struct{ *localTask }

// Output implements [TaskOutput].
func (t *outputTask) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	return t.out.Output(ctx, since)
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
	// Sealed before the status turns terminal: a reader that sees the end
	// sees the count of all the work wrote, and no later write joins it.
	if t.out != nil {
		t.out.seal()
	}
	t.mu.Lock()
	why := t.why
	t.mu.Unlock()
	t.update(func(s *TaskState) {
		switch {
		case panicked != nil:
			s.Status, s.Err, s.Message = TaskFailed, panicked, panicked.Error()
		case ctx.Err() != nil:
			s.Status = TaskCancelled
			s.Message = why
		case err != nil:
			// The error result keeps the Details and Terminate the work
			// returned beside the error, as an inline call does (the harness
			// copies both onto the error result): a tool's record of what it
			// did before it failed is not dropped by running as a task.
			r := ErrorResult(err)
			r.Details = res.Details
			r.Terminate = res.Terminate
			s.Status, s.Result, s.Err = TaskCompleted, &r, err
		default:
			s.Status, s.Result = TaskCompleted, &res
		}
		s.Questions = nil
	})
	st, _ := t.State(ctx)
	reason := string(st.Status)
	switch {
	case st.Status == TaskFailed && st.Err != nil:
		reason += ": " + st.Err.Error()
	case st.Status == TaskCancelled && st.Message != "":
		reason += ": " + st.Message
	}
	_ = WriteRecord(t.rec, Background{Phase: BackgroundEnded, Kind: BackgroundKindTask, ID: t.id, At: time.Now().UTC(), Reason: reason})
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
	if t.state.Status.Terminal() && t.keep > 0 {
		// TTL counts from Created, and the task is kept from its end.
		t.state.TTL = max(t.state.Updated.Sub(t.state.Created), 0) + t.keep
	}
	if t.changed != nil {
		close(t.changed)
		t.changed = nil
	}
}

// Changed implements [TaskNotifier].
func (t *localTask) Changed() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.state.Status.Terminal() {
		return closedChan
	}
	if t.changed == nil {
		t.changed = make(chan struct{})
	}
	return t.changed
}

var closedChan = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

func (t *localTask) ID() string { return t.id }

// About implements [TaskAbout].
func (t *localTask) About() string { return t.about }

// Ref implements [TaskRef].
func (t *localTask) Ref() json.RawMessage { return t.ref }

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

func (t *localTask) Cancel(ctx context.Context) error {
	if why, ok := cancelReasonFrom(ctx); ok {
		t.mu.Lock()
		if t.why == "" {
			t.why = why
		}
		t.mu.Unlock()
	}
	t.cancel()
	return nil
}

type cancelReasonKey struct{}

// ContextWithCancelReason returns ctx carrying why a task is being
// cancelled, for a [Task.Cancel] made with it: "session closed", "by the
// model", "by the user". An owner that keeps it, [LocalTasks], says it
// in the cancelled state's message and the ended record's reason, so a
// reader tells a close from a cancel. MCP's tasks/cancel carries none;
// a remote owner says what it says.
func ContextWithCancelReason(ctx context.Context, why string) context.Context {
	return context.WithValue(ctx, cancelReasonKey{}, why)
}

func cancelReasonFrom(ctx context.Context) (string, bool) {
	why, ok := ctx.Value(cancelReasonKey{}).(string)
	return why, ok && why != ""
}

// TaskIDFrom returns the ID of the task ctx runs under, and false outside
// one. An inbox reads it to name the task an event came from, and to
// bound each task's events apart from its tool's others.
func TaskIDFrom(ctx context.Context) (string, bool) {
	lt, ok := ctx.Value(localTaskKey{}).(*localTask)
	if !ok {
		return "", false
	}
	return lt.id, true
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
	select {
	case a := <-ch:
		return a, nil
	case <-ctx.Done():
		t.mu.Lock()
		delete(t.waiting, key)
		t.mu.Unlock()
		t.settle(key)
		return Answer{Action: ActionCancel}, ctx.Err()
	}
}

// settle takes the question key out of the task's state.
func (t *localTask) settle(key string) {
	t.update(func(s *TaskState) {
		delete(s.Questions, key)
		if len(s.Questions) == 0 {
			s.Status = TaskWorking
		}
	})
}

// Answer implements [TaskAnswerer]. The question is out of the state when it
// returns, not when the work next runs: who reads the task after answering
// would find the question again, and answer or ask it twice.
func (t *localTask) Answer(_ context.Context, key string, a Answer) error {
	t.mu.Lock()
	ch, ok := t.waiting[key]
	delete(t.waiting, key)
	t.mu.Unlock()
	if ok {
		t.settle(key)
		ch <- a
	}
	return nil
}

// ErrTaskLost is the error of a task its owner no longer has: it ran in
// a process that ended, or expired. A harness that resumes a session
// records a task it cannot resume as failed with it.
var ErrTaskLost = errors.New("agenttool: the task was lost")

// ErrTaskDetached is the error of a handle that can no longer follow
// its task, its owner's connection closed, while the task may still run
// there. Its Done is closed, but its State keeps the last status it saw,
// which is not terminal, with this as Err: the handle stopped, not the
// task. Unlike [ErrTaskLost], the harness keeps the task's started
// record open, so a resumed session finds it again ([TaskResumer]).
var ErrTaskDetached = errors.New("agenttool: the task's owner is no longer reachable")
