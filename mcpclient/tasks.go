package mcpclient

// The client half of MCP Tasks (io.modelcontextprotocol/tasks,
// SEP-2663): a tools/call the server answers with resultType "task"
// becomes an [agenttool.Result] whose Task is a handle on the server's
// task, as agenttool's RFC 0002 defines it.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// TasksExtension is the extension id of MCP Tasks.
//
// Tasks are experimental: the extension is defined for protocol
// revision 2026-07-28 and later, and agenttool's RFC 0002 is a draft;
// the API may change in a minor version.
const TasksExtension = "io.modelcontextprotocol/tasks"

// The methods of the extension this package sends.
const (
	TasksGetMethod    = "tasks/get"
	TasksUpdateMethod = "tasks/update"
	TasksCancelMethod = "tasks/cancel"
)

// ImmediateResponseMetaKey is the _meta key of a CreateTaskResult under
// which a server gives the text the model reads at once, while the task
// runs.
const ImmediateResponseMetaKey = "io.modelcontextprotocol/model-immediate-response"

// TaskOutputMetaKey is the _meta key of a task's result, the
// CreateTaskResult and a tasks/get result, under which a server that
// keeps the task's output names the URI it is read at, with no query.
// A handle on such a task is an [agenttool.TaskOutput] reading that
// resource from an offset. mcpserver writes it; its copy is byte for
// byte this.
const TaskOutputMetaKey = "io.github.christopherdavenport.agenttool/output"

// TaskMetaKey is the _meta key under which the rewritten reply to a
// tools/call carries the CreateTaskResult the server sent, as it came.
// It never crosses the wire: the client's transport puts it there,
// because the SDK knows no resultType "task" and decodes such a reply
// as an empty success.
const TaskMetaKey = "io.github.christopherdavenport.agenttool/task"

// noTasksMetaKey marks a tools/call made for a caller that takes no
// tasks; the transport strips it, and the extension from the request's
// capabilities, before the request is sent.
const noTasksMetaKey = "io.github.christopherdavenport.agenttool/no-tasks"

const (
	minTaskPoll     = 100 * time.Millisecond
	defaultTaskPoll = time.Second
	tasksCodeLost   = -32602
)

// WithTasks has [Connect] take MCP Tasks: the extension is offered in
// the client's capabilities, tasks/get, tasks/update and tasks/cancel
// are registered, and the messages are rewritten so a tools/call answered
// with a task reaches the remote's tool as one.
//
// A [sdk.StreamableClientTransport] is used as a copy whose HTTP client
// does the rewriting around the caller's round tripper; the caller's
// transport and client are not changed. Any other transport has its
// connection wrapped, and that includes a StreamableClientTransport
// inside a transport of the caller's own, such as [sdk.LoggingTransport]:
// wrapped so, against a server older than 2026-07-28 it sends no
// Mcp-Protocol-Version and gets none of the messages the server sends on
// its own, such as that its tools changed.
//
// A call is declared to take tasks only when the harness put an
// [agenttool.Tasks] on its context; otherwise the extension is left out
// of the request's capabilities, so a server on protocol 2026-07-28
// answers it in full. A server on an older protocol reads the session's
// capabilities instead, and a task it hands to a caller without one is
// waited for inside the call.
//
// Over Streamable HTTP the extension asks for an Mcp-Name header naming
// the task on tasks/get, tasks/update and tasks/cancel; give the HTTP
// client [TaskHeaders] (the same round tripper as [EventHeaders]).
//
// Experimental: RFC 0002 is a draft; the API may change in a minor
// version.
func WithTasks() Option {
	return func(o *options) {
		o.tasks = true
		var caps sdk.ClientCapabilities
		if o.clientOpts.Capabilities != nil {
			caps = *o.clientOpts.Capabilities
		}
		exts := make(map[string]any, len(caps.Extensions)+1)
		for k, v := range caps.Extensions {
			exts[k] = v
		}
		caps.Extensions = exts
		caps.AddExtension(TasksExtension, nil)
		o.clientOpts.Capabilities = &caps
		o.setups = append(o.setups, func(c *sdk.Client) error {
			if err := sdk.AddSendingCustomMethod[*taskParams, *taskResult](c, TasksGetMethod); err != nil {
				return err
			}
			if err := sdk.AddSendingCustomMethod[*updateTaskParams, *emptyTaskResult](c, TasksUpdateMethod); err != nil {
				return err
			}
			return sdk.AddSendingCustomMethod[*taskParams, *emptyTaskResult](c, TasksCancelMethod)
		})
	}
}

