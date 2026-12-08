# RFC 0002: Tasks and Events

Status: draft 0.1 (proof of concept)
Author: Christopher Davenport
Discussion: the pull request that adds this file. It extends RFC 0001,
the tool contract; the Go module at the root is the reference binding.

## Summary

RFC 0001 covers a call that answers when it returns. This RFC covers
input that reaches a harness at some other time. There are two kinds,
and they are kept apart:

- A **task** is a call whose work goes on after the call returns. The
  tool answers at once with a result the model reads now and a
  **handle**. When the work ends, the handle carries the call's real
  result. A task belongs to one call, ends once, and can be cancelled
  and asked questions.
- An **event** is something that happened at a **source** with no call
  waiting for it: a CI run failed, a file changed, the language server
  has new diagnostics, an email arrived. A source produces events until
  it is stopped. A watcher deduplicates them and resumes by cursor.

The harness owns both. It waits for a task's end and delivers the late
result to the call that started it. It runs event sources, and it
delivers their events as outside input. Neither part polls: a task's
handle signals its end, and a source writes to a sink.

The task half follows MCP's Tasks extension (`io.modelcontextprotocol/tasks`,
SEP-2663) and the event half follows MCP Events (`io.modelcontextprotocol/events`,
SEP-3415), both of protocol revision 2026-07-28. The contract does not
depend on MCP: in-process work, an MCP server and an A2A peer produce
the same handles and the same events.

## Motivation

Every host that runs long work, or that reacts to the world, has built
its own way to do it. dax has five:

- the `background` tool's processes, which answer "started" and deliver
  their exit later;
- sub-agents started with `background: true`, which do the same;
- the `Background` record (v0.0.34), which tells a client that work is
  still in motion;
- MCP Events, polled by `eventHub` and delivered as follow-ups;
- `extension.Env.Deliver`, through which an extension hands the session
  anything late.

