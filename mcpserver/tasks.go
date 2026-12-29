package mcpserver

// The server half of MCP Tasks (io.modelcontextprotocol/tasks,
// SEP-2663): a tool that hands back an [agenttool.Result.Task] to a
// client that declared the extension is answered with a
// CreateTaskResult, and the task is served by tasks/get, tasks/update
// and tasks/cancel from an [agenttool.LocalTasks], as agenttool's RFC
// 0002 defines it.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// TasksExtension is the extension id of MCP Tasks; mcpclient's byte for
// byte.
//
// Tasks are experimental: the extension is defined for protocol
// revision 2026-07-28 and later, and agenttool's RFC 0002 is a draft;
// the API may change in a minor version.
const TasksExtension = "io.modelcontextprotocol/tasks"

// The methods of the extension this package serves.
const (
	TasksGetMethod    = "tasks/get"
	TasksUpdateMethod = "tasks/update"
	TasksCancelMethod = "tasks/cancel"
)

// ImmediateResponseMetaKey is the _meta key of a CreateTaskResult under
// which the server gives the text the model reads at once.
const ImmediateResponseMetaKey = "io.modelcontextprotocol/model-immediate-response"

// TasksCodeMissingCapability is the error of a tasks method a client
// makes without having declared the extension (SEP-2575, Missing
// Required Capabilities).
const TasksCodeMissingCapability = -32021

// Defaults of [TasksOptions].
const (
	DefaultTaskTTL          = 10 * time.Minute
	DefaultTaskPollInterval = 500 * time.Millisecond
	// MinTaskPollInterval is the least pollIntervalMs a server states of
	// its own accord, for a task that has just started.
	MinTaskPollInterval = 100 * time.Millisecond
	// DefaultTaskOutputBytes is how many bytes of each task's output are
	// kept under [TasksOptions.KeepOutput]: the newest, the rest dropped.
	DefaultTaskOutputBytes = 1 << 20
)

// TaskOutputURITemplate is the URI template under which a server that
// keeps tasks' output serves it ([TasksOptions.KeepOutput]): the output
// of task taskId while it runs, read from an offset with ?offset=N&limit=M
// (see [AddBlobTemplate]).
const TaskOutputURITemplate = "agenttool://tasks/{taskId}/output{?offset,limit}"

// TaskOutputMetaKey is the _meta key of a task's result, the
// CreateTaskResult and a tasks/get result, under which a server that
// serves the task's output names the URI it is read at, the template
// with no query. Absent for a task whose output is not served. mcpclient
// reads it; its copy is byte for byte this.
const TaskOutputMetaKey = "io.github.christopherdavenport.agenttool/output"

// TaskAboutMetaKey is the _meta key of the same two results under which a
// server says what a task is about ([agenttool.TaskAbout]). Absent for a task
// that does not say. mcpclient reads it; its copy is byte for byte this.
const TaskAboutMetaKey = "io.github.christopherdavenport.agenttool/about"

// TaskRefMetaKey is the _meta key under which the same two results carry a
// task's ref ([agenttool.TaskRef]), which the client keeps and gives back on
// the tasks/get that looks for the task after a restart, for
// [TasksOptions.FindTask]. mcpclient's copy is byte for byte this.
const TaskRefMetaKey = "io.github.christopherdavenport.agenttool/ref"

// The parts of a task's output URI around its id.
const (
	taskOutputPrefix = "agenttool://tasks/"
	taskOutputSuffix = "/output"
)