// TaskHeaders is the round tripper that sets Mcp-Name on the tasks
// requests over Streamable HTTP. It is [EventHeaders]: both read the
// headers a request's context carries.
func TaskHeaders(next http.RoundTripper) http.RoundTripper { return EventHeaders(next) }

// withTaskName puts on ctx the Mcp-Name header of a request about task
// id.
func withTaskName(ctx context.Context, id string) context.Context {
	h := http.Header{}
	h.Set("Mcp-Name", encodeHeaderValue(id))
	return context.WithValue(ctx, eventHeadersKey{}, h)
}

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
	TaskID         string         `json:"taskId"`
	InputResponses map[string]any `json:"inputResponses"`
}

type emptyTaskResult struct {
	sdk.ResultBase
	ResultType string `json:"resultType,omitempty"`
}

// TaskError is the JSON-RPC error a failed task carries.
type TaskError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *TaskError) Error() string {
	return fmt.Sprintf("mcp: task failed: %s (%d)", e.Message, e.Code)
}

// The rewriting that lets the SDK carry a task reply: a tools/call reply
// with resultType "task" reaches the SDK as a complete, empty
// CallToolResult carrying the reply under [TaskMetaKey], and a call marked
// as taking no tasks goes without the extension in its capabilities.

// taskReplies is t with that rewriting. A [sdk.StreamableClientTransport]
// is copied and rewritten in its HTTP client (tasks_http.go), so that its
// connection reaches the SDK as it is: the SDK tells the connection about
// the session through an unexported method, which no wrapper can pass on.
// Every other transport has its connection wrapped. Each result serves one
// connection.
func taskReplies(t sdk.Transport) sdk.Transport {
	if st, ok := t.(*sdk.StreamableClientTransport); ok && st != nil {
		return taskReplyHTTP(st)
	}
	return &tasksTransport{inner: t}
}

type tasksTransport struct{ inner sdk.Transport }

func (tt *tasksTransport) Connect(ctx context.Context) (sdk.Connection, error) {
	c, err := tt.inner.Connect(ctx)
	if err != nil {
		return nil, err
	}
	return &tasksConn{Connection: c, calls: newTaskCalls()}, nil
}

type tasksConn struct {
	sdk.Connection
	calls *taskCalls
}

func (c *tasksConn) Write(ctx context.Context, m jsonrpc.Message) error {
	m, call := c.calls.outbound(m)
	err := c.Connection.Write(ctx, m)
	if err != nil {
		c.calls.forget(call)
	}
	return err
}

func (c *tasksConn) Read(ctx context.Context) (jsonrpc.Message, error) {
	m, err := c.Connection.Read(ctx)
	if err != nil {
		return m, err
	}
	return c.calls.inbound(m)
}

// cancelledMethod is the notification a call given up on is followed by.
const cancelledMethod = "notifications/cancelled"

// taskCalls is the rewriting of one connection's messages, with the
// tools/calls still waiting for their reply: only their replies are
// rewritten. A call leaves it when its reply comes, when it is cancelled,
// or when it could not be sent or answered.
type taskCalls struct {
	mu sync.Mutex
	// calls is the raw JSON-RPC id of each.
	calls map[any]bool
	// resume is, over Streamable HTTP, the call a stream that ended without
	// its reply answers, by the last event id of that stream, which the
	// request resuming it names.
	resume map[string]any
}

func newTaskCalls() *taskCalls {
	return &taskCalls{calls: map[any]bool{}, resume: map[string]any{}}
}

