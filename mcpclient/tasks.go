package mcpclient

// The client half of MCP Tasks (io.modelcontextprotocol/tasks,
// SEP-2663): a tools/call the server answers with resultType "task"
// becomes an [agenttool.Result] whose Task is a handle on the server's
// task, as agenttool's RFC 0002 defines it.

import (
	"bytes"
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

// TaskAboutMetaKey is the _meta key of the same two results under which a
// server says what a task is about, which the handle says too
// ([agenttool.TaskAbout]). mcpserver writes it; its copy is byte for byte
// this.
const TaskAboutMetaKey = "io.github.christopherdavenport.agenttool/about"

// TaskRefMetaKey is the _meta key under which the same two results carry a
// task's ref, which the handle has ([agenttool.TaskRef]), and under which
// [Remote.ResumeTask] gives it back on tasks/get. mcpserver's copy is byte for
// byte this.
const TaskRefMetaKey = "io.github.christopherdavenport.agenttool/ref"

// TaskMetaKey is the _meta key under which the rewritten reply to a
// tools/call carries the CreateTaskResult the server sent, but for its
// _meta, which is the reply's own. It never crosses the wire: the client's
// transport puts it there, because the SDK knows no resultType "task" and
// decodes such a reply as an empty success, and drops one a server sends.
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
// A task reply is a little longer rewritten than the server sent it, so
// one just under a small MaxEventSize is refused.
//
// Tasks are used on protocol 2026-07-28 and later, which the extension is
// defined for. A call declares them only when the harness put an
// [agenttool.Tasks] on its context; otherwise the extension is left out of
// the request's capabilities, and the server answers it in full. The
// extension is never offered at initialize, so over an older protocol
// every call is answered when its work ends, and [Remote.ResumeTask] finds
// no task. A server that answers with a task a request which did not
// declare them fails that request.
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
	// record is the one in the _meta of a cancelled task's reading, which has
	// no result to hold it.
	record *RemoteRecord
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
// CallToolResult carrying the reply under [TaskMetaKey]. The extension is
// defined for protocol revision 2026-07-28 and later, and is used by the
// version of each request: it is left out of initialize, which asks for an
// older one, and out of a call marked as taking no tasks, and a task that
// answers a request which did not declare it is an error.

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

// tasksProtocol is the first protocol revision the extension is defined
// for.
const tasksProtocol = "2026-07-28"

// taskCalls is the rewriting of one connection's messages, with the
// tools/calls that declared tasks and have had no reply: only theirs may be
// a task. A call leaves it when its reply comes, when it is cancelled, or
// when it could not be sent or answered. Protocol revisions with tasks
// resume no stream, so the reply to such a call comes on the stream of its
// request.
type taskCalls struct {
	mu sync.Mutex
	// calls is the raw JSON-RPC id of each.
	calls map[any]bool
}

func newTaskCalls() *taskCalls { return &taskCalls{calls: map[any]bool{}} }

// outbound is m as it is to be sent, which is m itself when nothing
// changes, and the id of the tools/call it records, else nil.
func (c *taskCalls) outbound(m jsonrpc.Message) (jsonrpc.Message, any) {
	r, ok := m.(*jsonrpc.Request)
	if !ok {
		return m, nil
	}
	params, changed := r.Params, false
	var id any
	switch r.Method {
	case "initialize":
		params, changed = initializeParams(r.Params)
	case "tools/call":
		var declares bool
		params, changed, declares = callParams(r.Params)
		if declares && r.ID.IsValid() {
			id = r.ID.Raw()
			c.mu.Lock()
			c.calls[id] = true
			c.mu.Unlock()
		}
	case cancelledMethod:
		var p struct {
			RequestID any `json:"requestId"`
		}
		if json.Unmarshal(r.Params, &p) == nil {
			if cancelled, err := jsonrpc.MakeID(p.RequestID); err == nil {
				c.forget(cancelled.Raw())
			}
		}
	}
	if !changed {
		return m, id
	}
	cp := *r
	cp.Params = params
	return &cp, id
}

// forget drops the call with id, and reports whether it was recorded.
func (c *taskCalls) forget(id any) bool {
	if id == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	had := c.calls[id]
	delete(c.calls, id)
	return had
}

// withoutTasks is the client capabilities caps without the extension, and
// false when they do not offer it.
func withoutTasks(caps json.RawMessage) (json.RawMessage, bool) {
	var c, exts map[string]json.RawMessage
	if json.Unmarshal(caps, &c) != nil || json.Unmarshal(c["extensions"], &exts) != nil {
		return caps, false
	}
	if _, ok := exts[TasksExtension]; !ok {
		return caps, false
	}
	delete(exts, TasksExtension)
	c["extensions"], _ = json.Marshal(exts)
	out, _ := json.Marshal(c)
	return out, true
}

// initializeParams is the params of an initialize without the extension,
// and whether that changed them.
func initializeParams(params json.RawMessage) (json.RawMessage, bool) {
	var p map[string]json.RawMessage
	if json.Unmarshal(params, &p) != nil {
		return params, false
	}
	caps, offered := withoutTasks(p["capabilities"])
	if !offered {
		return params, false
	}
	p["capabilities"] = caps
	out, err := json.Marshal(p)
	if err != nil {
		return params, false
	}
	return out, true
}

// callParams is the params of a tools/call as they are sent, without the
// no-tasks mark and, when it was there, the extension in the per-request
// capabilities; whether that changed them; and whether they declare tasks,
// offering the extension on a request of a revision that has it.
func callParams(params json.RawMessage) (out json.RawMessage, changed, declares bool) {
	var p, meta map[string]json.RawMessage
	if json.Unmarshal(params, &p) != nil || json.Unmarshal(p["_meta"], &meta) != nil {
		return params, false, false
	}
	caps, offered := withoutTasks(meta[sdk.MetaKeyClientCapabilities])
	if _, marked := meta[noTasksMetaKey]; !marked {
		var version string
		_ = json.Unmarshal(meta[sdk.MetaKeyProtocolVersion], &version)
		return params, false, offered && version >= tasksProtocol
	}
	delete(meta, noTasksMetaKey)
	if offered {
		meta[sdk.MetaKeyClientCapabilities] = caps
	}
	if len(meta) == 0 {
		delete(p, "_meta")
	} else {
		p["_meta"], _ = json.Marshal(meta)
	}
	out, err := json.Marshal(p)
	if err != nil {
		return params, false, false
	}
	return out, true, false
}

// inbound is m as the SDK is to read it. A reply with resultType "task" to
// a call that declared tasks is rewritten to carry the task; to any other
// request it is an invalid response, and reads as an error, since the SDK
// would read it as an empty success. Any other reply loses a [TaskMetaKey]
// of the server's own, which only the rewriting may put there.
func (c *taskCalls) inbound(m jsonrpc.Message) (jsonrpc.Message, error) {
	r, ok := m.(*jsonrpc.Response)
	if !ok {
		return m, nil
	}
	declared := c.forget(r.ID.Raw())
	if r.Error != nil {
		return m, nil
	}
	var head struct {
		ResultType string `json:"resultType"`
	}
	if json.Unmarshal(r.Result, &head) != nil || head.ResultType != "task" {
		return unclaimed(r)
	}
	out := *r
	if !declared {
		out.Result, out.Error = nil, &jsonrpc.Error{
			Code:    jsonrpc.CodeInternalError,
			Message: "invalid response: the server answered with a task a request that did not declare " + TasksExtension,
		}
		return &out, nil
	}
	// The reply's _meta is the result's own from here, and the task goes
	// under it without a second copy.
	result, meta, err := splitMeta(r.Result)
	if err != nil {
		// A _meta that is no object: the SDK refuses it, and the call.
		return m, nil
	}
	task, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	meta[TaskMetaKey] = task
	out.Result, err = json.Marshal(map[string]any{"resultType": "complete", "content": []any{}, "_meta": meta})
	if err != nil {
		return nil, err
	}
	return &out, nil
}

// splitMeta is the result without its _meta, and the _meta, never nil.
func splitMeta(data json.RawMessage) (result, meta map[string]json.RawMessage, err error) {
	if err := json.Unmarshal(data, &result); err != nil {
		return nil, nil, err
	}
	if m, ok := result["_meta"]; ok {
		if err := json.Unmarshal(m, &meta); err != nil {
			return nil, nil, err
		}
		delete(result, "_meta")
	}
	if meta == nil {
		meta = map[string]json.RawMessage{}
	}
	return result, meta, nil
}

// unclaimed is r without a [TaskMetaKey] in its result's _meta.
func unclaimed(r *jsonrpc.Response) (jsonrpc.Message, error) {
	// With no escape in it, a result without the key's bytes has no such
	// key.
	if bytes.IndexByte(r.Result, '\\') < 0 && !bytes.Contains(r.Result, []byte(TaskMetaKey)) {
		return r, nil
	}
	// The SDK's decoding says what it would find.
	var seen sdk.CallToolResult
	if json.Unmarshal(r.Result, &seen) != nil {
		return r, nil
	}
	if _, claimed := seen.Meta[TaskMetaKey]; !claimed {
		return r, nil
	}
	result, meta, err := splitMeta(r.Result)
	if err != nil {
		return nil, err
	}
	delete(meta, TaskMetaKey)
	if result["_meta"], err = json.Marshal(meta); err != nil {
		return nil, err
	}
	out := *r
	if out.Result, err = json.Marshal(result); err != nil {
		return nil, err
	}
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

// taskCallResult is the result of a call the server answered with a task,
// which only a call whose caller takes tasks is: the immediate response and
// the handle, with the record the server put beside them as its Details, as a
// plain result has it.
func (s *Remote) taskCallResult(res *sdk.CallToolResult, wt wireTask, imm string) agenttool.Result {
	text := imm
	if text == "" {
		text = "started task " + wt.TaskID
		if wt.StatusMessage != "" {
			text += ": " + wt.StatusMessage
		}
	}
	out := agenttool.Text(text)
	out.Details = s.opts.records.details(res)
	out.Task = s.newRemoteTask(wt, res.Meta)
	return out
}

// ResumeTask returns a handle on the server's task id, which a call of
// this remote handed back before, read again with tasks/get. A task the
// remote follows has one handle: while the remote holds it, from the call
// or an earlier ResumeTask, that one is returned, with this read taken into
// it, and is polled as before. A handle that has ended is not held, and a
// new one is made.
//
// A task the server no longer has is [agenttool.ErrTaskLost], and a handle
// held on it ends, lost, as its own poll would have it. The ref a started
// record has for the task, on ctx ([agenttool.ContextWithLostTaskRef]), goes
// to the server with the read: one that no longer has the task may end the
// work it names, and the error then says so.
//
// On a session of a protocol before 2026-07-28, which has no tasks, any id is
// [agenttool.ErrTaskLost] too, but a handle already held is not lost by a
// restart onto such a session, which may be for a while, as after a failed
// server/discover: it is unread, as from a server out of reach, and followed
// again if a later restart has tasks. It is polled until then, with no limit
// of its own, and ends detached when the remote closes.
func (s *Remote) ResumeTask(ctx context.Context, id string) (agenttool.Task, error) {
	if !s.opts.tasks {
		return nil, agenttool.ErrTaskLost
	}
	// The handle held before the read, and the epoch the read begins under.
	held, epoch := s.heldTask(id)
	began := time.Now()
	wt, meta, err := s.getTask(ctx, id)
	if held != nil && errors.Is(err, agenttool.ErrTaskLost) {
		held.end(err)
	}
	// Said of this read only: the handle held is not lost by it.
	if errors.Is(err, errNoTasksProtocol) {
		err = fmt.Errorf("%w: %w", agenttool.ErrTaskLost, err)
	}
	if err != nil {
		return nil, err
	}
	t, made := s.follow(wt, meta)
	if !made {
		// A handle made while the read was out, or one that has taken a
		// later read since, may know more: under an epoch older than any,
		// only an end is taken.
		if t != held || t.readSince(began) {
			epoch = -1
		}
		t.set(wt, false, epoch)
	}
	return t.handle, nil
}

// heldTask is the handle held on the task id, nil for none, and its epoch.
func (s *Remote) heldTask(id string) (*remoteTask, int) {
	s.followedMu.Lock()
	t := s.followed[id]
	s.followedMu.Unlock()
	if t == nil {
		return nil, 0
	}
	return t, t.currentEpoch()
}

// unfollow lets go of the handle t, which has ended; t.mu is held.
func (s *Remote) unfollow(t *remoteTask) {
	s.followedMu.Lock()
	defer s.followedMu.Unlock()
	delete(s.followed, t.id)
}

// tasksSession reports whether session is of a revision that has tasks.
func tasksSession(session *sdk.ClientSession) bool {
	init := session.InitializeResult()
	return init != nil && init.ProtocolVersion >= tasksProtocol
}

// errNoTasksProtocol is that of reading a task over a session without them.
var errNoTasksProtocol = errors.New("the server's protocol is before " + tasksProtocol + ", which has no tasks")

// getTask reads the task, with the _meta of its result. A task the server
// says it does not have is [agenttool.ErrTaskLost].
func (s *Remote) getTask(ctx context.Context, id string) (wireTask, sdk.Meta, error) {
	session := s.Session()
	if !tasksSession(session) {
		return wireTask{}, nil, fmt.Errorf("mcp: task %s: %w", id, errNoTasksProtocol)
	}
	params := &taskParams{TaskID: id}
	if ref := agenttool.LostTaskRefFrom(ctx); len(ref) > 0 {
		params.Meta = sdk.Meta{TaskRefMetaKey: ref}
	}
	res, err := sdk.CallCustomMethod[*taskParams, *taskResult](withTaskName(ctx, id), session, TasksGetMethod, params)
	if err != nil {
		var we *jsonrpc.Error
		if errors.As(err, &we) && we.Code == tasksCodeLost {
			err = fmt.Errorf("%w: %s", agenttool.ErrTaskLost, we.Message)
		}
		return wireTask{}, nil, err
	}
	if res.Status == string(agenttool.TaskCancelled) {
		if rec, ok := s.opts.records.in(res.Meta); ok {
			res.record = &rec
		}
	}
	return res.wireTask, res.Meta, nil
}

// The handle on a server's task.

// remoteTask is a task a server owns, watched by polling tasks/get at
// the interval the server asks, never under [minTaskPoll], until it
// ends or the remote closes.
type remoteTask struct {
	s     *Remote
	id    string
	about string
	ref   json.RawMessage
	done  chan struct{}
	kick  chan struct{}
	// handle is what the remote hands out: the task, or the task with its
	// output.
	handle agenttool.Task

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
// is meta: the one held on it, else a new one.
func (s *Remote) newRemoteTask(wt wireTask, meta sdk.Meta) agenttool.Task {
	t, _ := s.follow(wt, meta)
	return t.handle
}

// follow returns the handle held on the task wt. With none held it makes
// one from wt and meta, holds it, starts its poll and reports true; one
// whose meta names its output is a [remoteOutputTask].
func (s *Remote) follow(wt wireTask, meta sdk.Meta) (*remoteTask, bool) {
	s.followedMu.Lock()
	defer s.followedMu.Unlock()
	if t, ok := s.followed[wt.TaskID]; ok {
		return t, false
	}
	about, _ := meta[TaskAboutMetaKey].(string)
	t := &remoteTask{s: s, id: wt.TaskID, about: agenttool.AboutOf(said{about: about}), done: make(chan struct{}), kick: make(chan struct{}, 1)}
	if v, ok := meta[TaskRefMetaKey]; ok {
		t.ref, _ = json.Marshal(v)
	}
	t.set(wt, true, 0)
	// A seed that is already terminal carries no result: read it at once.
	if agenttool.TaskStatus(wt.Status).Terminal() {
		t.kick <- struct{}{}
	}
	t.handle = t
	if uri, ok := meta[TaskOutputMetaKey].(string); ok && uri != "" {
		t.handle = &remoteOutputTask{remoteTask: t, uri: uri}
	}
	if s.followed == nil {
		s.followed = map[string]*remoteTask{}
	}
	s.followed[t.id] = t
	go t.poll(s.tasksCtx)
	return t, true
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

// said is what a server says a task is about, for [agenttool.AboutOf] to make a
// line of once, as the handle is made: it may be of any length.
type said struct {
	agenttool.Task
	about string
}

func (s said) About() string { return s.about }

func (t *remoteTask) ID() string            { return t.id }
func (t *remoteTask) About() string         { return t.about }
func (t *remoteTask) Ref() json.RawMessage  { return t.ref }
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

// readSince reports whether a read of the task has been taken since at.
func (t *remoteTask) readSince(at time.Time) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fresh.After(at)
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
		t.s.unfollow(t)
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
	t.s.unfollow(t)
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
// other than the task being lost is taken as passing, and the task polled
// again.
func (t *remoteTask) fetch(ctx context.Context) bool {
	epoch := t.currentEpoch()
	wt, _, err := t.s.getTask(ctx, t.id)
	if err != nil {
		if errors.Is(err, agenttool.ErrTaskLost) {
			t.end(err)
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
		if errors.Is(err, agenttool.ErrTaskLost) {
			t.end(err)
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
// answered cancel, and the task's message says it was asked. Under
// [WithURLQuestions] a URL question is left to the harness.
func (t *remoteTask) read(wt wireTask) agenttool.TaskState {
	st := t.s.opts.records.stateOf(wt)
	if t.s.opts.questions == nil {
		return st
	}
	asked := len(st.Questions) > 0
	t.mu.Lock()
	defer t.mu.Unlock()
	for key, q := range st.Questions {
		if t.s.opts.urlQuestions && webPage(q) {
			continue
		}
		delete(st.Questions, key)
		if t.declined[key] {
			continue
		}
		if t.declined == nil {
			t.declined = map[string]bool{}
		}
		t.declined[key] = true
		if len(t.said) < maxShown {
			said := "the server asked a question of the task, which was answered cancel: " + strconv.Quote(oneLine(q.Message, maxMessageRunes))
			if t.s.opts.urlQuestions && q.URL != "" {
				said = pageNote(string(agenttool.ActionCancel))
			}
			t.said = append(t.said, said)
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
	if asked && len(st.Questions) == 0 {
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
func (rs records) stateOf(wt wireTask) agenttool.TaskState {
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
		r, err := rs.resultOf(&ctr, "")
		if err != nil {
			// A tool error is a completed task whose result is the error, and
			// whose Err is that error, as the work's own task says it.
			er := agenttool.ErrorResult(err)
			er.Details = r.Details
			r = er
			st.Err = err
		}
		st.Result = &r
	case agenttool.TaskCancelled:
		if wt.record != nil {
			st.Result = &agenttool.Result{Details: *wt.record}
		}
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