// TasksOptions tunes [AddTasks].
type TasksOptions struct {
	// TTL is how long an ended task is kept, for a client to fetch its
	// result; zero is [DefaultTaskTTL]. It is counted from the end: a
	// running task is kept as long as it runs and states a ttlMs of null,
	// and an ended one states the time it ran plus TTL, ttlMs being
	// counted from createdAt. It is forgotten once TTL has passed since
	// the server saw it end. A handle a tool handed back that stopped
	// following its task, its Done closed with no terminal status, counts
	// from then the same way.
	TTL time.Duration
	// PollInterval is the most pollIntervalMs the server asks of clients;
	// zero is [DefaultTaskPollInterval]. A task the server has not had for
	// long is asked about more often, a tenth of that time apart and
	// [MinTaskPollInterval] at the least, so that the end of short work is heard of soon and a
	// long wait costs no more than PollInterval says.
	PollInterval time.Duration
	// KeepOutput serves tasks' output at [TaskOutputURITemplate] as a
	// blob a client reads from an offset, for reading while the work
	// runs; the result is what is delivered. Of a task the server started,
	// what its work writes to [agenttool.TaskWriter] is kept, the newest
	// [DefaultTaskOutputBytes] of it, until the work returns. A task a
	// tool handed back is served when it is an [agenttool.TaskOutput]:
	// each read goes to that task, and the server keeps no copy. A
	// task whose output is served says so under [TaskOutputMetaKey]. Off,
	// no output is kept and no template is served.
	KeepOutput bool
	// FindTask finds a task the server does not serve, by the id a client
	// asks tasks/get, tasks/update or tasks/cancel about: one a server
	// before this one served, or one whose TTL had passed, which is then
	// served for another TTL. Nil, the default, and such an id is not
	// found.
	//
	// A client that kept the task's ref ([agenttool.TaskRef]) gives it on ctx
	// ([agenttool.LostTaskRefFrom]) as it looks for the task again: what the client
	// says, which may be made up, so a host checks it before it acts on it.
	//
	// An error wrapping [agenttool.ErrTaskLost] says there is no such task,
	// as a nil task with no error does, and what it says beyond that the client
	// is told: what was done with the work the ref names, say. Another error is an internal error
	// to the client, not a lost task. A harness that resumes a task once
	// may take an error as its loss, so a host that cannot reach the task's
	// owner yet returns a task that goes on looking for it, and an error
	// only when it knows. Two requests for one id may call it at the same
	// time, and one task is served: a find must be harmless to repeat. The
	// task must not depend on ctx, which ends with the request. A found
	// task's Created and Updated are what its expiry is stated by: one that
	// ended long ago and reports those times states an expiry already past,
	// though it is kept for another TTL.
	//
	// Setting it also serves a task a tool hands back under its own ID
	// instead of a fresh one, since only that can be found later. By setting
	// it the host promises that those ids are stable and unique on this
	// server, and that the server is for one caller: whoever is connected
	// may reach any task it can name. A task handed back again as the same
	// value (==) is the same served task. One whose id is empty, is not
	// UTF-8, or is that of another task still served, a second value for
	// the same work among them, gets a fresh id and is not found later.
	FindTask func(ctx context.Context, id string) (agenttool.Task, error)
}

// TaskServer serves the tasks of the tools on one server.
type TaskServer struct {
	opts  TasksOptions
	local *agenttool.LocalTasks

	mu sync.Mutex
	// asked keeps the MCP form of each question a task asked, by task id
	// and key, so a URL question keeps its elicitation id across reads
	// and an answer is checked against what was asked.
	asked map[string]map[string]question
	// adopted holds the tasks tools handed back, or FindTask found, that the
	// local store does not hold, by the id served to clients.
	adopted map[string]*adoptedTask
	// started is when a task of the local store that a tools/call began was
	// started, by this server's clock, for pollInterval.
	started map[string]time.Time
}

// AddTasks serves MCP Tasks on s for the tools mcpserver serves there.
// Tasks are used on protocol 2026-07-28 and later, which the extension is
// defined for. A tools/call of such a request whose client declared
// [TasksExtension] in the request's capabilities runs its tool with a
// [agenttool.Tasks] on the context,
// whose questions go through the task ([agenttool.LocalTasks]
// AskThroughTask); a tool that hands back a task is answered with a
// CreateTaskResult carrying the tool's immediate output under
// [ImmediateResponseMetaKey]. tasks/get, tasks/update and tasks/cancel
// are served, refused with [TasksCodeMissingCapability] for a client
// that did not declare the extension and with -32602 for an id the
// server does not have, nor [TasksOptions.FindTask] finds. The extension
// is advertised in the server's capabilities to server/discover.
//
// A request of an older protocol is one of a client that did not declare
// the extension, whatever it said at initialize: its tools find no
// [agenttool.Tasks] and run in the call, which is answered when the work
// ends, the tasks methods are refused, and initialize does not advertise
// the extension.
//
// Tasks live in this process; any client that knows a task's id may
// read, answer and cancel it, so ids are 128 random bits, but for a tool's
// own under [TasksOptions.FindTask]. The id is the only guard on a task's
// output too: reading it does not require the client to have declared the
// tasks extension.
//
// Experimental: the SEP's wire may change under it, and RFC 0002 is a
// draft; the API may change in a minor version.
func AddTasks(s *sdk.Server, o TasksOptions) (*TaskServer, error) {
	if o.TTL <= 0 {
		o.TTL = DefaultTaskTTL
	}
	if o.PollInterval <= 0 {
		o.PollInterval = DefaultTaskPollInterval
	}
	ts := &TaskServer{
		opts:  o,
		local: &agenttool.LocalTasks{TTL: o.TTL, AskThroughTask: true},
		asked: map[string]map[string]question{},

		adopted: map[string]*adoptedTask{},
		started: map[string]time.Time{},
	}
	if o.KeepOutput {
		ts.local.KeepOutput = DefaultTaskOutputBytes
		AddBlobTemplate(s, &sdk.ResourceTemplate{
			URITemplate: TaskOutputURITemplate,
			Name:        "task-output",
			Description: "The output a task writes while it runs, from an offset: ?offset=N&limit=M.",
			MIMEType:    "text/plain",
		}, ts.outputSource)
	}
	if err := sdk.AddReceivingCustomMethod(s, TasksGetMethod, ts.handleGet); err != nil {
		return nil, fmt.Errorf("mcpserver: %w", err)
	}
	if err := sdk.AddReceivingCustomMethod(s, TasksUpdateMethod, ts.handleUpdate); err != nil {
		return nil, fmt.Errorf("mcpserver: %w", err)
	}
	if err := sdk.AddReceivingCustomMethod(s, TasksCancelMethod, ts.handleCancel); err != nil {
		return nil, fmt.Errorf("mcpserver: %w", err)
	}
	s.AddReceivingMiddleware(ts.middleware)
	return ts, nil
}