// outbound is m as it is to be sent, which is m itself unless it is a
// marked tools/call, and the id of the tools/call it records, else nil.
func (c *taskCalls) outbound(m jsonrpc.Message) (jsonrpc.Message, any) {
	r, ok := m.(*jsonrpc.Request)
	if !ok {
		return m, nil
	}
	switch {
	case r.Method == "tools/call" && r.ID.IsValid():
		id := r.ID.Raw()
		c.mu.Lock()
		c.calls[id] = true
		c.mu.Unlock()
		if p, changed := stripNoTasks(r.Params); changed {
			cp := *r
			cp.Params = p
			return &cp, id
		}
		return m, id
	case r.Method == cancelledMethod && !r.ID.IsValid():
		var p struct {
			RequestID any `json:"requestId"`
		}
		if json.Unmarshal(r.Params, &p) == nil {
			if id, err := jsonrpc.MakeID(p.RequestID); err == nil {
				c.forget(id.Raw())
			}
		}
	}
	return m, nil
}

// forget drops the call with id, which will not be answered.
func (c *taskCalls) forget(id any) {
	if id == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.calls, id)
	for last, call := range c.resume {
		if call == id {
			delete(c.resume, last)
		}
	}
}

// waiting reports whether the call with id has had no reply.
func (c *taskCalls) waiting(id any) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls[id]
}

// stripNoTasks removes the no-tasks mark from a tools/call's params and,
// when it was there, the extension from the per-request capabilities.
func stripNoTasks(params json.RawMessage) (json.RawMessage, bool) {
	var p map[string]json.RawMessage
	if json.Unmarshal(params, &p) != nil {
		return params, false
	}
	var meta map[string]json.RawMessage
	if json.Unmarshal(p["_meta"], &meta) != nil {
		return params, false
	}
	if _, ok := meta[noTasksMetaKey]; !ok {
		return params, false
	}
	delete(meta, noTasksMetaKey)
	if raw, ok := meta[sdk.MetaKeyClientCapabilities]; ok {
		var caps map[string]json.RawMessage
		if json.Unmarshal(raw, &caps) == nil {
			var exts map[string]json.RawMessage
			if json.Unmarshal(caps["extensions"], &exts) == nil {
				delete(exts, TasksExtension)
				caps["extensions"], _ = json.Marshal(exts)
				meta[sdk.MetaKeyClientCapabilities], _ = json.Marshal(caps)
			}
		}
	}
	if len(meta) == 0 {
		delete(p, "_meta")
	} else {
		p["_meta"], _ = json.Marshal(meta)
	}
	out, err := json.Marshal(p)
	if err != nil {
		return params, false
	}
	return out, true
}

// inbound is m as the SDK is to read it, which is m itself unless it
// answers a recorded call with a task.
func (c *taskCalls) inbound(m jsonrpc.Message) (jsonrpc.Message, error) {
	r, ok := m.(*jsonrpc.Response)
	if !ok {
		return m, nil
	}
	id := r.ID.Raw()
	isCall := c.waiting(id)
	c.forget(id)
	if !isCall || r.Error != nil {
		return m, nil
	}
	var head struct {
		ResultType string                     `json:"resultType"`
		Meta       map[string]json.RawMessage `json:"_meta"`
	}
	if json.Unmarshal(r.Result, &head) != nil || head.ResultType != "task" {
		return m, nil
	}
	meta := head.Meta
	if meta == nil {
		meta = map[string]json.RawMessage{}
	}
	meta[TaskMetaKey] = append(json.RawMessage(nil), r.Result...)
	body, err := json.Marshal(map[string]any{"resultType": "complete", "content": []any{}, "_meta": meta})
	if err != nil {
		return nil, err
	}
	out := *r
	out.Result = body
	return &out, nil
}

// callTaskOf reads the task the transport put in a rewritten reply, and
// the immediate response the server gave with it.
func callTaskOf(res *sdk.CallToolResult) (wireTask, string, bool) {
	if res == nil {
		return wireTask{}, "", false
	}
	v, ok := res.Meta[TaskMetaKey]
	if !ok {
		return wireTask{}, "", false
	}
	b, err := json.Marshal(v)
	if err != nil {
		return wireTask{}, "", false
	}
	var t wireTask
	if json.Unmarshal(b, &t) != nil || t.TaskID == "" {
		return wireTask{}, "", false
	}
	imm, _ := res.Meta[ImmediateResponseMetaKey].(string)
	return t, imm, true
}

