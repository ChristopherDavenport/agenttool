# RFC 0002: Tasks and Events

Status: draft 0.3
Author: Christopher Davenport
Discussion: the pull request that adds this file. It extends RFC 0001,
the tool contract; the Go module at the root is the reference binding.
Draft 0.2 folds in the answers of a study that built on draft 0.1
(agentstudies `round12/tasks-events`); draft 0.3, what came of building
new tools on 0.2 through dax. See [Changes since 0.2](#changes-since-02).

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

agentturn has three more: `tools/agent` and `tools/a2a` each have a
`WithDetach` option with its own callback, and `Agent.Deliver` takes
what the callbacks hand it. Each path has its own id, its own end, its
own delivery, its own framing and its own cleanup on resume, and each
was added to close one finding (agentturn #125, #127, #148, #244, #288,
#289, #290). None of it is reachable by a tool outside the harness that
built it. An in-process tool has no way to say that something happened
(the language server's diagnostics after an edit), so that idea was
deferred until it had a contract.

MCP has since specified both halves on the wire, as two extensions owned
by one working group: Tasks for a request answered later, Events for
happenings with no request. This RFC gives agenttool the same split. A
harness takes either from any producer, and a tool written once runs
under any harness.

## Goals

- **Two kinds, kept apart.** A late result names its call. An event
  names its source. Neither is made to look like the other, and neither
  is ever taken for the person's input.
- **The tool decides, the harness agrees.** A tool hands back a task, or
  emits an event, only through a capability the harness put on its
  context. Under a harness without one, the same tool runs its work in
  the call and says nothing.
- **The harness never polls, and a tool never waits on the harness.** A
  task's handle signals its end, and a source writes to a sink. How a
  remote end or event is learned (a push or polling) is the binding's.
  Emitting never blocks the emitter.
- **Survive restarts where the producer does.** A task is found again
  from its started record, and a source resumes from a cursor. Work
  that cannot be found again is ended where it can be, and recorded as
  lost.
- **MCP-compatible by construction.** Statuses, fields and error rules
  are MCP's, so the MCP binding translates and never reinterprets. The
  official MCP conformance suite is the test.

## Non-goals

- How late input is framed for the model. That is the harness's. This
  RFC says when it is taken (as SHOULDs), what it names, and that it is
  untrusted.
- Durable storage of task state. `LocalTasks` and `LocalEvents` keep
  theirs in memory. A server that must keep tasks or cursors across its
  own restarts brings its own store; what a harness keeps is in the
  session record.
- Choosing what to subscribe to. A harness's configuration decides which
  sources run. This RFC says how a source runs once chosen, and who may
  let it start runs.
- Progress notifications. MCP forbids them on a task; a task says how it
  is going in its message. Output a task prints while it runs is the
  optional [`TaskOutput`](#output-while-it-runs).

## Terminology

- **Task**: work a call started that goes on after the call returned.
- **Handle**: the value the harness holds for a task (`Task`).
- **Immediate result**: what the model reads when the call returns, MCP's
  `io.modelcontextprotocol/model-immediate-response`.
- **Owner**: whoever runs a task's work: this process (`LocalTasks`), an
  MCP server, an A2A peer.
- **Started record**: RFC 0001's `Background` record with phase
  `started`, kind `task` and the task's id, beside the call that started
  it. The **ended record** has phase `ended` and a reason.
- **Ref**: what a producer needs to find its work again, or end it, after
  the process that ran it ended; opaque to everyone else.
- **Terminal**: completed, failed or cancelled.
- **Late result**: a task's end, as the harness delivers it.
- **Event**: one occurrence at a source (`EventOccurrence`).
- **Source**: what produces events, under one subscription
  (`EventSource`).
- **Sink**: what takes events: the harness's **inbox**, or a relay
  (`EventSink`).
- **Cursor**: a source's position after an event, opaque to everyone but
  the source.
- **Gap**: events lost before a cursor, because the source no longer
  reaches back that far, or never issued the cursor.

## Which kind

| | Task | Event |
| --- | --- | --- |
| started by | a call | the harness's configuration, or a call that set up a watch |
| names | the call that started it | its source |
| ends | once, in a terminal status | when stopped; a source has no end of its own |
| carries | the call's result, or why there is none | a payload |
| cancel, questions, output | yes | no |
| resume after a restart | from its started record, where the owner outlives the process | by cursor, where the source replays |
| lost while away | never silently: a task the owner no longer has is recorded lost | possibly: a gap says so |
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

**Why it was cancelled.** A cancelled task's message says who ended it:
the model, the user, or the session closing. A harness cancels with a
reason on the context (`ContextWithCancelReason`); an owner that keeps
it puts it in the message and in the ended record's reason
(`cancelled: session closed`), so a reader of the record tells a close
from a cancel, and a resumed session does not mistake work the user
stopped for work it should look for. MCP's `tasks/cancel` carries no
reason; a remote owner's message is its own.

### Starting a task

A harness that takes tasks puts a `Tasks` on the call's context. Its
presence is the harness's consent. A tool MUST NOT hand back a task
without it, because a harness that does not know tasks would take the
immediate result as the call's whole answer.

A tool decides per call. `RunAsTask(ctx, immediate, fn)` checks the
context. When it carries `Tasks`, `fn` runs as a task, and the call
returns `immediate` with the handle in `Result.Task`. Otherwise `fn`
runs in the call, and the call returns its result. `RunAsTaskFunc(ctx,
fn, immediate)` is the same for a tool whose immediate result names the
task: `immediate` is called with the handle once the task has started.

`Tasks.Start`:

- MUST write the task's started record, beside the call on its context,
  **before** the work runs. A session cut at any point after the call
  began its task then records that it did ([Replay and
  resume](#replay-and-resume)).
- MUST give the work the values of the context it was given (the
  recorder, the call, the elicitor, the inbox, and whatever else the
  tool or a wrapper put there), and detach only its cancellation. The
  call ending does not stop the work; `Cancel` does. A harness whose
  `Start` runs the work on a context of its own, its run's, still
  carries every value of the call's: copying back the ones it knows of
  loses those it does not, a tool's inbox among them.
- writes the ended record, with the terminal status as its reason, when
  the work ends.

`LocalTasks` does all three. Work says how it is going with
`SetTaskMessage`, and names its ref with `SetTaskRef`.

### The handle

```go
type Task interface {
	ID() string
	State(ctx) (TaskState, error) // a read now
	Done() <-chan struct{}        // closed once terminal
	Cancel(ctx) error             // cooperative
}
type TaskAnswerer interface { Answer(ctx, key, Answer) error }
type TaskOutput interface { Output(ctx, since int64) (text []byte, next int64, err error) }
```

`Done` is how a harness learns of the end, in every binding. A remote
handle closes it from a push where the binding has one, and from polling
at the owner's interval where it does not.

`TaskAnswerer` and `TaskOutput` are optional properties of a handle. An
owner implements them on the handle itself: a wrapper that adds one
hides the others, so an owner that keeps output says so with a field
(`LocalTasks.KeepOutput`), not a wrapper.

A remote handle whose owner can no longer be reached (its connection
closed) while the task may still run closes `Done` with a failed state
whose error is `ErrTaskDetached`. The harness then leaves the started
record open, so a resumed session looks for the task again, rather than
recording it lost.

### Output while it runs

The work of a task writes what it prints to `TaskWriter(ctx)`. An owner
that keeps it, `LocalTasks` with `KeepOutput`, keeps the last bytes and
implements `TaskOutput`: `Output(since)` returns what is kept from a
byte offset and the offset to read from next, and never blocks.

A harness that takes tasks SHOULD offer the model one tool that reads a
task's new output by id, keeping the read position per task, and showing
the task's message for a task without `TaskOutput`. One tool serves
every producer, so a producer needs no `output` verb of its own, and a
read sends only what is new.

MCP has no channel for a task's output: a remote MCP task shows its
message. A2A streams artifact updates, which an A2A handle appends in
order.

### Questions

Work under a task asks as any tool asks, through the elicitor on its
context (RFC 0001, Questions).

- When the asker is in this process (a harness running its own tools),
  the question goes to the call's elicitor, as it would have. A front
  that stays attached after the call returned answers it; one that
  nobody attends answers it as a cancel, and the policy's own rule for
  an unanswered question applies.
- When the asker reads the task from outside (a server serving tasks
  over MCP), `LocalTasks.AskThroughTask` turns the question into the
  task's state. The status becomes `input_required`, the question sits
  under a fresh key, and `Answer` with that key resumes the work. This
  is MCP's `inputRequests` and `tasks/update`.

A question asked under a task names the call that started it, as any
question names its call, so a front can say which background work asks.

### The harness's part

When a call returns a result with a task, the harness:

1. gives the model the immediate result as the call's output, and
   clears the handle from what it records;
2. makes sure the started record is there: `Tasks.Start` wrote it for a
   task it started; for a task a tool handed back from elsewhere, a
   remote server's, the harness writes it on seeing the handle;
3. waits on `Done`, reads `State`, writes the ended record, and delivers
   the late result: the whole result, its parts and not only its text,
   or the failure, or the cancellation, as an input that names the call
   ([Part III](#part-iii-delivery));
4. offers the model a way to wait for a task, cancel it, and read its
   output, one set of tools for every producer, cancelling with the
   reason that the model asked;
5. on an abort of the run, leaves tasks running by default, since they
   are the agent's own work and an abort stops the run, not what it set
   in motion; a harness MAY offer to cancel them instead;
6. on closing, cancels the tasks it owns, which end with its process,
   with the reason that the session closed, and delivers no late result
   for them, since no run will take it; it leaves the rest running, with
   their started records open, for a resumed session to find.

### Replay and resume

RFC 0001's [Running a call again](0001-tool-contract.md#running-a-call-again)
runs an ambiguous call again when its tool says that is safe. A task
changes which calls are ambiguous:

- A call whose output is recorded is answered. It is never run again,
  task or not.
- A call with no output and **no started record** may have run: it is
  ambiguous, and RFC 0001's rule applies.
- A call with no output and **a started record** began its task; its
  work exists. It MUST NOT be run again. The harness answers it with an
  output saying the task was started and its result follows, and treats
  its task as below.

On resuming a session, the harness takes each started record with no
ended record after it, the latest for each task, and hands it to the
call's tool: `ResumeTaskOf(ctx, tool, started)`.

- A tool that finds the task again (`IsTaskResumer`) returns a handle,
  and the harness waits on it as on any task. A remote server's tool
  finds it by id.
- A tool that cannot re-attach to the work, a process whose output went
  with the process that read it, MAY end it from the record's `Ref`,
  and returns an error wrapping `ErrTaskLost` that says what it did.
- A tool that does not resume tasks, or one no longer there, yields
  `ErrTaskLost`.

For each lost task the harness writes the ended record with a reason
naming the loss and what was done, and delivers the call's late result
as failed, so no call waits forever.

`IsTaskResumer` and not the interface's presence says whether a tool
resumes: the tools this package builds and its wrappers implement
`TaskResumer` whether or not `WithTaskResumer` was given.

### Refs

A producer whose work can outlive its process, or be ended from outside
it, names it in the started record's `Ref`: for a local process, its
process group with what tells that group from a later one of the same
number (the leader's start time, the boot, the host); for a remote job,
the job's id. It writes it with `SetTaskRef` as soon as it knows it,
which writes the started record again; a reader takes the latest. Only
the producer reads it.

A workspace that runs processes for a tool SHOULD expose a durable ref
for each, and a way to end the work a ref names, so that a resumed
session reaps what a killed one left. A remote workspace whose
processes end with its client's session needs neither.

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
  Delivery is at least once, and the id makes a repeat harmless. A sink
  MAY so refuse, or block, a source's `Watch`, which runs on the
  harness's own goroutine; it never blocks a call ([Emitting from a
  tool](#emitting-from-a-tool)).
- **A gap is reported, not hidden.** When `from` is older than the
  source still holds, or is a cursor the source never issued (one kept
  across a restart of a source with no durable record), the source calls
  `Gap` and goes on from what it does hold, or from now. A gap's cursor
  is the position after the last event lost. A reader that needs the
  lost events reads the state some other way, usually through a tool.
- **A source's lifetime is the harness's.** It runs while its context
  does. A source a call set up is stopped when that call's task is
  cancelled.

### Emitting from a tool

A harness that takes events from tools puts its inbox on the call's
context (`ContextWithEvents`). A tool finds it with `EventsFrom`, and
says what happened through `Emit`. The harness binds the inbox to the
tool and the call, so an event's source is the tool's and is not the
tool's to claim. A tool without an inbox says nothing; that is not an
error.

An event emitted by a task's work, a watch's, names that task as well
as its tool: the inbox reads the task from the context
(`TaskIDFrom`), carried there by `Tasks.Start`. Two watches by one tool
are then two sources: each is deduplicated, bounded and attributed
apart, the model reads which watch an event is from, and cancelling one
stops only its events.

`Emit` on a tool's inbox MUST return without waiting for the event to
be delivered, and fails only for a malformed event (no id, no name). A
tool that emits usually runs inside the run that would take the event,
and a run cannot take a follow-up while its tool waits, so waiting
deadlocks. A full inbox drops; it never refuses a tool, which has no
cursor to resume from and nobody to retry.

A tool that needs every event delivered emits into a `LocalEvents`,
which never blocks and keeps a bounded record, and the harness watches
that: the record is then the buffer, and its gap the only loss.

### The harness's part

For each source it runs, the harness:

1. keeps the last cursor it took, and resumes from it;
2. deduplicates by event id within the source, a tool's events within
   the call, or the task, that emitted them;
3. delivers each event as outside input, framed as untrusted data and
   named by its source and type, never as a call's result
   ([Part III](#part-iii-delivery));
4. bounds what waits for the agent, per source, counting what it has
   handed over and the agent has not taken, not only what it holds:
   when full it drops the oldest and says how many in the next delivery,
   or, for a source that replays, refuses the event so the watch
   resumes from the last cursor taken;
5. holds an event that a tool caused while the agent handled an event
   of the same source, and delivers it only with a run something else
   starts: that is what stops a loop, where handling an event causes
   the same event (a formatter run on a file change changes the file).
   A rate limit only slows such a loop, and deduplication by content
   both misses a loop whose output differs and drops a real event that
   repeats one;
6. tells the user of a gap.

## Part III: Delivery

Both kinds reach a session as input it did not ask for at that moment.

**Provenance** (MUST). Neither a late result nor an event is recorded,
or presented to the model, as the person's input. A late result names
the call it belongs to; an event names its source. agentturn #244 and
#289 were each a breach of this.

**Timing** (SHOULD).

- A late result is the agent's own work. It joins a run in flight
  before that run's next model call, as a steer would, and starts a run
  when the agent is idle.
- An event is outside input. It does not steer a run: it waits as a
  follow-up, taken when the run would otherwise end.

A harness MAY differ, a daemon that batches its inputs for one, where it
has reason to; the provenance rule holds whatever the timing.

**Who may start runs** (MUST). Only the user's own configuration may let
an event source start runs, and no emitter can ask for it: not a tool
for its inbox, and not a project's MCP server for its events. This is
RFC 0001's rule for questions in another place: what a tool may do to
the session is what the harness put on its context. Every other source
feeds a run in flight or waits, within its bound, for the next run, and
is handed to that run's first turn. A late result always may start a
run: its call started it.

**The record.** A late result is recorded as an input item that names
its call, never as a second output of the call, whose output stays the
immediate result.

- The item's source is the call's callee trigger: kind `callee`, ref the
  call's id, and the task's id beside it.
- A remote task's call also has a `peer` link, written when the task was
  learned, naming the owner and the task; the item names that link with
  `from_link` (agentsession format 0.14).
- A local task has no link, since its work keeps no record of its own;
  the callee trigger alone ties the item to its call.
- A harness writes a delivery to the record before it returns, so a
  delivery made while the session waits, on an approval for one, is not
  lost if the process ends there.

## Part IV: Bindings

### Go

| Contract | Go |
| --- | --- |
| task handle | `Task`; optional `TaskAnswerer`, `TaskOutput` |
| a snapshot | `TaskState`, `TaskStatus` |
| harness consent to tasks | `Tasks` on the context: `ContextWithTasks`, `TasksFrom` |
| a tool becoming a task | `RunAsTask`, `RunAsTaskFunc`; `Result.Task` |
| work's message, ref, output | `SetTaskMessage`, `SetTaskRef`, `TaskWriter` |
| the task the work runs under | `TaskIDFrom` |
| why a task was cancelled | `ContextWithCancelReason` |
| the records | `Background` (`Ref` on a started record), `BackgroundKindTask` |
| finding a task again | `TaskResumer` (`ResumeTask(ctx, started Background)`), `IsTaskResumer`, `ResumeTaskOf`, `WithTaskResumer`; `Wrap` and `Follow` forward it |
| in-process task owner | `LocalTasks` (`Start`, `Get`, `Forget`, `AskThroughTask`, `KeepOutput`, `TTL`) |
| lost, unreachable | `ErrTaskLost`, `ErrTaskDetached` |
| an event | `EventOccurrence` |
| a source, a sink | `EventSource`, `EventSink` |
| the harness's inbox | `EventSink` on the context: `ContextWithEvents`, `EventsFrom` |
| in-process source and sink | `LocalEvents` (`Keep`) |

`Result.Task` is a field, not a Details value: Details may be written to
the record, and a live handle must not be, and a harness that missed a
handle in Details would lose the call's result.

### MCP

Tasks:

| Contract | MCP 2026-07-28 |
| --- | --- |
| harness consent | `io.modelcontextprotocol/tasks` in the request's client capabilities; a client drops it from a call whose context has no `Tasks` |
| handle returned | `CreateTaskResult`, `resultType: "task"` |
| immediate result | `_meta["io.modelcontextprotocol/model-immediate-response"]` |
| `State` | `tasks/get` |
| `Cancel` | `tasks/cancel` |
| `Answer` | `tasks/update` `inputResponses` |
| questions | `inputRequests` |
| `Done` | `notifications/tasks` on `subscriptions/listen`, else polling `tasks/get` at `pollIntervalMs` |
| completed / failed | `result` / `error`, with the same rule |
| `TaskResumer` | `tasks/get` with the started record's id |
| `ErrTaskLost` | `tasks/get` answers -32602 |
| refusal to a client without the extension | -32021, with `data.requiredCapabilities` naming the extension |
| `Mcp-Name` | the `taskId` on `tasks/get`, `tasks/update` and `tasks/cancel`; a server refuses a mismatch with -32020 |
| `TaskOutput` | none; a server MAY offer its own tool |

Events:

| Contract | MCP 2026-07-28 |
| --- | --- |
| a source | one event type under one subscription: `name` and `arguments` |
| `EventOccurrence` | `{eventId, name, timestamp, data, cursor}` |
| `Watch(from)` | `events/poll` from `cursor` (mcpclient's `EventLoop`), or `events/stream`, or a webhook subscription |
| `Gap` | `truncated: true` |
| deduplication | by `eventId` within the subscription |
| a server's emitted events | mcpserver's `Events` with an emit buffer, served from what tools emit |

**mcpclient** `WithTasks` declares the extension, turns a
`CreateTaskResult` into a `Result` whose `Task` is a remote handle
(polling `tasks/get`, `tasks/cancel`, `tasks/update`), sets `Mcp-Name`
through `TaskHeaders`, and makes the remote's tools resume tasks
(`Remote.ResumeTask`). For events it polls and takes webhooks
(`EventLoop`, `NewWebhookReceiver`); the binding wraps one subscription
as an `EventSource`.

**mcpserver** `AddTasks`, for a client that declared the extension,
puts a `LocalTasks` (with `AskThroughTask`) on each call's context,
answers a call whose tool handed back a task with `CreateTaskResult`,
serves `tasks/get`, `tasks/update` and `tasks/cancel` from it, checks
`Mcp-Name`, and advertises the extension. `MissingTasksCapability` is
the -32021 a tool that must run as a task returns to a client without
the extension.

The binding passes every check of the official MCP conformance suite's
ten `tasks-*` server scenarios for 2026-07-28 (44 of 44, suite
`modelcontextprotocol/conformance`, served by
`mcpserver/examples/tasks-conformance`). It works on go-sdk v1.8.0,
which has no Tasks support, at these costs:

- the server side is receiving middleware on `tools/call`, returning a
  result type of its own, and custom methods;
- the SDK client decodes a `resultType: "task"` reply as an empty,
  successful `CallToolResult` and loses the task, so the client wraps
  the transport's connection and rewrites that reply before the SDK
  reads it;
- the SDK sets no `Mcp-Name` on a custom method, so a round tripper
  does;
- the SDK's `subscriptions/listen` has no `taskIds` filter and cannot
  receive a custom notification, so `Done` comes from polling, and
  events from `events/poll` or webhooks, not `events/stream`;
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
| `TaskOutput` | the task's artifact updates, in order |
| events | a task's status and artifact updates, as a source scoped to the task |

A tool that calls a peer hands back its own `Task` wrapping the A2A
task, with the A2A task's id, rather than running the follow in a
`LocalTasks`: the call then has one id, which its `peer` link, its
started record and its late result's trigger all name, and its `Cancel`
sends the peer's cancel.

## Prior art

- MCP Tasks, SEP-2663, and its TypeScript requester package
  `@modelcontextprotocol/ext-tasks` (call, settle, recover), whose shape
  the handle follows. The MCP C# SDK serves tools as tasks with a filter
  on `tools/call`, as mcpserver does in Go.
- MCP Events, SEP-3415: its three delivery modes, its cursor and its
  `truncated` flag, which the source contract reduces to one `Watch`.
- A2A's Task, the same lifecycle between agents.
- dax's background processes and sub-agents, its `eventHub`,
  `Env.Deliver`, agentturn's `WithDetach` options and `Deliver`, and
  RFC 0001's `Background` record, which this generalises.
- agentstudies round 12, `tasks-events`, which built on draft 0.1:
  agentturn consuming tasks, `tools/agent`'s detach as a task, dax's
  background processes reaped on resume after a SIGKILL, an inbox fed
  by a tool, a clock and an MCP event type, and the record of a late
  result.

## Open questions

- **Push.** `Done` from `notifications/tasks`, and `Watch` over
  `events/stream`, both wait on go-sdk reading extension notifications
  from `subscriptions/listen` (typescript-sdk #2569 is the same gap), or
  on reading it ourselves.
- **Becoming a task late.** A call that runs in the call and becomes a
  task only once it has run for a while, a soft timeout, needs a
  `RunAsTaskAfter`; `RunAsTask` decides at the start.
- **Work that leaves its group.** A process that leaves its process
  group (`setsid`, `nohup`) is not named by its ref and not reaped.
  Resume on another host, or after a reboot, is untested.
- **Attribution through a shell.** The loop guard needs to know what the
  agent's own tools caused; a change made by a command the shell ran is
  not attributed.
- **The remote crash window.** A remote task's started record is written
  when the handle comes back; a crash between the server creating it and
  the client recording it leaves a call with no output and no record,
  ambiguous under RFC 0001, while the server's task runs on.
- **Which to drop.** A full inbox drops the oldest; a source whose
  latest state is what matters (a CI status) would drop the newest but
  one. Whether a source can say so is open.
- **TTL.** `LocalTasks` states a TTL and keeps tasks until `Forget`; a
  server needs expiry, and `LocalEvents` bounds by count alone, where
  MCP's emit buffer also bounds by age.
- **The client scenarios.** The client half has not been run against
  the conformance suite's client scenarios.

## Changes since 0.2

From building two tools of shapes a call cannot take, a build that
decides for itself whether to be a task and a watch that is a task
emitting events, and running them through dax with no dax import but
its workspace (agentstudies `round12/tasks-events/notes-adopt-b.md`):

- `Tasks.Start` carries every value of the call's context even when it
  runs the work on a context of its own: a harness that copied back the
  values it knew lost a tool's inbox.
- A cancel says why (`ContextWithCancelReason`): a session closing is
  recorded as `cancelled: session closed`, not as a cancel. On closing,
  a harness delivers no late result for the tasks it cancels.
- An event a task's work emits names the task (`TaskIDFrom`), so two
  watches of one tool are deduplicated, bounded and attributed apart.
- The harness's tools to wait, cancel and read output serve every
  producer, and cancel with the model's reason.

## Changes since 0.1

From the study (agentstudies `round12/tasks-events/findings.md`):

- `Tasks.Start` writes the started record before the work runs, keeps
  the context's values, and writes the ended record; `LocalTasks` does.
  A pending call with a started record is resumed, never run again
  (Replay and resume).
- `TaskResumer.ResumeTask` takes the started record, may end work it
  cannot re-attach, and `IsTaskResumer` says whether a tool resumes.
  `Background` gains `Ref`, written with `SetTaskRef`. Added
  `ErrTaskDetached`.
- Added `RunAsTaskFunc`, and `TaskOutput`, `TaskWriter` and
  `LocalTasks.KeepOutput`, replacing the progress-streams non-goal.
- The harness's part of tasks says what abort and close do, that the
  late result is whole, and that a question under a task names its call.
- Emit never blocks a tool and fails only for a malformed event; the
  bound counts what was handed over; a loop is held by attribution; a
  cursor a source never issued is a gap.
- Part III, Delivery, new: the provenance MUST, the timing SHOULDs, who
  may start runs, and the record of a late result. The open questions on
  `Result.Task` and on the late result's shape are closed.
- The MCP binding is mcpclient `WithTasks` and mcpserver `AddTasks`,
  with -32021's data and the -32020 `Mcp-Name` check, and passes the
  conformance suite's tasks scenarios.