// taskMeta is the _meta that says what t, a task as the server serves it, is
// about, when t says it, and names where its output is read, when the server
// keeps output and t has some to read ([outputOf]). The URI holds the id
// served.
func (ts *TaskServer) taskMeta(t agenttool.Task) sdk.Meta {
	meta := sdk.Meta{}
	if about := agenttool.AboutOf(t); about != "" {
		meta[TaskAboutMetaKey] = about
	}
	if ref := agenttool.TaskRefOf(t); ref != nil {
		meta[TaskRefMetaKey] = ref
	}
	if _, ok := outputOf(t); ok && ts.opts.KeepOutput {
		// The id is one segment of the URI, whatever bytes a tool's own holds.
		id := strings.ReplaceAll(url.QueryEscape(t.ID()), "+", "%20")
		meta[TaskOutputMetaKey] = taskOutputPrefix + id + taskOutputSuffix
	}
	return meta
}

// outputOf is where the output of t, a task as the server serves it, is
// read: t itself for one of the server's own tasks, and for an adopted one
// the task behind it, which is read through with no copy kept.
func outputOf(t agenttool.Task) (agenttool.TaskOutput, bool) {
	if a, ok := t.(interface{ behind() agenttool.Task }); ok {
		t = a.behind()
	}
	out, ok := t.(agenttool.TaskOutput)
	return out, ok
}

// outputSource finds the output of the task uri names, by the id in it,
// when the task is still served and has output to read ([outputOf]).
func (ts *TaskServer) outputSource(_ context.Context, uri string) (BlobSource, error) {
	rest, ok := strings.CutPrefix(uri, taskOutputPrefix)
	if !ok {
		return nil, sdk.ResourceNotFoundError(uri)
	}
	id, ok := strings.CutSuffix(rest, taskOutputSuffix)
	if !ok || id == "" || strings.Contains(id, "/") {
		return nil, sdk.ResourceNotFoundError(uri)
	}
	id, err := url.PathUnescape(id)
	if err != nil {
		return nil, sdk.ResourceNotFoundError(uri)
	}
	t, ok := ts.served(id)
	if !ok {
		return nil, sdk.ResourceNotFoundError(uri)
	}
	out, ok := outputOf(t)
	if !ok {
		return nil, sdk.ResourceNotFoundError(uri)
	}
	return taskBlob{task: t, out: out}, nil
}

// taskBlob is a task's output as a [BlobSource].
type taskBlob struct {
	task agenttool.Task
	out  agenttool.TaskOutput
}

// Read implements [BlobSource]. The end is read before the output, so a
// Done the reader sees means the output is final. For one of the server's
// own tasks the work returned before the task ended; for one a tool handed
// back, the output is final once its own owner has ended it. A task that
// ends between the two reads is said not to be done, and the next read
// says it is. A Done closed by a handle that only stopped following its
// task ([agenttool.ErrTaskDetached]), whose status is not terminal, is not
// an end.
func (b taskBlob) Read(ctx context.Context, offset, limit int64) (BlobChunk, error) {
	done := false
	select {
	case <-b.task.Done():
		st, err := b.task.State(ctx)
		if err != nil {
			return BlobChunk{}, err
		}
		done = st.Status.Terminal()
	default:
	}
	text, next, err := b.out.Output(ctx, offset)
	if err != nil {
		return BlobChunk{}, err
	}
	start := next - int64(len(text))
	if limit > 0 && int64(len(text)) > limit {
		text = text[:limit]
	}
	return BlobChunk{Data: text, Offset: start, Size: next, Done: done}, nil
}

// Tasks returns the store the server's tasks live in.
func (ts *TaskServer) Tasks() *agenttool.LocalTasks { return ts.local }

// The extension's wire types.