// A call answered with a task.

// markNoTasks marks params of a call whose caller takes no tasks.
func (s *Remote) markNoTasks(ctx context.Context, params *sdk.CallToolParams) {
	if !s.opts.tasks {
		return
	}
	if _, ok := agenttool.TasksFrom(ctx); ok {
		return
	}
	if params.Meta == nil {
		params.Meta = sdk.Meta{}
	}
	params.Meta[noTasksMetaKey] = true
}

// taskCallResult is the result of a call the server answered with a
// task: with a [agenttool.Tasks] on ctx, the immediate response and the
// handle; without one, the task's own end, waited for here.
func (s *Remote) taskCallResult(ctx context.Context, res *sdk.CallToolResult, wt wireTask, imm string) (agenttool.Result, error) {
	t := s.newRemoteTask(wt, res.Meta)
	if _, ok := agenttool.TasksFrom(ctx); !ok {
		select {
		case <-t.Done():
		case <-ctx.Done():
			_ = t.Cancel(context.WithoutCancel(ctx))
			return agenttool.Result{}, ctx.Err()
		}
		st, err := t.State(ctx)
		if err != nil {
			return agenttool.Result{}, err
		}
		switch st.Status {
		case agenttool.TaskCompleted:
			if st.Err != nil {
				// The tool's error: the result and error a call that ran in
				// place returns for an isError result, its record kept as
				// Details and the error's text as the error.
				var details any
				if st.Result != nil {
					details = st.Result.Details
				}
				return agenttool.Result{Details: details, IsError: true}, st.Err
			}
			if st.Result == nil {
				return agenttool.Result{}, nil
			}
			return *st.Result, nil
		case agenttool.TaskCancelled:
			return agenttool.Result{}, fmt.Errorf("mcp: task %s was cancelled", wt.TaskID)
		default:
			return agenttool.Result{}, st.Err
		}
	}
	text := imm
	if text == "" {
		text = "started task " + wt.TaskID
		if wt.StatusMessage != "" {
			text += ": " + wt.StatusMessage
		}
	}
	out := agenttool.Text(text)
	out.Details = res
	out.Task = t
	return out, nil
}

// ResumeTask returns a handle on the server's task id, which a call of
// this remote handed back before, read again with tasks/get. A task the
// server no longer has is [agenttool.ErrTaskLost].
func (s *Remote) ResumeTask(ctx context.Context, id string) (agenttool.Task, error) {
	if !s.opts.tasks {
		return nil, agenttool.ErrTaskLost
	}
	wt, meta, err := s.getTask(ctx, id)
	if err != nil {
		var we *jsonrpc.Error
		if errors.As(err, &we) && we.Code == tasksCodeLost {
			return nil, fmt.Errorf("%w: %s", agenttool.ErrTaskLost, we.Message)
		}
		return nil, err
	}
	return s.newRemoteTask(wt, meta), nil
}

// getTask reads the task, with the _meta of its result.
func (s *Remote) getTask(ctx context.Context, id string) (wireTask, sdk.Meta, error) {
	res, err := sdk.CallCustomMethod[*taskParams, *taskResult](withTaskName(ctx, id), s.Session(), TasksGetMethod, &taskParams{TaskID: id})
	if err != nil {
		return wireTask{}, nil, err
	}
	return res.wireTask, res.Meta, nil
}

// The handle on a server's task.

// remoteTask is a task a server owns, watched by polling tasks/get at
// the interval the server asks, never under [minTaskPoll], until it
// ends or the remote closes.
type remoteTask struct {
	s    *Remote
	id   string
	done chan struct{}
	kick chan struct{}

	mu       sync.Mutex
	last     agenttool.TaskState
	interval time.Duration
	ended    bool
	// fresh is when a poll or State last read last from the server, zero
	// for the seed, and epoch counts the calls that make it stale (an
	// answer, a cancel): a read begun under an older epoch is not fresh.
	fresh   time.Time
	epoch   int
	changed chan struct{}
	// declined is the keys of the questions answered cancel under
	// [WithQuestionsAsResults], and said what the task's message says of
	// them.
	declined map[string]bool
	said     []string
}