Each has its own id, its own end, its own delivery, its own framing and
its own cleanup on resume. None of it is reachable by a tool outside dax.
An in-process tool has no way to say that something happened (the
language server's diagnostics after an edit), so that idea was deferred
until it had a contract.

MCP has since specified both halves on the wire, as two extensions owned
by one working group: Tasks for a request answered later, Events for
happenings with no request. This RFC gives agenttool the same split. A
harness takes either from any producer, and a tool written once runs
under any harness.

## Goals

- **Two kinds, kept apart.** A late result names its call. An event
  names its source. Neither is made to look like the other.
- **The tool decides, the harness agrees.** A tool hands back a task, or
  emits an event, only through a capability the harness put on its
  context. Under a harness without one, the same tool runs its work in
  the call and says nothing.
- **The harness never polls.** A task's handle signals its end, and a
  source writes to a sink. How a remote end or event is learned (a push
  or polling) is the binding's.
- **Survive restarts where the producer does.** A task is found again by
  its id, and a source resumes from a cursor. A producer that ends with
  the process says so: a task is lost, and a source reports a gap.
- **MCP-compatible by construction.** Statuses, fields and error rules
  are MCP's, so the MCP binding translates and never reinterprets.

## Non-goals

- How late input reaches the model: whether it joins a run or starts
  one, and how it is framed. That is the harness's (agentturn, dax).
  This RFC says only what each kind names and that its data is
  untrusted.
- Durable storage. `LocalTasks` and `LocalEvents` keep their state in
  memory. A server that must keep tasks or cursors across restarts
  brings its own store.
- Choosing what to subscribe to. A harness's configuration decides which
  sources run. This RFC says how a source runs once chosen.
- Progress streams. MCP forbids progress notifications on a task. A task
  says how it is going in its message, and a tool that streams output
  keeps it where the model can read it (RFC 0001's kept outputs).

## Terminology

- **Task**: work a call started that goes on after the call returned.
- **Handle**: the value the harness holds for a task (`Task`).
- **Immediate result**: what the model reads when the call returns, MCP's
  `io.modelcontextprotocol/model-immediate-response`.
- **Owner**: whoever runs a task's work: this process (`LocalTasks`), an
  MCP server, an A2A peer.
- **Terminal**: completed, failed or cancelled.
- **Event**: one occurrence at a source (`EventOccurrence`).
- **Source**: what produces events, under one subscription
  (`EventSource`).
- **Sink**: what takes events: the harness's inbox, or a relay
  (`EventSink`).
- **Cursor**: a source's position after an event, opaque to everyone but
  the source.
- **Gap**: events lost before a cursor, because the source no longer
  reaches back that far.

## Which kind

| | Task | Event |
| --- | --- | --- |
| started by | a call | the harness's configuration, or a call that set up a watch |
| names | the call that started it | its source |
| ends | once, in a terminal status | when stopped; a source has no end of its own |
| carries | the call's result, or why there is none | a payload |
| cancel, questions | yes | no |
| resume after a restart | by task id, where the owner outlives the process | by cursor, where the source replays |
| lost while away | never silently: a task the owner no longer has is failed, lost | possibly: a gap says so |
| the model reads it as | the late result of its own call | outside input, untrusted |
| MCP | Tasks, SEP-2663 | Events, SEP-3415 |

The test is whether a call is waiting for it. "My build finished" is a
task: a call started the build, and a lost result would leave that call
running forever. "The main branch went red" is an event: nobody asked,
and a missed one is recoverable by looking.

The two compose. A tool that sets up a watch ("tell me when CI run 4821
finishes") is a task whose work watches a source and emits each event
through the harness's inbox until it is cancelled. The task gives the
watch its lifecycle, its record beside the call and its cancel. The
source gives the stream.

## Part I: Tasks

### The task

A task has an id, a status, an optional message, the times it was
created and last updated, and a TTL. Depending on its status, it also
has a result, an error or questions.

| Status | Meaning | Carries |
| --- | --- | --- |
| `working` | running | message |
| `input_required` | waiting on answers | questions, each keyed by an id unique over the task's life |
| `completed` | produced the call's result | result |
| `failed` | could not produce a result | error |
| `cancelled` | stopped because it was cancelled | |

```
working ──► input_required ──► working
   │               │
   └──────┬────────┘
          ▼
 completed | failed | cancelled
```

**Completed versus failed** follows MCP. A tool that returns an error
has *completed*: the call ran, and its result is the error result, the
same `Error: ...` output RFC 0001 gives a call that is not a task.
*Failed* is for work that produced no result at all: it panicked, it
was lost with the process that ran it, it expired, or the transport to
its owner failed.

A terminal status never changes. Cancel is cooperative: the task may
still complete or fail if the work ended first.

### Starting a task

A harness that takes tasks puts a `Tasks` on the call's context. Its
presence is the harness's consent. A tool MUST NOT hand back a task
without it, because a harness that does not know tasks would take the
immediate result as the call's whole answer.

A tool decides per call. `RunAsTask(ctx, immediate, fn)` checks the
context. When it carries `Tasks`, `fn` runs as a task, and the call
returns `immediate` with the handle in `Result.Task`. Otherwise `fn`
runs in the call, and the call returns its result.

The work's context is detached from the call's. The call ending does not
stop it, and the call's values (the recorder, the call id, the
elicitor, the inbox) still reach it. `Cancel` stops it. Work says how it
is going with `SetTaskMessage`.

### The handle

```go
type Task interface {
	ID() string
	State(ctx) (TaskState, error) // a read now
	Done() <-chan struct{}        // closed once terminal
	Cancel(ctx) error             // cooperative
}
type TaskAnswerer interface { Answer(ctx, key, Answer) error }
```

`Done` is how a harness learns of the end, in every binding. A remote
handle closes it from a push where the binding has one, and from polling
at the owner's interval where it does not.

### Questions

Work under a task asks as any tool asks, through the elicitor on its
context (RFC 0001, Questions).

- When the asker is in this process (a harness running its own tools),
  the question goes to the call's elicitor, as it would have.
- When the asker reads the task from outside (a server serving tasks
  over MCP), `LocalTasks.AskThroughTask` turns the question into the
  task's state. The status becomes `input_required`, the question sits
  under a fresh key, and `Answer` with that key resumes the work. This
  is MCP's `inputRequests` and `tasks/update`.

### The harness's part

When a call returns a result with a task, the harness:

1. gives the model the immediate result as the call's output;
2. records the task beside the call: RFC 0001's `Background` record,
   started with kind `task` and the task's id, and ended with the
   terminal status as its reason;
3. waits on `Done`, reads `State`, and delivers the result (or the
   failure, or the cancellation) as the late result of that call;
4. offers the model a way to cancel and to wait, through `Cancel` and
   `Done`;
5. keeps the ids of tasks still running when a session closes. On
   resume, it asks each tool that is a `TaskResumer` for its handle
   again, and records every other task as failed with `ErrTaskLost`.

## Part II: Events

### The event

An event has an id, a type name, a time, a payload, and a cursor. These
are MCP's occurrence fields, except that the cursor sits on every event,
as MCP's push and webhook modes put it.

- The **id** is stable within the source. The same event reached twice,
  by a replay or by two routes, has the same id, and a harness
  deduplicates on it. Where the upstream has an id (a GitHub delivery, a
  message id), the source uses it.
- The **payload** is the source's, and is untrusted. The harness frames
  it as data before a model reads it, as it frames a tool's output.
- The **cursor** is the source's position after the event. It is empty
  for a source that does not replay.

### Sources and sinks

```go
type EventSink interface {
	Emit(ctx, EventOccurrence) error
	Gap(ctx, cursor string) error
}
type EventSource interface {
	Watch(ctx, from string, sink EventSink) error
}
```

A harness runs a source with `Watch`. The source delivers events after
`from` (empty is from now) to the sink, in order, until the context
ends or the source does, and returns what ended it. The harness keeps
the last cursor it took, and passes it as `from` to resume.

- **An error from `Emit` is the sink not taking the event.** The source
  stops without advancing past it, so a resumed watch delivers it again.
  Delivery is at least once, and the id makes a repeat harmless.
- **A gap is reported, not hidden.** When `from` is older than the
  source still holds, the source calls `Gap` before what it does hold. A
  reader that needs the lost events reads the state some other way,
  usually through a tool.
- **A source's lifetime is the harness's.** It runs while its context
  does. A source a call set up is stopped when that call's task is
  cancelled (see "Which kind").

### Emitting from a tool

A harness that takes events from tools puts its inbox on the call's
context (`ContextWithEvents`). A tool finds it with `EventsFrom`, and
says what happened through `Emit`. The harness binds the inbox to the
tool, so an event's source is the tool's and is not the tool's to
claim. A tool without an inbox says nothing; that is not an error.

This is how the language server's diagnostics after an edit, or a file
watcher's change, reach the harness. These are the "tool events into
the loop" that were deferred until there was a contract for them.

`LocalEvents` is a sink and a source at once. Emitters write to it, and
watchers read from it with replay over a bounded record (`Keep`). A
cursor older than the record is a gap. It is what a tool emits into
when its events outlive one watcher, and what a server serves emitted
events from.

### The harness's part

For each source it runs, the harness:

1. keeps the last cursor it took, and resumes from it;
2. deduplicates by event id within the source;
3. delivers each event as outside input, framed as untrusted data and
   named by its source and type, never as a call's result;
4. bounds what waits while it is busy, and says what it dropped;
5. tells the user of a gap.

## Part III: Bindings

### Go

| Contract | Go |
| --- | --- |
| task handle | `Task`, `TaskAnswerer` |
| a snapshot | `TaskState`, `TaskStatus` |
| harness consent to tasks | `Tasks` on the context: `ContextWithTasks`, `TasksFrom` |
| a tool becoming a task | `RunAsTask`; `Result.Task` |
| work's message | `SetTaskMessage` |
| finding a task again | `TaskResumer`, an optional property: `WithTaskResumer`, `ResumeTaskOf`; `Wrap` and `Follow` forward it |
| in-process task owner | `LocalTasks` (`Start`, `Get`, `Forget`, `AskThroughTask`) |
| lost | `ErrTaskLost` |
| an event | `EventOccurrence` |
| a source, a sink | `EventSource`, `EventSink` |
| the harness's inbox | `EventSink` on the context: `ContextWithEvents`, `EventsFrom` |
| in-process source and sink | `LocalEvents` (`Keep`) |

### MCP

Tasks:

| Contract | MCP 2026-07-28 |
| --- | --- |
| harness consent | `io.modelcontextprotocol/tasks` in the request's client capabilities |
| handle returned | `CreateTaskResult`, `resultType: "task"` |
| immediate result | `_meta["io.modelcontextprotocol/model-immediate-response"]` |
| `State` | `tasks/get` |
| `Cancel` | `tasks/cancel` |
| `Answer` | `tasks/update` `inputResponses` |
| questions | `inputRequests` |
| `Done` | `notifications/tasks` on `subscriptions/listen`, else polling `tasks/get` at `pollIntervalMs` |
| completed / failed | `result` / `error`, with the same rule |
| `TaskResumer` | `tasks/get` with a kept `taskId` |

Events:

| Contract | MCP 2026-07-28 |
| --- | --- |
| a source | one event type under one subscription: `name` and `arguments` |
| `EventOccurrence` | `{eventId, name, timestamp, data, cursor}` |
| `Watch(from)` | `events/poll` from `cursor` (mcpclient's `EventLoop`), or `events/stream`, or a webhook subscription |
| `Gap` | `truncated: true` |
| deduplication | by `eventId` within the subscription |
| a server's emitted events | mcpserver's `Events` with an emit buffer, served from what tools emit |

**mcpclient** declares both extensions. For tasks, it turns a
`CreateTaskResult` into a `Result` with a remote `Task`, and implements
`TaskResumer`. For events, it already polls and takes webhooks
(`EventLoop`, `NewWebhookReceiver`); the binding wraps one subscription
as an `EventSource`, with `OnGap` as `Gap`.

**mcpserver**, for a client that declared tasks, puts a `LocalTasks`
(with `AskThroughTask`) on each call's context. It answers the call
with `CreateTaskResult` when the tool hands back a task, and serves
`tasks/get`, `tasks/update` and `tasks/cancel` from `LocalTasks.Get`.
For events, it serves the event types it registers, and can serve what
its tools emit by putting an inbox on their context that feeds an
emit-only type.

The proof of concept (`mcpclient/tasks_poc_test.go`) shows the task half
works on go-sdk v1.8.0, which has no Tasks support, and what it costs:

- the server side is receiving middleware on `tools/call`, returning a
  result type of our own, plus two custom methods;
- the SDK client decodes a `resultType: "task"` reply as an empty,
  successful `CallToolResult` and loses the task, so the client side
  wraps the transport's connection and rewrites that reply before the
  SDK reads it;
- the SDK sets `Mcp-Method` on `tasks/get` but not `Mcp-Name`, which
  must be the `taskId`. A round tripper, as `EventHeaders` is for
  events, adds it;
- the SDK's `subscriptions/listen` filter has no `taskIds`, and it has no
  way to receive a custom notification, so `Done` comes from polling
  until it does. The same gap blocks push for events (`events/stream`),
  which is why mcpclient takes poll and webhook only;
- over Streamable HTTP, 2026-07-28 needs `StreamableHTTPOptions.Stateless`.
  A stateful handler sends the client back to the 2025 handshake.

### A2A

| Contract | A2A |
| --- | --- |
| `working` | `submitted`, `working` |
| `input_required` | `input-required`, `auth-required` |
| `completed` | `completed` |
| `failed` | `failed`, `rejected`, `unknown` |
| `cancelled` | `canceled` |
| `Done` | push notification, `tasks/resubscribe`, or `tasks/get` |
| events | a task's status and artifact updates, as a source scoped to the task |

## Prior art

- MCP Tasks, SEP-2663, and its TypeScript requester package
  `@modelcontextprotocol/ext-tasks` (call, settle, recover), whose shape
  the handle follows. The MCP C# SDK serves tools as tasks with a filter
  on `tools/call`, as the proof of concept does in Go.
- MCP Events, SEP-3415: its three delivery modes, its cursor and its
  `truncated` flag, which the source contract reduces to one `Watch`.
- A2A's Task, the same lifecycle between agents.
- dax's background processes and sub-agents, its `eventHub`,
  `Env.Deliver`, and RFC 0001's `Background` record, which this
  generalises.

## Open questions

- **`Result.Task` or Details.** A field changes RFC 0001's result. A
  Details value would not, but a harness could miss it. The field is
  drafted because a missed task is a lost result.
- **The late result's shape.** Whether the record keeps it as a second
  output of the same call id, or as an input naming the call, is
  agentsession's. This RFC needs only that it names the call.
- **An event source as a tool property.** A tool that always emits (the
  language server's diagnostics) could declare its source, so a harness
  runs it without a call. Drafted instead: the tool emits to the inbox
  on its context.
- **Who names a source.** The harness binds the inbox to the tool. A tool
  with several kinds of event names them by `Name` within its source.
  Whether a source also needs arguments, as an MCP subscription has, is
  open.
- **TTL.** `LocalTasks` states a TTL and keeps tasks until `Forget`. A
  server needs expiry. Whether `LocalTasks` enforces it is open.
  `LocalEvents` bounds by count alone; MCP's emit buffer also bounds by
  age.
- **Progress.** `SetTaskMessage` is the only channel while working.
  Whether `Call.Update` under a task should set the message is open.
- **Push.** `Done` from `notifications/tasks`, and `Watch` over
  `events/stream`, both wait on the SDK reading `subscriptions/listen`,
  or on reading it ourselves.