type wireTask struct {
	TaskID         string                     `json:"taskId"`
	Status         string                     `json:"status"`
	StatusMessage  string                     `json:"statusMessage,omitempty"`
	CreatedAt      string                     `json:"createdAt"`
	LastUpdatedAt  string                     `json:"lastUpdatedAt"`
	TTLMs          *int64                     `json:"ttlMs"`
	PollIntervalMs int64                      `json:"pollIntervalMs,omitempty"`
	Result         json.RawMessage            `json:"result,omitempty"`
	Error          json.RawMessage            `json:"error,omitempty"`
	InputRequests  map[string]json.RawMessage `json:"inputRequests,omitempty"`
}

type taskResult struct {
	sdk.ResultBase
	ResultType string `json:"resultType"`
	wireTask
}

type taskParams struct {
	sdk.ParamsBase
	TaskID string `json:"taskId"`
}

type updateTaskParams struct {
	sdk.ParamsBase
	TaskID         string                     `json:"taskId"`
	InputResponses map[string]json.RawMessage `json:"inputResponses"`
}

type emptyTaskResult struct {
	sdk.ResultBase
	ResultType string `json:"resultType"`
}

// A tools/call that takes tasks.

// taskSlotKey carries, on the context of a tools/call from a client that
// takes tasks, where the handler leaves a task the tool handed back.
type taskSlotKey struct{}

type taskSlot struct {
	mu   sync.Mutex
	task agenttool.Task
}

// callResultOf maps what a tool returned to the call's result, as
// [resultOf] does, for a call that may have handed back a task: under a
// tools/call that takes tasks the task is left for [TaskServer] and the
// immediate output is the result; elsewhere, a task some other harness
// started is waited for and its end is the result.
func callResultOf(ctx context.Context, res agenttool.Result, err error) *sdk.CallToolResult {
	if err != nil || res.Task == nil {
		return resultOf(res, err)
	}
	if slot, ok := ctx.Value(taskSlotKey{}).(*taskSlot); ok {
		slot.mu.Lock()
		slot.task = res.Task
		slot.mu.Unlock()
		res.Task = nil
		return resultOf(res, nil)
	}
	t := res.Task
	select {
	case <-t.Done():
	case <-ctx.Done():
		_ = t.Cancel(context.WithoutCancel(ctx))
		return errorResult(ctx.Err())
	}
	st, err := t.State(ctx)
	switch {
	case err != nil:
		return errorResult(err)
	case st.Status == agenttool.TaskCompleted && st.Result != nil && st.Err != nil:
		// The work's error, with the record its error result kept: isError
		// as tasks/get says it, the record in _meta.
		out := errorResult(st.Err)
		out.Meta = recordMeta(st.Result.Details)
		return out
	case st.Status == agenttool.TaskCompleted && st.Result != nil:
		return resultOf(*st.Result, nil)
	case st.Status == agenttool.TaskCancelled:
		return errorResult(fmt.Errorf("mcpserver: the task was cancelled"))
	case st.Err != nil:
		return errorResult(st.Err)
	}
	return errorResult(fmt.Errorf("mcpserver: the task ended %s", st.Status))
}

// tasksProtocol is the first protocol revision the extension is defined
// for.
const tasksProtocol = "2026-07-28"

// takesTasks reports whether a request whose _meta is meta is one tasks
// are used on: it names a revision that has them and declares the
// extension. Both are read from the request alone. The session holds what
// the client asked for at initialize, which is not what was agreed.
func takesTasks(meta sdk.Meta) bool {
	caps, _ := meta[sdk.MetaKeyClientCapabilities].(map[string]any)
	exts, _ := caps["extensions"].(map[string]any)
	_, declared := exts[TasksExtension]
	return declared && requestVersion(meta) >= tasksProtocol
}

// requestVersion is the protocol revision a request names, "" before
// 2026-07-28, from which each request names its own.
func requestVersion(meta sdk.Meta) string {
	v, _ := meta[sdk.MetaKeyProtocolVersion].(string)
	return v
}

// serverTasks is the [agenttool.Tasks] a tool finds under a tools/call
// that takes tasks: [agenttool.LocalTasks], whose tasks expire once their
// TTL has passed since they ended.
type serverTasks struct{ ts *TaskServer }

func (s serverTasks) Start(ctx context.Context, fn agenttool.TaskFunc) (agenttool.Task, error) {
	t, err := s.ts.local.Start(ctx, fn)
	if err != nil {
		return nil, err
	}
	s.ts.mu.Lock()
	s.ts.started[t.ID()] = time.Now()
	s.ts.mu.Unlock()
	go s.ts.expire(t)
	return t, nil
}

// endSeer is an adopted task, which remembers when its end was seen.
type endSeer interface{ sawEnd() time.Time }

var (
	_ endSeer = (*adoptedTask)(nil)
	_ endSeer = adoptedAnswerer{}
)

// expire forgets t once its TTL has passed since it ended, or since its
// handle stopped following it: since its Done closed.
func (ts *TaskServer) expire(t agenttool.Task) {
	<-t.Done()
	if a, ok := t.(endSeer); ok {
		a.sawEnd() // what an adopted task's stated TTL counts to
	}
	time.AfterFunc(ts.opts.TTL, func() { ts.forget(t.ID()) })
}