// newRemoteTask is the handle on the task wt, from a result whose _meta
// is meta: one that names its output is a [remoteOutputTask].
func (s *Remote) newRemoteTask(wt wireTask, meta sdk.Meta) agenttool.Task {
	t := &remoteTask{s: s, id: wt.TaskID, done: make(chan struct{}), kick: make(chan struct{}, 1)}
	t.set(wt, true, 0)
	// A seed that is already terminal carries no result: read it at once.
	if agenttool.TaskStatus(wt.Status).Terminal() {
		t.kick <- struct{}{}
	}
	go t.poll(s.tasksCtx)
	if uri, ok := meta[TaskOutputMetaKey].(string); ok && uri != "" {
		return &remoteOutputTask{remoteTask: t, uri: uri}
	}
	return t
}

// remoteOutputTask is a remote task whose server keeps its output. It
// adds [agenttool.TaskOutput], and keeps the other properties of the
// handle, which it promotes.
type remoteOutputTask struct {
	*remoteTask
	uri string
}

// Output implements [agenttool.TaskOutput]: the output from since, read
// as the server's resource from that offset. A server that no longer
// keeps since answers from the first byte it keeps, which the offset of
// the text it returns says.
func (t *remoteOutputTask) Output(ctx context.Context, since int64) ([]byte, int64, error) {
	data, offset, err := readBlob(ctx, t.s.Session(), t.uri, max(since, 0))
	if err != nil {
		return nil, 0, fmt.Errorf("mcp: task %s: output: %w", t.id, err)
	}
	return data, offset + int64(len(data)), nil
}

func (t *remoteTask) ID() string            { return t.id }
func (t *remoteTask) Done() <-chan struct{} { return t.done }

func (t *remoteTask) kickNow() {
	select {
	case t.kick <- struct{}{}:
	default:
	}
}

func (t *remoteTask) isEnded() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.ended
}

// Changed implements [agenttool.TaskNotifier]: the channel is closed when
// a read of the task differs from the one before in status, message or
// the keys of its questions.
func (t *remoteTask) Changed() <-chan struct{} {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return closedTaskChan
	}
	if t.changed == nil {
		t.changed = make(chan struct{})
	}
	return t.changed
}

var closedTaskChan = func() chan struct{} {
	c := make(chan struct{})
	close(c)
	return c
}()

// notifyLocked wakes the watchers; t.mu is held.
func (t *remoteTask) notifyLocked() {
	if t.changed != nil {
		close(t.changed)
		t.changed = nil
	}
}

// stale makes the next State a live read, and a read already begun not
// fresh.
func (t *remoteTask) stale() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.epoch++
	t.fresh = time.Time{}
}

func sameState(a, b agenttool.TaskState) bool {
	if a.Status != b.Status || a.Message != b.Message || len(a.Questions) != len(b.Questions) {
		return false
	}
	for k := range a.Questions {
		if _, ok := b.Questions[k]; !ok {
			return false
		}
	}
	return true
}

func (t *remoteTask) snapshot() agenttool.TaskState {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.last
}

// set takes a state read from the server; a terminal one ends the task,
// unless it is the seed of a CreateTaskResult, which carries no result
// or error. It reports whether the task has ended.
// epoch is the one the read began under.
func (t *remoteTask) set(wt wireTask, seed bool, epoch int) bool {
	st := t.read(wt)
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return true
	}
	iv := time.Duration(wt.PollIntervalMs) * time.Millisecond
	if wt.PollIntervalMs <= 0 {
		iv = defaultTaskPoll
	}
	t.interval = max(iv, minTaskPoll)
	if seed && st.Status.Terminal() {
		st.Status = agenttool.TaskWorking
	}
	if !seed && epoch < t.epoch && !st.Status.Terminal() {
		// Begun before an answer or cancel: it may still list what that
		// settled, so it replaces nothing. The watcher is woken to read
		// again.
		t.notifyLocked()
		return false
	}
	changed := !sameState(t.last, st)
	t.last = st
	if !seed {
		t.fresh = time.Now()
	}
	if st.Status.Terminal() {
		t.ended = true
		close(t.done)
		changed = true
	}
	if changed {
		t.notifyLocked()
	}
	return t.ended
}

// end ends the task without a terminal state from the server: it was
// lost, or the remote stopped watching it.
func (t *remoteTask) end(err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ended {
		return
	}
	if !errors.Is(err, agenttool.ErrTaskDetached) {
		// Lost: the owner no longer has it. Detached keeps the last
		// status seen: the handle stopped, not the task.
		t.last.Status = agenttool.TaskFailed
	}
	t.last.Err = err
	t.last.Message = err.Error()
	t.ended = true
	close(t.done)
	t.notifyLocked()
}

func (t *remoteTask) poll(ctx context.Context) {
	for {
		t.mu.Lock()
		iv := t.interval
		t.mu.Unlock()
		timer := time.NewTimer(iv)
		select {
		case <-ctx.Done():
			timer.Stop()
			t.end(fmt.Errorf("mcp: task %s: no longer watched: %w: %w", t.id, agenttool.ErrTaskDetached, ErrClosed))
			return
		case <-timer.C:
		case <-t.kick:
			timer.Stop()
		}
		if t.isEnded() {
			return
		}
		if t.fetch(ctx) {
			return
		}
	}
}

// fetch reads the task once and reports whether it has ended. An error
// other than the server not knowing the task is taken as passing, and
// the task polled again.
func (t *remoteTask) fetch(ctx context.Context) bool {
	epoch := t.currentEpoch()
	wt, _, err := t.s.getTask(ctx, t.id)
	if err != nil {
		var we *jsonrpc.Error
		if errors.As(err, &we) && we.Code == tasksCodeLost {
			t.end(fmt.Errorf("%w: %s", agenttool.ErrTaskLost, we.Message))
			return true
		}
		return t.isEnded()
	}
	return t.set(wt, false, epoch)
}

func (t *remoteTask) currentEpoch() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.epoch
}

// State implements [agenttool.Task]: the end once there is one, the
// poll's own read while it is younger than the poll interval and no
// answer or cancel has come since, and otherwise the task read now.
func (t *remoteTask) State(ctx context.Context) (agenttool.TaskState, error) {
	t.mu.Lock()
	if t.ended {
		defer t.mu.Unlock()
		return t.last, nil
	}
	if !t.fresh.IsZero() && time.Since(t.fresh) < t.interval {
		st := t.last
		t.mu.Unlock()
		if len(st.Questions) > 0 {
			qs := make(map[string]agenttool.Elicitation, len(st.Questions))
			for k, q := range st.Questions {
				qs[k] = q
			}
			st.Questions = qs
		}
		return st, nil
	}
	epoch := t.epoch
	t.mu.Unlock()
	wt, _, err := t.s.getTask(ctx, t.id)
	if err != nil {
		var we *jsonrpc.Error
		if errors.As(err, &we) && we.Code == tasksCodeLost {
			t.end(fmt.Errorf("%w: %s", agenttool.ErrTaskLost, we.Message))
			return t.snapshot(), nil
		}
		return agenttool.TaskState{}, err
	}
	t.set(wt, false, epoch)
	if t.isEnded() {
		return t.snapshot(), nil
	}
	if epoch < t.currentEpoch() {
		// An answer came while this read was out: it is not the state.
		return t.State(ctx)
	}
	return t.read(wt), nil
}