// adoptedTask is a task a tool handed back, or [TasksOptions.FindTask]
// found, that the server's own store does not hold, served under id. Without
// FindTask that is always one the server made, never the tool's own, which
// may be guessable, an upstream system's, or hold a "/". State reports the
// task's own Created when it has one, else the time of adoption, and states
// the server's retention as its TTL: none while the server follows the
// task, and once it has seen the task end, or its Done close, the time the
// task ran plus the retention, whatever its status says. The time it ran is
// the longer of adoption to that sight, by the server's clock, and Created
// to Updated, by the task's; a task with no Updated is taken to have ended
// when seen.
type adoptedTask struct {
	agenttool.Task
	id  string
	at  time.Time
	ttl time.Duration

	// seen is what sawEnd returns, set by its first call.
	once sync.Once
	seen time.Time
}

// sawEnd is when the server first saw the task's Done closed or its status
// terminal. Whoever sees it first calls this, which stamps it.
func (a *adoptedTask) sawEnd() time.Time {
	a.once.Do(func() { a.seen = time.Now() })
	return a.seen
}

func (a *adoptedTask) ID() string { return a.id }

// About implements [agenttool.TaskAbout].
func (a *adoptedTask) About() string { return agenttool.AboutOf(a.Task) }

// Ref implements [agenttool.TaskRef].
func (a *adoptedTask) Ref() json.RawMessage { return agenttool.TaskRefOf(a.Task) }

// behind is the task the tool handed back.
func (a *adoptedTask) behind() agenttool.Task { return a.Task }

func (a *adoptedTask) State(ctx context.Context) (agenttool.TaskState, error) {
	st, err := a.Task.State(ctx)
	if err != nil {
		return st, err
	}
	st.ID = a.id
	if st.Created.IsZero() {
		st.Created = a.at
	}
	ended := st.Status.Terminal()
	select {
	case <-a.Done():
		ended = true // or no longer followed: forgotten all the same
	default:
	}
	st.TTL = 0
	if ended {
		seen := a.sawEnd()
		end := st.Updated
		if end.IsZero() {
			end = seen
		}
		st.TTL = max(seen.Sub(a.at), end.Sub(st.Created), 0) + a.ttl
	}
	return st, nil
}

// adoptedAnswerer is an adopted task whose task takes answers.
type adoptedAnswerer struct {
	*adoptedTask
	ans agenttool.TaskAnswerer
}

func (a adoptedAnswerer) Answer(ctx context.Context, key string, ans agenttool.Answer) error {
	return a.ans.Answer(ctx, key, ans)
}

// sameTask reports whether a and b are the same task. A task type is the
// tool's own and need not be comparable (a struct held by value with a
// slice, map or func field): comparing such interface values panics, so
// it is false unless both values are comparable.
func sameTask(a, b agenttool.Task) bool {
	if a == nil || b == nil {
		return false
	}
	if !reflect.ValueOf(a).Comparable() || !reflect.ValueOf(b).Comparable() {
		return false
	}
	return a == b
}

// adopt returns t as the server serves it: t itself when it is the task
// the server's own store holds under its id, else a task served from the
// adopted map, under a fresh id or, with [TasksOptions.FindTask], its own.
// Without FindTask a task handed back twice is adopted twice.
func (ts *TaskServer) adopt(t agenttool.Task) (agenttool.Task, error) {
	own := t.ID()
	local, started := ts.local.Get(own)
	if started && sameTask(local, t) {
		return t, nil
	}
	if ts.opts.FindTask != nil && !started && own != "" && utf8.ValidString(own) {
		if a, filed := ts.file(own, t); filed || sameTask(a.Task, t) {
			return a.serving(), nil
		}
	}
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return nil, fmt.Errorf("mcpserver: task id: %w", err)
	}
	a, _ := ts.file(hex.EncodeToString(b), t)
	return a.serving(), nil
}

// file adopts t under id and reports true, unless a task is adopted under id
// already: that one is returned, and t is let be.
func (ts *TaskServer) file(id string, t agenttool.Task) (*adoptedTask, bool) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if a, ok := ts.adopted[id]; ok {
		return a, false
	}
	a := &adoptedTask{Task: t, id: id, at: time.Now(), ttl: ts.opts.TTL}
	ts.adopted[id] = a
	// Like a started task's, the expiry goroutine lives until the task ends.
	go ts.expire(a.serving())
	return a, true
}

// serving is a as the server serves it: one that takes answers when its
// task does.
func (a *adoptedTask) serving() agenttool.Task {
	if ans, ok := a.Task.(agenttool.TaskAnswerer); ok {
		return adoptedAnswerer{adoptedTask: a, ans: ans}
	}
	return a
}