// read is the state of wt as the task reports it. Under
// [WithQuestionsAsResults] nobody is asked a task's question: each is
// answered cancel, and the task's message says it was asked.
func (t *remoteTask) read(wt wireTask) agenttool.TaskState {
	st := stateOf(wt)
	if t.s.opts.questions == nil {
		return st
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, q := range st.Questions {
		if t.declined[key] {
			continue
		}
		if t.declined == nil {
			t.declined = map[string]bool{}
		}
		t.declined[key] = true
		if len(t.said) < maxShown {
			t.said = append(t.said, "the server asked a question of the task, which was answered cancel: "+strconv.Quote(oneLine(q.Message, maxMessageRunes)))
		}
		go func() {
			err := t.Answer(t.s.tasksCtx, key, agenttool.Answer{Action: agenttool.ActionCancel, By: agenttool.ByPolicy})
			if err != nil {
				t.mu.Lock()
				delete(t.declined, key) // the next read tries again
				t.mu.Unlock()
			}
		}()
	}
	if len(st.Questions) > 0 {
		st.Status, st.Questions = agenttool.TaskWorking, nil
	}
	if len(t.said) > 0 {
		st.Message = strings.TrimPrefix(st.Message+"\n"+strings.Join(t.said, "\n"), "\n")
	}
	return st
}

// Cancel implements [agenttool.Task] with tasks/cancel; the poll then
// reads the cancelled end.
func (t *remoteTask) Cancel(ctx context.Context) error {
	t.stale()
	_, err := sdk.CallCustomMethod[*taskParams, *emptyTaskResult](withTaskName(ctx, t.id), t.s.Session(), TasksCancelMethod, &taskParams{TaskID: t.id})
	t.stale()
	t.kickNow()
	return err
}

// Answer implements [agenttool.TaskAnswerer] with tasks/update: an
// elicitation's answer under key, as an elicitation result.
func (t *remoteTask) Answer(ctx context.Context, key string, a agenttool.Answer) error {
	res := map[string]any{"action": string(a.Action)}
	if a.Action == agenttool.ActionAccept && len(a.Content) > 0 {
		res["content"] = a.Content
	}
	if m := answerMeta(a); m != nil {
		res["_meta"] = m
	}
	t.stale()
	_, err := sdk.CallCustomMethod[*updateTaskParams, *emptyTaskResult](withTaskName(ctx, t.id), t.s.Session(), TasksUpdateMethod, &updateTaskParams{TaskID: t.id, InputResponses: map[string]any{key: res}})
	t.stale()
	t.kickNow()
	return err
}

// stateOf maps a task as the server sent it.
func stateOf(wt wireTask) agenttool.TaskState {
	st := agenttool.TaskState{ID: wt.TaskID, Status: agenttool.TaskStatus(wt.Status), Message: wt.StatusMessage}
	st.Created, _ = time.Parse(time.RFC3339Nano, wt.CreatedAt)
	st.Updated, _ = time.Parse(time.RFC3339Nano, wt.LastUpdatedAt)
	if wt.TTLMs != nil {
		st.TTL = time.Duration(*wt.TTLMs) * time.Millisecond
	}
	switch st.Status {
	case agenttool.TaskCompleted:
		if len(wt.Result) == 0 {
			break
		}
		var ctr sdk.CallToolResult
		if err := json.Unmarshal(wt.Result, &ctr); err != nil {
			st.Status, st.Err = agenttool.TaskFailed, fmt.Errorf("mcp: task %s: result: %w", wt.TaskID, err)
			break
		}
		r, err := ResultOf(&ctr)
		if err != nil {
			// A tool error is a completed task whose result is the error, and
			// whose Err is that error, as the work's own task says it.
			er := agenttool.ErrorResult(err)
			er.Details = r.Details
			r = er
			st.Err = err
		}
		st.Result = &r
	case agenttool.TaskFailed:
		te := &TaskError{Message: wt.StatusMessage}
		if len(wt.Error) > 0 {
			_ = json.Unmarshal(wt.Error, te)
		}
		st.Err = te
	case agenttool.TaskInputRequired:
		for key, raw := range wt.InputRequests {
			var req struct {
				Method string           `json:"method"`
				Params sdk.ElicitParams `json:"params"`
			}
			if json.Unmarshal(raw, &req) != nil || req.Method != "elicitation/create" {
				continue
			}
			q := agenttool.Elicitation{Message: req.Params.Message, URL: req.Params.URL}
			if req.Params.RequestedSchema != nil {
				q.Schema, _ = json.Marshal(req.Params.RequestedSchema)
			}
			if st.Questions == nil {
				st.Questions = map[string]agenttool.Elicitation{}
			}
			st.Questions[key] = q
		}
	}
	return st
}

var (
	_ agenttool.Task         = (*remoteTask)(nil)
	_ agenttool.TaskAnswerer = (*remoteTask)(nil)
	_ agenttool.TaskNotifier = (*remoteTask)(nil)
	_ agenttool.TaskOutput   = (*remoteOutputTask)(nil)
)