// served is the task served under id: one the server started or one it
// adopted.
func (ts *TaskServer) served(id string) (agenttool.Task, bool) {
	if t, ok := ts.local.Get(id); ok {
		return t, true
	}
	ts.mu.Lock()
	defer ts.mu.Unlock()
	a, ok := ts.adopted[id]
	if !ok {
		return nil, false
	}
	return a.serving(), true
}

func (ts *TaskServer) forget(id string) {
	ts.local.Forget(id)
	ts.mu.Lock()
	delete(ts.adopted, id)
	delete(ts.started, id)
	delete(ts.asked, id)
	ts.mu.Unlock()
}

func (ts *TaskServer) middleware(next sdk.MethodHandler) sdk.MethodHandler {
	return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
		if strings.HasPrefix(method, "tasks/") {
			if err := checkTaskHeader(method, req); err != nil {
				return nil, err
			}
		}
		ctr, isCall := req.(*sdk.CallToolRequest)
		var slot *taskSlot
		if isCall && method == "tools/call" && ctr.Params != nil && takesTasks(ctr.Params.Meta) {
			slot = &taskSlot{}
			ctx = context.WithValue(ctx, taskSlotKey{}, slot)
			ctx = agenttool.ContextWithTasks(ctx, serverTasks{ts})
		}
		res, err := next(ctx, method, req)
		if err != nil {
			return res, err
		}
		switch r := res.(type) {
		// Not the result of initialize, which is of an older protocol.
		case *sdk.DiscoverResult:
			advertiseTasks(r.Capabilities)
		case *sdk.CallToolResult:
			if slot == nil {
				break
			}
			slot.mu.Lock()
			t := slot.task
			slot.mu.Unlock()
			if t == nil {
				break
			}
			// A task whose id never reaches the client, because it gave the
			// call up or the answer cannot be made, would run where no one
			// could see or stop it.
			stop := func() { _ = t.Cancel(context.WithoutCancel(ctx)) }
			if err := ctx.Err(); err != nil {
				stop()
				return nil, err
			}
			served, err := ts.adopt(t)
			if err != nil {
				stop()
				return nil, err
			}
			out, err := ts.created(ctx, served, r)
			if err != nil {
				stop()
				ts.forget(served.ID())
				return nil, err
			}
			return out, nil
		}
		return res, nil
	}
}

// created is the CreateTaskResult of t, with the immediate output imm.
func (ts *TaskServer) created(ctx context.Context, t agenttool.Task, imm *sdk.CallToolResult) (sdk.Result, error) {
	st, err := t.State(ctx)
	if err != nil {
		return nil, err
	}
	out := &taskResult{ResultType: "task", wireTask: ts.wire(st, false)}
	var text []string
	for _, c := range imm.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			text = append(text, tc.Text)
		}
	}
	meta := sdk.Meta{}
	for k, v := range imm.Meta {
		meta[k] = v
	}
	// These keys are the server's to say: a tool's own, if its result
	// carries one, says nothing of the task the server serves, so it goes.
	delete(meta, TaskOutputMetaKey)
	delete(meta, TaskAboutMetaKey)
	delete(meta, TaskRefMetaKey)
	for k, v := range ts.taskMeta(t) {
		meta[k] = v
	}
	if len(text) > 0 {
		meta[ImmediateResponseMetaKey] = strings.Join(text, "\n")
	}
	if len(meta) > 0 {
		out.Meta = meta
	}
	return out, nil
}

func advertiseTasks(caps *sdk.ServerCapabilities) {
	if caps == nil {
		return
	}
	if caps.Extensions == nil {
		caps.Extensions = map[string]any{}
	}
	caps.Extensions[TasksExtension] = map[string]any{}
}

// A task as MCP carries it.

func msPtr(d time.Duration) *int64 {
	if d <= 0 {
		return nil
	}
	ms := d.Milliseconds()
	return &ms
}

// wire maps a task's state; full adds the result, error or questions,
// which a CreateTaskResult does not carry.
func (ts *TaskServer) wire(st agenttool.TaskState, full bool) wireTask {
	wt := wireTask{
		TaskID:         st.ID,
		Status:         string(st.Status),
		StatusMessage:  st.Message,
		CreatedAt:      st.Created.UTC().Format(time.RFC3339Nano),
		LastUpdatedAt:  st.Updated.UTC().Format(time.RFC3339Nano),
		TTLMs:          msPtr(st.TTL),
		PollIntervalMs: ts.pollInterval(st.ID).Milliseconds(),
	}
	if !full {
		return wt
	}
	switch st.Status {
	case agenttool.TaskCompleted:
		var ctr *sdk.CallToolResult
		switch {
		case st.Err != nil:
			// The work's error, isError as MCP says it, with the record its
			// error result kept.
			ctr = errorResult(st.Err)
			if st.Result != nil {
				ctr.Meta = recordMeta(st.Result.Details)
			}
		case st.Result != nil:
			ctr = resultOf(*st.Result, nil)
		default:
			ctr = &sdk.CallToolResult{Content: []sdk.Content{}}
		}
		if ctr.Content == nil {
			ctr.Content = []sdk.Content{}
		}
		wt.Result, _ = json.Marshal(ctr)
	case agenttool.TaskFailed:
		msg := st.Message
		if st.Err != nil {
			msg = st.Err.Error()
		}
		if msg == "" {
			msg = "the task failed"
		}
		wt.Error, _ = json.Marshal(map[string]any{"code": jsonrpc.CodeInternalError, "message": msg})
	case agenttool.TaskInputRequired:
		for key, q := range st.Questions {
			mq, err := ts.question(st.ID, key, q)
			if err != nil {
				continue
			}
			raw, err := json.Marshal(map[string]any{"method": "elicitation/create", "params": mq.params})
			if err != nil {
				continue
			}
			if wt.InputRequests == nil {
				wt.InputRequests = map[string]json.RawMessage{}
			}
			wt.InputRequests[key] = raw
		}
	}
	return wt
}

// pollInterval is how long a client is to wait before it asks about the task id
// again: [TasksOptions.PollInterval], and less of one the server has had for a
// short while. That is counted by the server's own monotonic clock, from when it
// started or adopted the task: what the task says of its own times may be another
// machine's, or anything.
func (ts *TaskServer) pollInterval(id string) time.Duration {
	ts.mu.Lock()
	since, ok := ts.started[id]
	if a := ts.adopted[id]; a != nil {
		since, ok = a.at, true
	}
	ts.mu.Unlock()
	if !ok {
		return ts.opts.PollInterval
	}
	return min(max(time.Since(since)/10, MinTaskPollInterval), ts.opts.PollInterval)
}

// question is the MCP form of the question a task asked under key, made
// once.
func (ts *TaskServer) question(id, key string, q agenttool.Elicitation) (question, error) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if mq, ok := ts.asked[id][key]; ok {
		return mq, nil
	}
	mq, err := questionOf(q)
	if err != nil {
		return question{}, err
	}
	if ts.asked[id] == nil {
		ts.asked[id] = map[string]question{}
	}
	ts.asked[id][key] = mq
	return mq, nil
}

// The tasks methods.

func missingTasksCapability(method string) error {
	return MissingTasksCapability(fmt.Sprintf("%s: the client did not declare %s", method, TasksExtension))
}

// requiredTasksData is the data of a -32021 error, which the schema
// requires: the capabilities the client lacks.
var requiredTasksData = json.RawMessage(`{"requiredCapabilities":{"extensions":{"` + TasksExtension + `":{}}}}`)

// MissingTasksCapability is the -32021 error ([TasksCodeMissingCapability])
// with msg, carrying the data the schema requires: the tasks extension
// as the capability the client did not declare. A server returns it for
// a tool that must run as a task, called by a client that takes none.
func MissingTasksCapability(msg string) error {
	return &jsonrpc.Error{Code: TasksCodeMissingCapability, Message: msg, Data: requiredTasksData}
}

// checkTaskHeader refuses a tasks request whose Mcp-Name header is not
// its taskId, which the extension requires over Streamable HTTP from
// 2026-07-28, with -32020 as events requests are refused.
func checkTaskHeader(method string, req sdk.Request) error {
	var h http.Header
	var id string
	switch r := req.(type) {
	case *sdk.ServerRequest[*taskParams]:
		if r.Extra != nil {
			h = r.Extra.Header
		}
		if r.Params != nil {
			id = r.Params.TaskID
		}
	case *sdk.ServerRequest[*updateTaskParams]:
		if r.Extra != nil {
			h = r.Extra.Header
		}
		if r.Params != nil {
			id = r.Params.TaskID
		}
	default:
		return nil
	}
	if h == nil || h.Get(protocolHeader) < headersFrom || id == "" {
		return nil
	}
	got := h.Get(nameHeader)
	if got == "" {
		return (&mismatch{header: nameHeader, body: id, why: method + ": the Mcp-Name header is missing"}).err().wire()
	}
	dec, ok := decodeHeaderValue(got)
	if !ok {
		dec = got
	}
	if dec != id {
		return (&mismatch{header: nameHeader, body: id, why: fmt.Sprintf("%s: Mcp-Name %q, params taskId %q", method, dec, id)}).err().wire()
	}
	return nil
}

// maxWhy is the most bytes of a finder's words an error carries.
const maxWhy = 1 << 10

// plainLine is s on one line of valid text, with nothing in it that does not
// print, cut to maxWhy bytes: a finder's error may quote what the client sent,
// or a process's.
func plainLine(s string) string {
	s = strings.ToValidUTF8(s[:min(len(s), 4*maxWhy)], "")
	s = strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case !unicode.IsPrint(r):
			return -1
		}
		return r
	}, s)
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxWhy {
		s = strings.ToValidUTF8(s[:maxWhy-len("…")], "") + "…"
	}
	return s
}

// unknownTask is the error of an id the server does not have; why, when not
// nil, is an [agenttool.ErrTaskLost] and what the finder said with it.
func unknownTask(id string, why error) error {
	msg := fmt.Sprintf("Failed to retrieve task: Task not found: %q", id)
	if why != nil {
		if said := plainLine(strings.TrimPrefix(strings.TrimPrefix(why.Error(), agenttool.ErrTaskLost.Error()), ": ")); said != "" {
			msg += ": " + said
		}
	}
	return &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: msg}
}

func (ts *TaskServer) lookup(ctx context.Context, method string, meta sdk.Meta, id string) (agenttool.Task, error) {
	if !takesTasks(meta) {
		return nil, missingTasksCapability(method)
	}
	if t, ok := ts.served(id); ok {
		return t, nil
	}
	if ts.opts.FindTask == nil {
		return nil, unknownTask(id, nil)
	}
	if v, ok := meta[TaskRefMetaKey]; ok {
		if ref, err := json.Marshal(v); err == nil {
			ctx = agenttool.ContextWithLostTaskRef(ctx, ref)
		}
	}
	t, err := ts.opts.FindTask(ctx, id)
	switch {
	case errors.Is(err, agenttool.ErrTaskLost), err == nil && t == nil:
		return nil, unknownTask(id, err)
	case err != nil:
		// Never the error's own code, which may say the task is unknown.
		return nil, &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: fmt.Sprintf("Failed to retrieve task: %v", err)}
	}
	a, _ := ts.file(id, t)
	return a.serving(), nil
}

func (ts *TaskServer) handleGet(ctx context.Context, _ *sdk.ServerSession, p *taskParams) (*taskResult, error) {
	t, err := ts.lookup(ctx, TasksGetMethod, p.Meta, p.TaskID)
	if err != nil {
		return nil, err
	}
	st, err := t.State(ctx)
	if err != nil {
		return nil, err
	}
	meta := ts.taskMeta(t)
	if st.Status == agenttool.TaskCancelled && st.Result != nil {
		// A cancelled task has no result on the wire: its record goes beside.
		for k, v := range recordMeta(st.Result.Details) {
			meta[k] = v
		}
	}
	return &taskResult{ResultBase: sdk.ResultBase{Meta: meta}, ResultType: "complete", wireTask: ts.wire(st, true)}, nil
}

func (ts *TaskServer) handleCancel(ctx context.Context, _ *sdk.ServerSession, p *taskParams) (*emptyTaskResult, error) {
	t, err := ts.lookup(ctx, TasksCancelMethod, p.Meta, p.TaskID)
	if err != nil {
		return nil, err
	}
	if err := t.Cancel(ctx); err != nil {
		return nil, err
	}
	return &emptyTaskResult{ResultType: "complete"}, nil
}

// handleUpdate gives a task the answers to its questions. An answer to
// a key not outstanding is ignored, as MCP says; one that does not fit
// its question is the work's error, as it is for a question asked
// directly.
func (ts *TaskServer) handleUpdate(ctx context.Context, _ *sdk.ServerSession, p *updateTaskParams) (*emptyTaskResult, error) {
	t, err := ts.lookup(ctx, TasksUpdateMethod, p.Meta, p.TaskID)
	if err != nil {
		return nil, err
	}
	ta, ok := t.(agenttool.TaskAnswerer)
	if !ok {
		return &emptyTaskResult{ResultType: "complete"}, nil
	}
	st, err := t.State(ctx)
	if err != nil {
		return nil, err
	}
	for key, raw := range p.InputResponses {
		q, ok := st.Questions[key]
		if !ok {
			continue
		}
		mq, err := ts.question(p.TaskID, key, q)
		if err != nil {
			continue
		}
		var res sdk.ElicitResult
		var ans agenttool.Answer
		if err := json.Unmarshal(raw, &res); err != nil {
			ans = agenttool.Answer{Action: agenttool.ActionCancel, By: agenttool.ByPolicy}
		} else if ans, err = answerOf(mq, &res); err != nil {
			// The contract has no way to hand the work an error through
			// Answer; a malformed answer is a cancel by rule.
			ans = agenttool.Answer{Action: agenttool.ActionCancel, By: agenttool.ByPolicy, Note: err.Error()}
		}
		if err := ta.Answer(ctx, key, ans); err != nil {
			return nil, err
		}
	}
	return &emptyTaskResult{ResultType: "complete"}, nil
}
