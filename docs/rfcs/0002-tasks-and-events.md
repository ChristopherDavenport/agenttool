# RFC 0002: Tasks and Events

Status: draft 0.6
Author: Christopher Davenport
Discussion: the pull request that adds this file. It extends RFC 0001,
the tool contract; the Go module at the root is the reference binding.
Draft 0.2 folds in the answers of a study that built on draft 0.1
(agentstudies `round12/tasks-events`); draft 0.3, what came of building
new tools on 0.2 through dax; draft 0.4, a review of the text and
porting dax's background sub-agents; draft 0.5, the first runs of a dax
built on 0.4 against a real model, and declaring in the record what may
start a run; draft 0.6, a task's output over MCP, as a resource read
from an offset. See [Changes since 0.5](#changes-since-05).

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

Both are declared in the session's record as they are set going: a
task's started record beside its call, a watched source's started
record when its watch starts, each carrying the consent the harness
stamped on it. A run that no person asked for starts only for a
producer so declared ([Who may start runs](#part-iii-delivery)), so
what the session has in motion, and whether something may start a run
while it is idle, is read from those records alone. A served front's
caller (an A2A client, a control client) is not a producer: it is a
principal the front authenticated, and its input is a person's.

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
  own restarts brings its own store. A harness keeps the records of
  tasks in the session record, and its sources' cursors where it
  chooses.
- Choosing what to subscribe to. A harness's configuration decides which
  sources run. This RFC says how a source runs once chosen, and who may
  let it start runs.
- Progress notifications. MCP forbids them on a task; a task says how it
  is going in its message. Output a task prints while it runs is the
  optional [`TaskOutput`](#output-while-it-runs).

## Conventions

The key words MUST, MUST NOT, SHOULD, SHOULD NOT and MAY are to be read
as in BCP 14 (RFC 2119, RFC 8174) when, and only when, they appear in
capitals. Text without them describes; the reference binding's behaviour
is described, and a binding may do otherwise where no key word binds it.
[Conformance](#conformance) gathers the requirements by party.

This RFC amends RFC 0001 in three places, listed in [Amendments to RFC
0001](#amendments-to-rfc-0001): a result may carry a task, the
`Background` record, and the task-resumer property.

## Terminology

- **Task**: work a call started that goes on after the call returned.
- **Handle**: the value the harness holds for a task (`Task`).
- **Immediate result**: what the model reads when the call returns, MCP's
  `io.modelcontextprotocol/model-immediate-response`.
- **Owner**: whoever runs a task's work: this process (`LocalTasks`), an
  MCP server, an A2A peer.
- **Started record**: a [`Background` record](#the-records) with phase
  `started`, kind `task` and the task's id, beside the call that started
  it. The **ended record** has phase `ended` and a reason.
- **Ref**: what a producer needs to find its work again, or end it, after
  the process that ran it ended; opaque to everyone else.
- **Terminal**: completed, failed or cancelled.
- **Late result**: a task's end, as the harness delivers it.
- **Event**: one occurrence (`EventOccurrence`).
- **Producer**: what an event comes from. There are two kinds:
  - a **watched source**, which the harness runs because its
    configuration names it (`EventSource`): an MCP server's event type
    under a subscription, a clock, a file watcher. It has a cursor.
  - an **emitting call**: a tool call, or the task it started, that
    says what happened through the inbox on its context. It has no
    cursor.
- **Origin**: where an event came from, as the harness stamps it: the
  watched source, or the tool, the call and the task that emitted it.
- **Cause**: the call whose action caused an event, when the producer
  knows it.
- **Sink**: what takes events: the harness's **inbox**, or a relay
  (`EventSink`).
- **Cursor**: a source's position after an event, opaque to everyone but
  the source.
- **Gap**: events lost before a cursor, because the source no longer
  reaches back that far, or never issued the cursor.
- **Consent**: who allowed a producer's events to start runs
  ([Who may start runs](#part-iii-delivery)): the user's configuration,
  a person's approval of the call, or a rule of the user's. The harness
  stamps it on the producer's started record; it is never the
  producer's to say.
- **Open**: work or a watched source whose latest record anywhere in
  the session is a started one. It is read over the whole session, not
  the path the person views: work runs whichever branch is viewed. A
  harness resuming tasks takes their calls from the path, which alone
  answers them, but an ended record anywhere in the session closes a
  task, and open work off the path is ended as lost by the resume
  sweep, so the harness and a client agree.
- **Listening**: a session with no run going, attached to a live
  harness, that has something open that may start a run: an open task,
  whose late result may, or an open watched source with consent. Other
  work a call left running with a `Background` record (a process run as
  no task) is open but may not start a run: what it delivers waits for
  a run something else starts ([Every run nobody asked
  for](#part-iii-delivery)).

## Which kind

| | Task | Event |
| --- | --- | --- |
| started by | a call | a watched source the configuration names, or an emitting call |
| names | the call that started it | its origin |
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
| `cancelled` | stopped because it was cancelled | the owner's record of the end, if it left one |

```
working ──► input_required ──► working
   │               │
   └──────┬────────┘
          ▼
 completed | failed | cancelled
```

**Completed versus failed** follows MCP. A tool that returns an error
has *completed*: the call ran, and its result is the error result, the
same `Error: ...` output RFC 0001 gives a call that is not a task. A
completed task whose work returned an error carries that error beside its
error result, so a reader tells failed from completed by the status. The
result is marked as an error result (`Result.IsError`), as MCP's
`isError` marks it, so a reader of the result alone tells it from a
success. Over MCP such a result is served as `isError` with the
`errorResult` mark in `_meta` (RFC 0001) and the consuming side returns
it as a result, not an error, whether it came from a call or a task.
*Failed* is for work that produced no result at all: it panicked, it
was lost with the process that ran it, it expired, or the transport to
its owner failed.

A terminal status never changes. Cancel is cooperative: the task may
still complete or fail if the work ended first.

**What it is about.** A task's message says where the work is now. What the
work *is*, the command that runs, the agent and what it was sent, the owner may
say too, in one line fixed when the task starts, so that a list of work in
progress, a model's or a person's, says more than ids and the tool's name. It is
a property of the handle ([The handle](#the-handle)) and not of the state,
because a remote task's state may take a call over the network to read and this
never does. It is not in the record, which holds the call the task came from with
its arguments: a second copy of part of them would be one a redaction misses. A
reader of the record shows a task by its call, and a harness does so for a task
that does not say. It is the owner's text: at most 200 bytes on one line, with
nothing that does not print, but it may hold quotes, brackets or a harness's own
markers. Whoever shows it beside other things, in a list for a person as in one
for a model, quotes it as it quotes a message.

**TTL.** The TTL is how long after it was created the owner keeps the
task, none where there is no limit. It is there for a client to fetch the
result, so it counts from the end: a running task states none, and an
ended one states the time it ran plus the time it is kept, so that
created plus TTL is its end plus that. `LocalTasks.TTL` and
`mcpserver.TasksOptions.TTL` are the time kept; `mcpserver` keeps an ended
task 10 minutes by default, and one a tool handed back as long, from when
it saw it end. A handle that stopped following its task is kept as long
from then, and states a TTL from then, whatever its status says. Over MCP
`ttlMs` is null while the task runs and is counted from `createdAt`; the
extension lets it change over a task's life.

**Why it was cancelled.** A cancelled task's message says who ended it.
A harness cancels with a reason on the context (`ContextWithCancelReason`),
one of these, which readers match on:

| Reason | Who |
| --- | --- |
| `by the model` | the model, through the harness's cancel tool |
| `by the user` | a person, through a front |
| `aborted` | the user's abort of the run that started it ([The harness's part](#the-harnesss-part), step 5) |
| `session closed` | the harness closing the session |

An owner that keeps
it puts it in the message and in the ended record's reason
(`cancelled: session closed`), so a reader of the record tells a close
from a cancel, and a resumed session does not mistake work the user
stopped for work it should look for. MCP's `tasks/cancel` carries no
reason; a remote owner's message is its own.

### The records

A task leaves two records in the session, beside the call that started
it. They are what a client reads to show the call as still in motion,
and what a resumed session reads to find the work again.

- The **started record** has phase `started`, kind `task`, the task's
  id, when it started, and, once the producer knows it, the `Ref`
  ([Refs](#refs)). A producer that learns its ref after starting writes
  the started record again; a reader takes the latest.
- The **ended record** has phase `ended`, kind `task`, the task's id,
  when it ended, and a reason: the terminal status, and after it what
  ended it (`failed: <error>`, `cancelled: session closed`,
  `cancelled: aborted`, `lost: <what was done>`).

A client MUST show a call whose latest record is a started one as still
in motion, and only an ended record ends it. The record is RFC 0001's
`Background`, which this RFC gives the kinds `task` and `source`
([A source's records](#a-sources-records)) and the members `Ref` and
`Consent`; work of another kind (a process a tool left running without
a task) may write it too.

**Consent.** A task's started record carries the consent its call had
for the task's events to start runs ([Part III](#part-iii-delivery)),
and none when the call had none. The harness decides it before the call
runs and stamps it on every started record it files for the call, a
rewrite for the task's `Ref` included, replacing whatever the producer
wrote there: as with an event's origin, consent is the harness's to
say and never a tool's. A tool that writes a consent into its own
record grants itself nothing. Consent says nothing of the late result,
which may always start a run.

Consent is a snapshot of the call's approval. A rule withdrawn, or a
grant revoked, while the task runs does not withdraw it; the person
withdraws it by cancelling the task. A resumed session holds it as
recorded, a `rule:session` from the session before included.

**What a client shows.** A client SHOULD list what is open, tasks and
watched sources alike, apart from the conversation, where it stays in
view whatever has scrolled: each with its kind, what started it (the
call's tool, the source), when it started, and whether it may start a
run, and its consent, showing those that may not as quieter. A client
MUST NOT show a session that is listening as idle: a run may start with
nobody prompting it. What is open is read from the records, never from
the harness's memory, over the whole session. Whether it is listening
needs a live harness besides: a client reading a session whose harness
is gone shows what was open when the record stopped, never listening.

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
  call ending does not stop the work; `Cancel` does. Copying back only
  the values a harness knows of loses those it does not, a tool's inbox
  among them.
- MUST write the ended record when the work ends.
- SHOULD have the task say what it is about, which the tool put on the
  context with `ContextWithTaskAbout`.

The context the work gets MUST NOT carry what its task is about, with a
`Tasks` or without: a task the work starts, a sub-agent's, would say its
parent's. `RunAsTask` and `RunAsTaskFunc` see to it.

`LocalTasks` does all of them. A harness whose `Start` runs the work on
a context of its own clears only its own values that are scoped to the
call's batch, which it knows. Work says how it is going with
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
type TaskNotifier interface { Changed() <-chan struct{} } // closed when the state changed since obtained
type TaskAbout interface { About() string }               // what the work is, fixed, with no call to anyone
type TaskRef interface { Ref() json.RawMessage }          // the work's ref, fixed; see Refs
```

`Done` is how a harness learns of the end, in every binding. A remote
handle closes it from a push where the binding has one, and from polling
at the owner's interval where it does not.

`TaskAnswerer`, `TaskOutput`, `TaskNotifier`, `TaskAbout` and `TaskRef` are optional properties of a handle. An
owner implements them on the handle itself: a wrapper that adds one
hides the others, so an owner that keeps output says so with a field
(`LocalTasks.KeepOutput`), not a wrapper.

A handle can stop following its task before the task ends: a remote
handle whose connection to the owner closed. `Done` is then closed, but
the task is not over, and its status is not terminal. `State` reports
the last status the handle saw, with an error wrapping
`ErrTaskDetached`: the handle stopped, not the task. A terminal status
never changes; a detached handle never reports one it did not see. The
harness MUST leave such a task's started record open, write no ended
record and deliver no late result, so a resumed session looks for the
task again rather than recording it lost.

### Output while it runs

The work of a task writes what it prints to `TaskWriter(ctx)`. An owner
that keeps it, `LocalTasks` with `KeepOutput`, keeps the last bytes and
implements `TaskOutput`: `Output(since)` returns what is kept from a
byte offset and the offset to read from next, and never blocks.

The output is for reading while the work runs, and no record: what the
work delivers is the task's result, and nothing keeps a history of what it
printed. `LocalTasks` seals the output when the work returns and lets the
bytes go; `Output` then returns none, with the total as next, which by the
contract above says the rest was dropped. A write after that changes
nothing.

A harness that takes tasks SHOULD offer the model one tool that reads a
task's new output by id, keeping the read position per task, and showing
the task's message for a task without `TaskOutput`. One tool serves
every producer, so a producer needs no `output` verb of its own, and a
read sends only what is new.

MCP has no channel for a task's output, so an MCP binding carries it as
a resource: the one MCP has for bytes a client reads in part. An owner
that keeps output (`mcpserver.TasksOptions.KeepOutput`) serves it at a
URI template the server advertises:

```
agenttool://tasks/{taskId}/output{?offset,limit}
```

It serves the tasks it started, and a task a tool handed back that is a
`TaskOutput`, such as another server's: under the id it serves that task
with, read from the task itself with no copy kept, and an error of that
task is an error of the read. So output crosses a chain of
servers and is held only where the work runs.

A read of `...?offset=N&limit=M` returns, as a blob, the bytes from
offset N, at most M of them; an absent limit is no limit. The content's
`_meta` carries three things, namespaced as the binding's other keys
are:

- `io.github.christopherdavenport.agenttool/offset`: the offset of the
  first byte returned. It is later than N when the owner no longer
  keeps the bytes before N, which is how a reader learns that some were
  dropped, as `TaskOutput` says. It is earlier than N when N is past
  the end: the content is then empty and the offset is the size.
- `io.github.christopherdavenport.agenttool/size`: all the bytes the
  owner has written so far, including those it no longer keeps.
- `io.github.christopherdavenport.agenttool/done`: true once the size is
  final, which it is once the task has ended. A handle that only stopped
  following its task has not seen it end.

An offset or limit that is not a non-negative whole number is refused
with -32602 (invalid params). A read once the task has ended is no error
while the owner still has the task: an owner that let the bytes go answers
with an empty content, the offset the size, done. A task the owner does
not have is not found: an unknown id, or one the owner has forgotten. A
server that reads through to the task behind one of its own answers with
an error once that task's owner has forgotten it, though the server still
has its own. The task's id is the only guard on its output: reading it
does not require the client to have declared the tasks extension.

A task whose output is served says so in the `_meta` of its
`tasks/get` result and of its `CreateTaskResult`, under
`io.github.christopherdavenport.agenttool/output`, naming the URI
without its query. A client takes the task's handle as a `TaskOutput`
when that key is there; a task with no output to serve carries no such
key, and reads as a message only, as before. A
handle's `Output(since)` is one such read from `since`: it returns the
bytes with the offset after them, as `TaskOutput` defines.

The shape is MCP's own (a resource, a template, `_meta`), not a new
method. When MCP gains a streaming channel for it (MCP issue #2932),
this moves to that channel.

A2A streams artifact updates, which an A2A handle appends in order.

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

### What the model is told

A model that does not know its work goes on will poll for it, start it
twice, or say it is done when it is not. The first runs of a harness
built on this RFC saw a model wait out of caution and a result lost to
a model that believed it. So:

- The harness SHOULD make sure the immediate result of every task names
  the task's id and says that its result will arrive by itself, so the
  model need not poll. A producer may say so itself; where it does not,
  an MCP server's text for one ("slow_compute is under way"), the
  harness adds it. It is the harness's to say, since only the harness
  knows how its late results arrive, and it MUST NOT say it where it is
  not true ([step 7](#the-harnesss-part)).
- The harness SHOULD tell the model, at the start of each run, what is
  still in motion.
- The descriptions of the harness's task tools SHOULD say that a task's
  result arrives without them, and that they are for looking early,
  waiting when the next step needs the end, and stopping. A harness
  SHOULD NOT offer a producer's own verbs for the same (an `output` or
  `wait` of one tool) beside them: a model given both takes the one it
  knows.

The wording is the harness's, and SHOULD be tuned against how models
behave with it.

### The harness's part

When a call returns a result with a task, the harness:

1. MUST give the model the immediate result as the call's output, and
   MUST NOT record the handle;
2. MUST make sure the started record is there: `Tasks.Start` wrote it
   for a task it started; for a task a tool handed back from elsewhere,
   a remote server's, the harness writes it on seeing the handle. Either
   way the harness stamps the call's consent on it, decided before the
   call ran ([The records](#the-records));
3. MUST wait on `Done`, read `State`, write the ended record and deliver
   the late result: the whole result, its parts and not only its text,
   or the failure, or the cancellation, as an input that names the call
   ([Part III](#part-iii-delivery)); the one exception is a detached
   handle, above;
4. SHOULD offer the model a way to wait for a task, cancel it, and read
   its output, one set of tools for every producer, cancelling with the
   reason that the model asked;
5. on an abort of the run by the user, SHOULD cancel the tasks that run
   started, with the reason `aborted`: a person who stops the run means
   what it set going too. It delivers their ends to the next run, and
   starts none for them, which would undo the abort. A harness MAY keep
   them running instead where the user asked for that, and then says so.
   An abort is the user's: a call to abort the run, or the context the
   run was started under cancelled while the run is still going. That
   context cancelled after the run ended, a host tearing down, is not an
   abort, and the tasks end with the close's reason instead;
6. on closing, MUST cancel the tasks it owns, which end with its
   process, with the reason that the session closed, and deliver no late
   result for them, since no run will take it; it leaves the rest
   running, with their started records open, for a resumed session to
   find;
7. when the harness's life is one run, a one-shot prompt that exits when
   its run ends, SHOULD keep the session open while the tasks that run
   started are in motion, up to its own time limit, and let each late
   result continue the run, before it closes. Closing as soon as the
   run ends cancels them and drops their results, and a model told that
   its result will arrive by itself, and that ends its turn, loses it.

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
call's tool: `ResumeTaskOf(ctx, tool, started)`. The harness keeps
the record's consent for the call, so the resumed task's events start
runs as they did before, and its started record, written again, is
stamped with it. The harness MUST NOT give a resumed task consent its
record does not carry.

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
the job's id. It gives it as it starts the task, with
`ContextWithTaskRef`, or, when it learns it only later, with
`SetTaskRef`, which writes the started record again; a reader takes the
latest. Only the producer reads it.

A task's handle has the ref given at its start (`TaskRef`), over MCP too,
so that a harness that files the started record of another owner's task
puts it there. On resume the harness hands the record to the tool as
always, and over MCP the ref goes back to the server with the `tasks/get`
that looks for the task. The server that ran the work may be gone, killed
with the harness it ran in; the one in its place finds no such task, ends
what the ref names, and says so in its error, still -32602.

A ref that comes back is not trusted. A record may be written or changed by
others, and what tells a process group from a later one can be read of any
process, so a producer that ends work by its ref puts something in it that
cannot, and that the work itself shows: a random mark in the environment of the
process, say. Work without it is let run on, and the answer says so.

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
  is the position after the last event lost, and MAY be empty: a source
  that tells the gap before the events after it (a poll whose answer
  carries both) passes no cursor, which those events carry instead, so
  the harness never keeps a position past an event not yet handed over. A reader that needs the
  lost events reads the state some other way, usually through a tool.
- **A position is kept even with no event.** A source that learns its
  position with nothing to deliver (a poll that found nothing) says it
  to a sink that takes it (`EventPositioner`, optional), and the harness
  keeps it as it keeps a taken event's cursor. Otherwise a watch resumed
  after a restart starts from a later "now", and what happened between
  is lost without a gap to say so. The harness never keeps a position
  past an event it handed over and no run has taken ([A source's
  records](#a-sources-records), step 4).
- **A watched source's lifetime is the harness's.** It runs while its
  context does.

### A source's records

A watched source is declared in the session as a task is, with the same
`Background` record of kind `source`, written by the harness, which
runs the source. No call started it, so the records are the session's,
beside no call.

- The **started record** has phase `started`, kind `source`, the
  source's **id**, what it is (`Source`: the name a reader is shown,
  the MCP server and event type with its arguments, say), when the
  watch started, and its consent: the user's configuration when that
  is what names the source, and none for a source a project's
  configuration names. The id is stable for the same source across
  restarts and derived from its configuration, canonicalised (an MCP
  source's server, event type and arguments however spelt), but MUST
  NOT carry the configuration's values verbatim: it reaches every
  event's trigger and what the model reads, and arguments may hold what
  the user would not show either. A hash of the canonical form does.
  `Source` is what the user is shown, and says no more than the user's
  configuration chose to.
- The **ended record** has phase `ended`, kind `source`, the id, when
  the watch stopped, and a reason: `stopped` (the configuration dropped
  it), `session closed`, `ended` for a source whose watch returned
  saying it has no more, `failed: <error>` for a source the harness gave
  up on (an error it will not retry, or retries it bounds), and `lost:
  the session restarted` for one a resumed session finds open. A watch
  that fails and is retried stays open; a harness that retries forever
  never says `failed`, and a dead source reads as listening.

The harness:

1. MUST write a source's started record before it delivers the source's
   first event, and once per watch: a watch that stops and is resumed
   from its cursor within the harness's life, a server restarted, is
   the same watch;
2. MUST write the ended record when the watch stops for good, by any
   path, the session's close included;
3. on resuming a session, MUST end each source record it finds open
   anywhere in the session as `lost: the session restarted`, in one
   sweep, before it watches any source, then write a fresh started
   record for each source its configuration names now. A source the
   configuration no longer names stays ended, and one it newly names is
   started, so the record says what the session listens to from here,
   and what it listened to before. A record that was open on a branch
   the person left is the session's and is ended too;
4. MUST NOT save a source's cursor past an event no run has taken: an
   event handed over and not taken when the process ends is delivered
   again by the resumed watch. A cursor is saved only once the run that
   took the event has recorded it as input, and a position (a gap's, or
   one told with no event) never replaces the cursor of an event handed
   over after it. Deduplication by id within a process's life is not
   enough across a restart, where only the last event of a batch may
   carry a cursor: the harness SHOULD seed what it has seen from the
   record, the ids of the source's inputs already recorded, so a batch
   replayed after a restart is not handled twice. A harness that keeps
   what it handed over durably (as a late result is, [The
   record](#part-iii-delivery)) MAY save the cursor on hand-over
   instead.

An emitting call writes no record of its own, and so its own inbox's
events MUST NOT start a run: they join the run in flight, or wait for
the next run something else starts. Only a task's or a watched
source's events may start runs, since only those producers are
declared. A call's inbox lives while the call runs, and a task's while
the task does, so the call's row and the task's started record already
say each is there.

### Emitting from a tool

A harness that takes events from tools puts its inbox on the call's
context (`ContextWithEvents`). A tool finds it with `EventsFrom`, and
says what happened through `Emit`. A tool without an inbox says
nothing; that is not an error.

The harness MUST bind the inbox to the tool and the call, and stamp
each event with that origin: an event's origin is the harness's to
say, and not the tool's to claim. An event emitted by a task's work, a
watch's, names that task as well: the inbox reads it from the context
(`TaskIDFrom`), where `Tasks.Start` carries it. Two watches by one tool
are then two emitting calls: each is deduplicated, bounded and
attributed apart, the model reads which watch an event is from, and
cancelling one stops only its events, since a task's events end with
the task.

`Emit` on a tool's inbox MUST return without waiting for the event to
be delivered, and fails only for a malformed event (no id, no name). A
tool that emits usually runs inside the run that would take the event,
and a run cannot take a follow-up while its tool waits, so waiting
deadlocks. A full inbox drops; it never refuses a tool, which has no
cursor to resume from and nobody to retry.

A tool that needs every event delivered emits into a `LocalEvents`,
which never blocks and keeps a bounded record, and the harness watches
that: the record is then the buffer, and its gap the only loss.

### Tracing an event

Every event a harness delivers MUST be traceable to where it came from:
its origin, the watched source or the tool, call and task that emitted
it, is recorded with it and shown to the model with it. An event whose
origin the harness cannot say is not delivered.

An event MAY also carry its **cause**, the call whose action caused it
(`EventOccurrence.Cause`), when the producer knows it. A producer that
sits behind the harness's own effects SHOULD set it: a file watcher fed
by the workspace knows which call wrote the file, because the call is on
the context the write was made under. The origin says who reported the
event; the cause says whose action it reports.

### The harness's part

For each producer, the harness:

1. for a watched source, MUST keep the last cursor it took and resume
   from it;
2. MUST deduplicate by event id within the producer: a watched source,
   or an emitting call or task;
3. MUST deliver each event as outside input, framed as untrusted data
   and named by its origin and type, never as a call's result
   ([Part III](#part-iii-delivery));
4. MUST bound what waits for the agent, per producer, counting what it
   has handed over and the agent has not taken, not only what it holds:
   when full it drops the oldest and says how many in the next
   delivery, or, for a watched source that replays, refuses the event so
   the watch resumes from the last cursor taken;
5. SHOULD hold an event whose cause is a call the agent made while it
   handled an event of the same producer, and deliver it only with a run
   something else starts. A call is made while handling an event when
   it is made in the run that took the event, from the turn that took
   it until that run ends. That stops a loop, where handling an event
   causes the same event (a formatter run on a file change changes the
   file). The guard is only as good as the trace: an event whose cause
   is unknown is not held, which is why producers behind the harness's
   own effects set it. A rate limit only slows such a loop, and
   deduplication by content both misses a loop whose output differs and
   drops a real event that repeats one;
6. MUST tell the user of a gap;
7. after the user aborts a run an event started, SHOULD let that
   producer start no run until one a person starts has run: the person
   who stopped the run means the work it was doing, and the next event
   would undo the abort. Its events wait as follow-ups.

## Part III: Delivery

Both kinds reach a session as input it did not ask for at that moment.

**Provenance.** A harness MUST NOT record or present a late result or
an event as the person's input. A late result MUST name the call it
belongs to; an event MUST name its origin. agentturn #244 and #289 were
each a breach of this.

**Trust.** A late result carries what the work produced: text a program
printed, a page a sub-agent read. A harness MUST frame it as data, as it
frames an event's payload, and MUST label it untrusted, with every
label the call's output would have carried besides (RFC 0001, flow). A
late result is never more trusted for arriving later.

**Timing.**

- A late result is the agent's own work. It SHOULD join a run in flight
  before that run's next model call, as a steer would, and start a run
  when the agent is idle.
- An event is outside input. It SHOULD NOT steer a run: it waits as a
  follow-up, taken when the run would otherwise end.

A harness MAY differ, a daemon that batches its inputs for one, where it
has reason to; the provenance rule holds whatever the timing.

**Who may start runs.** An event MAY start a run only when one of these
consented to it:

- the user's own configuration, for a watched source it names; or
- the approval of the call that emitted it: an event from a task whose
  call the user, or a policy rule of the user's, allowed. A watch the
  user let run ("tell me each time a review comment lands") is consent
  to be told.

An approval is the user's when a person gave it or a rule of the
user's own allowed the call. A permission mode that allows every call
unasked is the user's choice, but not an approval of the call; whether
it is consent is open. Consent is the call's, kept with it: on a
resumed session it holds as recorded, and is not asked again.

**Consent is declared.** A harness MUST stamp consent on the producer's
started record ([The records](#the-records), [A source's
records](#a-sources-records)) before the producer's first event can
start a run. The consent it acts on for a producer MUST be the consent
of the latest started record it wrote for that producer, and none when
it wrote none: a harness with no record to write (no recorder) starts
no run for any producer. The consent says who gave it: `config` for the
user's configuration, `person` for a person's approval of the call, and
`rule:` with the rule's source for a rule of the user's; a harness
refuses any other value. A record with no consent is a producer whose
events wait for a run something else starts.

**Every run nobody asked for is declared.** A harness MUST NOT start a
run on input no person gave unless the input comes from a producer with
an open started record: a task's late result (its task's record), or an
event of a task or a watched source whose record carries consent. A
path that hands a session late input any other way (a host's own
delivery, a sub-agent run detached without a task) either becomes a
task, so its record is written, or queues its input for the next run
something else starts. A served front's caller is a principal and not a
producer ([Summary](#summary)); its input is a person's.

**The context of a run an event starts.** It carries the values the
harness gave the producer when it set it going (the watch's context for
a source, the call's for a task's work), never those of whatever run
happened to come before, nor none at all.

No producer can grant itself the right: not a tool for its inbox, not a
project's MCP server for its events, and not a call the harness ran
without an approval that covered it. This is RFC 0001's rule for
questions in another place: what a tool may do to the session is what
the harness put on its context. Every other event MUST feed a run in
flight or wait, within its bound, for the next run, and is handed to
that run's first turn. A late result MAY always start a run: its call
started it.

**The record.** (Proposed for 0.7, not yet implemented; 0.6 required
the input alone and forbade a second output of the call.) A late result
is the call's response, and what the model is sent may be something
else: most providers take one output for a call, in the call's turn,
so a harness sends the late result as an input. A harness MUST record
both, and which is which:

- **What happened**: the immediate result as the call's output, marked
  as one whose work goes on and naming the task; and the late result
  as the call's late output, naming its call, its task and how the
  task ended, holding what the task returned with no framing of the
  harness's. A tool or a host MUST hand the harness the result so:
  how the work ended is the task's state, not prose in its result.
- **What was sent**: where the late output reached the model as
  anything but itself, the items sent in its place, recorded as a
  presentation of the late output and not as a part of the
  conversation in their own right.

The request a harness makes holds the late output as what it is. The
layer that knows the provider, its adapter, sends it on unchanged
where the provider lets a call stay open across turns and takes its
output later, and otherwise sends an input in its place and tells the
harness what it sent, which the harness records. The frame of that
input is the harness's to give, since framing untrusted work as data
is its duty ([Trust](#part-iii-delivery)): it offers the frame with
the request, and an adapter with nothing offered uses the one the
model library provides for every adapter. A harness hands an adapter
its earlier presentations back with each later request, so a result
once presented reads the same in every request after. A session that
moves to another provider is presented again by the new adapter where
it takes things otherwise; the earlier presentation stays in the
record.

A harness MUST record the late output before the delivery returns, so
a delivery made while the session waits, on an approval for one, is
not lost if the process ends there, and a presentation with the
response to the first request it was made for. An event is recorded the same way: what happened is the
occurrence itself, structured, with its origin and its cause when it
has one, and the frame the model read is a presentation of it. The
occurrence is recorded in the members MCP Events gives it (id, name,
timestamp, data, cursor: [The event](#the-event)), whole, where the
frame may cut the payload; a gap or a count of events dropped is
recorded as what it is and not only as a line of the next frame.

How a session format encodes these is the format's. In agentsession's
(informative, format 0.26): the immediate output carries `interim`; the
late output is a `function_call_output` on the path carrying `late`,
and a `presentation` entry names it and holds the input sent in its
place. An event is an item of the extension type `agenttool:event`
holding the occurrence, and a dropped count or a gap one of type
`agenttool:event_gap`. The request holds that item, with the frame
offered beside it; the adapter sends the frame in the item's place and
reports the presentation, which the record holds.
The late output's source is the call's callee trigger, kind
`callee`, ref the call's id, the task's id beside it; a remote task's
call also has a `peer` link naming the owner and the task, which the
input names with `from_link` (format 0.14); a local task has none, and
the trigger alone ties the input to its call. An event's input has the
trigger of its producer: for an emitting call, the tool as source, the
call as ref, and the task and the cause beside it; for a watched
source, the source, its event's id as ref, its type, and beside them
the id of the source's started record (`source_id`). Every event's
input thus names what declared its producer: the task's started record,
by its call and task; the source's, by its id; or, for a call's own
inbox, the call, which was running. A reader that finds an event under
a `source-event` trigger whose source was not open at that point, or a
run started by an event whose producer's record carried no consent, has
found a harness that broke [Tracing an event](#tracing-an-event). An
event recorded before this draft, under the earlier `mcp-event`
trigger, names no record and is not held to it.

## Part IV: Bindings

### Go

| Contract | Go |
| --- | --- |
| task handle | `Task`; optional `TaskAnswerer`, `TaskOutput`, `TaskNotifier`, `TaskAbout`, `TaskRef` |
| what a task is about | `ContextWithTaskAbout`, by a tool as it starts one; `AboutOf` |
| a snapshot | `TaskState`, `TaskStatus` |
| harness consent to tasks | `Tasks` on the context: `ContextWithTasks`, `TasksFrom` |
| a tool becoming a task | `RunAsTask`, `RunAsTaskFunc`; `Result.Task` |
| work's message, ref, output | `SetTaskMessage`, `SetTaskRef`, `TaskWriter` |
| the task the work runs under | `TaskIDFrom` |
| why a task was cancelled | `ContextWithCancelReason` |
| the records | `Background` (`Ref` and `Consent` on a started record, `Source` on a source's), `BackgroundKindTask`, `BackgroundKindSource` |
| consent | `Background.Consent`, `ConsentConfig`, `ConsentPerson`, `ConsentRule`, `ValidConsent`; stamped by the harness's recorder on the records it files, never read from a tool's context |
| a source's records | `SourceStart`, `SourceEnd`, written through the session's recorder, beside no call |
| finding a task again | `TaskResumer` (`ResumeTask(ctx, started Background)`), `IsTaskResumer`, `ResumeTaskOf`, `WithTaskResumer`; `Wrap` and `Follow` forward it |
| in-process task owner | `LocalTasks` (`Start`, `Get`, `Forget`, `AskThroughTask`, `KeepOutput`, `TTL`) |
| lost, unreachable | `ErrTaskLost`, `ErrTaskDetached` |
| an event, its cause, its record | `EventOccurrence` (`Cause`, `Record`) |
| a watched source, a sink | `EventSource`, `EventSink`; optional `EventPositioner` |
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
| a record | RFC 0001's `RecordMetaKey` in the `_meta` of the `CreateTaskResult`, of the completed task's `result`, and, for a cancelled task, which has no result, of the `tasks/get` result; taken only for a namespace the host asked that server for, as a call's is |
| what a task is about | `_meta["io.github.christopherdavenport.agenttool/about"]` of the `CreateTaskResult` and of a `tasks/get` result |
| a task's ref | `_meta["io.github.christopherdavenport.agenttool/ref"]` of the same two results, and of the `tasks/get` request that looks for the task on resume |
| `Done` | `notifications/tasks` on `subscriptions/listen`, else polling `tasks/get` at `pollIntervalMs` |
| completed / failed | `result` / `error`, with the same rule |
| `TaskResumer` | `tasks/get` with the started record's id |
| `ErrTaskLost` | `tasks/get` answers -32602 |
| refusal to a client without the extension | -32021, with `data.requiredCapabilities` naming the extension |
| `Mcp-Name` | the `taskId` on `tasks/get`, `tasks/update` and `tasks/cancel`; a server refuses a mismatch with -32020 |
| `TaskOutput` | a resource template, `agenttool://tasks/{taskId}/output{?offset,limit}`, for an owner that keeps output; see [Output while it runs](#output-while-it-runs) |

Events:

| Contract | MCP 2026-07-28 |
| --- | --- |
| a source | one event type under one subscription: `name` and `arguments` |
| `EventOccurrence` | `{eventId, name, timestamp, data, cursor}`; its record under `RecordMetaKey` in the event's `_meta`, taken as a call's is |
| `Watch(from)` | `events/poll` from `cursor` (mcpclient's `EventLoop`), or `events/stream`, or a webhook subscription |
| `Gap` | `truncated: true` |
| deduplication | by `eventId` within the subscription |
| a server's emitted events | mcpserver's `Events` with an emit buffer, served from what tools emit |

**mcpclient** `WithTasks` declares the extension on requests of
2026-07-28 and later, never at `initialize`, so over an older protocol a
call is answered when its work ends; it turns a
`CreateTaskResult` into a `Result` whose `Task` is a remote handle
(polling `tasks/get`, `tasks/cancel`, `tasks/update`), sets `Mcp-Name`
through `TaskHeaders`, and makes the remote's tools resume tasks
(`Remote.ResumeTask`). For events it polls and takes webhooks
(`EventLoop`, `NewWebhookReceiver`), and `Remote.EventSource(loop)`
wraps one subscription as an `EventSource`, whose `Watch` polls from
the cursor the harness gives it, the last event of each poll carrying
the poll's cursor. `SourceID(server, name, arguments)` is its records'
id: the server and the event type, and a hash of the canonical
arguments. A harness runs it as
any other source, through the same inbox, records and consent as a
tool's events; it keeps no MCP-only path.

**mcpserver** `AddTasks`, for a request of 2026-07-28 or later whose
client declared the extension in it,
puts a `LocalTasks` (with `AskThroughTask`) on each call's context,
answers a call whose tool handed back a task with `CreateTaskResult`,
serves `tasks/get`, `tasks/update` and `tasks/cancel` from it, checks
`Mcp-Name`, and advertises the extension to `server/discover`.
`MissingTasksCapability` is
the -32021 a tool that must run as a task returns to a client without
the extension. The tasks live in the server's process; with
`TasksOptions.FindTask` a host whose tasks live elsewhere finds one the
server does not serve, after a restart say, and a handed-back task is then
served under its own id.

The binding passes every check of the official MCP conformance suite's
ten `tasks-*` server scenarios for 2026-07-28 (44 of 44, suite
`modelcontextprotocol/conformance`, served by
`mcpserver/examples/tasks-conformance`). It works on go-sdk v1.8.0,
which has no Tasks support, at these costs:

- the server side is receiving middleware on `tools/call`, returning a
  result type of its own, and custom methods;
- the SDK client decodes a `resultType: "task"` reply as an empty,
  successful `CallToolResult` and loses the task, so the client rewrites
  that reply before the SDK reads it: over Streamable HTTP in the HTTP
  client, leaving the SDK's connection as it is, else around the
  connection;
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

## Conformance

**A tool** that hands back tasks MUST do so only under a `Tasks` on its
context, and MUST give the immediate result the model can act on. One
that resumes tasks declares it (`IsTaskResumer`). One that emits events
MUST emit only through the inbox on its context.

**A task owner** (`Tasks.Start`, `LocalTasks`, a binding's handle) MUST
write the started record before the work runs and the ended record when
it ends, MUST give the work the call's context values, MUST NOT report
a terminal status it did not see, and MUST keep a terminal status once
reported.

**A harness** that takes tasks MUST meet Part I's "The harness's part"
and "Replay and resume", and Part III. One that takes events MUST meet
Part II's "A source's records", "Tracing an event" and "The harness's
part", and Part III.

**A client** that shows a session MUST NOT show it as idle while it is
listening, reads what is open from the records alone over the whole
session, and says listening only while attached to a live harness
([The records](#the-records), What a client shows).

**A session format** SHOULD check that every input under a
`source-event` trigger names a source open at that point, and that
every run an event started is one its producer's record consented to.
No checker does yet; agentsession's is where one belongs.

**A binding** MUST map the statuses and the completed-versus-failed
rule without reinterpreting them. The MCP binding's test is the official
MCP conformance suite's `tasks-*` scenarios for the protocol revision it
speaks.

## Amendments to RFC 0001

- **A result may carry a task.** RFC 0001's [result](0001-tool-contract.md#a-result)
  gains a task: the handle of work the call started that goes on after
  it, under the consent of [Starting a task](#starting-a-task). The
  result's output is then the immediate result. A binding carries it in
  a member of its own and never in details, which may be recorded.
- **The `Background` record.** RFC 0001's records gain the record of
  work a call started that goes on after it returns, with the phases,
  kinds and members of [The records](#the-records).
- **The task-resumer property.** RFC 0001's properties gain
  `TaskResumer`, whether a tool finds its tasks again from their started
  records; a wrapper forwards it, as it forwards every property.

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
  agenttool's `Background` record, which this generalises.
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
- **Causes through a shell.** A file a command run by the shell writes
  is written by that call, but a watcher outside the workspace's own
  writes (inotify on the directory) cannot tell which call it was. The
  workspace could stamp what it runs; until it does, such an event's
  cause is unknown and the loop guard does not hold it.
- **The remote crash window.** A remote task's started record is written
  when the handle comes back; a crash between the server creating it and
  the client recording it leaves a call with no output and no record,
  ambiguous under RFC 0001, while the server's task runs on.
- **A permission mode as consent.** Whether a mode that allows every call
  unasked (bypass) lets an approved call's events start runs.
- **Which to drop.** A full inbox drops the oldest; a source whose
  latest state is what matters (a CI status) would drop the newest but
  one. Whether a source can say so is open.
- **TTL.** `LocalTasks` states a TTL from a task's end and keeps tasks
  until `Forget`; a server needs expiry, and `LocalEvents` bounds by count
  alone, where MCP's emit buffer also bounds by age.
- **The client scenarios.** The client half has not been run against
  the conformance suite's client scenarios.
- **A remote executor's consent.** A task a remote executor runs is
  recorded by the session's harness, which stamps consent; whether the
  executor may hold work that starts runs on its own side is open.
- **Fronts.** A served front's caller is treated as a person. Whether a
  front should declare a long-lived caller (a peer that will call back)
  as a source is open.
- **Branches.** Open is read over the whole session; whether a client
  should mark work started on a branch other than the viewed one is
  open.
- **Dropping queued events.** A person who drops the queue drops the
  events in it, and no run took them, so their cursor was never saved: a
  restart delivers them again. Whether a drop should instead count as
  taken, and save the cursor, is open.
- **What an adapter sends.** A presentation records what the harness
  sent. What a provider's adapter, or a program that makes the model
  call for the harness, made of it is recorded only as far as that
  layer says; how it says it is open (agentsession RFC 0001, Open
  questions).

## Changes proposed for 0.7

The last four below, on a task's output, its TTL and what it is about, are
implemented. The
others are not yet. The Status line moves when all of them are.

- Delivery, the record: a late result is recorded as the call's late
  output, and the form the model was sent, where it differs, as a
  presentation of it. 0.6 recorded the sent input alone, so the record
  said what the model read and not what the call returned, and a
  reader recovered the result by parsing the harness's frame. A
  provider that takes a late output can now be sent the output itself,
  and a session that changes provider keeps both presentations.
- The immediate result is recorded as one whose work goes on, and
  names its task.
- A late result is handed to the harness unframed, with how the work
  ended in the task's state.
- An event is recorded as its occurrence, in MCP Events' members, and
  its frame as a presentation of it; dropped events and gaps are
  recorded as such. The request holds the item, with the frame offered
  beside it (`openresponses.WithOffers`); the adapter sends the frame
  in its place and reports the presentation, which the record holds.
  `EventItem`, `EventOf`, `EventGap`, `EventGapItem` and `EventGapOf`
  are the item types.
- A task's output is read while it runs and let go when it ends. 0.6 kept
  it for as long as the task. What is delivered is the result.
- The output of a task a tool handed back, another server's among them, is
  read through to it, with no copy. 0.6 served only the output of the
  server's own tasks.
- A TTL counts from the task's end: none stated while it runs, and then
  the time it ran plus the time kept. 0.6 counted it from the task's
  creation, so a task that ran longer than its TTL was forgotten as it
  ended. `mcpserver` keeps an ended task 10 minutes by default, was an
  hour.
- A task may say what it is about, beside where it is: `TaskAbout` on the
  handle, a key in `_meta` over MCP. A list of tasks had the tool's name, the
  ids and the message.
- A task's handle has its ref: `TaskRef`, given with `ContextWithTaskRef`,
  and a key in `_meta` over MCP, both ways. The record of a task on another
  owner's server had none, so a session resumed after its harness was killed
  could not have the work ended.

## Changes since 0.5

Draft 0.6 is the MCP binding of `TaskOutput`, which 0.5 left out:

- The output of a task whose owner keeps it crosses MCP as a resource:
  a template, `agenttool://tasks/{taskId}/output{?offset,limit}`, read
  from an offset, with the bytes written so far and whether they are
  final in the content's `_meta`. A task's `_meta` names the URI when
  its output is kept. See [Output while it runs](#output-while-it-runs).
- `mcpserver.TasksOptions.KeepOutput` keeps and serves it;
  `mcpserver.AddBlobTemplate` is the general helper behind it, for a
  blob that grows and is read from an offset, not only a task's.
- `mcpclient` takes a handle on such a task as a `TaskOutput`; a task
  whose owner keeps no output is unchanged.
- The text that said MCP had no channel for output is replaced. MCP's
  streaming channel, if it gains one (MCP issue #2932), is where this
  moves.

## Changes since 0.4

From the first runs of a dax built on 0.4 against a real model
(agentstudies `round12/tasks-events/field-notes.md`, 2026-12-07):

- New, "What the model is told": the harness makes sure every task's
  immediate result names the task and says its result arrives by
  itself, an MCP server's included, which said neither; and offers no
  producer's own verbs beside its task tools, which the model chose
  over them.
- The harness's part, step 7, new: a one-shot harness keeps the session
  open for the tasks its run started. A run lost a result to a prompt
  that exited when its run ended.
- An abort is defined: the user's, during the run; a host cancelling the
  context after the run ended is a close. The runs recorded such a close
  as an abort.
- The cancel reasons are named.
- Trust: a late result is untrusted, with every label its call's output
  would have carried besides.
- Consent: what an approval is, that consent holds across a resume, and
  the open question of a permission mode.
- The loop guard's "while handling" is the run that took the event.
- An event's record is described (informative).

From making the record say what may start a run (2026-12-08). dax kept
an approved call's consent in memory, so a resumed task's events lost
it, ran MCP events on a path of their own that wrote no record of the
subscription, and its client drew a session as idle while a task or a
subscription could start the next run:

- Consent is declared: stamped by the harness on the started record
  (`Consent`), replacing what a producer wrote, read back on resume, and
  none when no record was written. A snapshot of the approval.
- A watched source has records: `Background` of kind `source`, the
  session's, started before its first event, ended by any path (with the
  reasons named, `ended` and a bounded `failed` among them), ended as
  lost in one sweep over the whole session before any watch on resume.
  Its id hashes its configuration.
- Only a task's or a source's events may start runs; a call's own inbox
  writes no record and starts none. Every run nobody asked for comes
  from a declared producer; a front's caller is a person.
- A source's cursor is not saved past an event no run took, nor before
  the run has recorded it; a position it tells with no event
  (`EventPositioner`) is kept, and a gap carries none; seen ids are
  seeded from the record, so a resume neither skips nor repeats.
- After an abort, an event's producer starts no run until a person's
  has run. A run an event starts carries its producer's context values.
- An event from a watched source names its source's record
  (`source_id`); the tracing rule applies to `source-event` inputs, not
  older ones.
- Listening: what a client shows of what is open, read over the whole
  session, with its consent; a session that may start a run by itself
  is not idle, and one whose harness is gone is not listening.
- MCP: `Remote.EventSource` and `SourceID`, so an MCP subscription is a
  source like any other, through the same inbox and records.
- A session format's checker for the tracing rule (none exists yet); new
  open questions. Open tasks: an ended record anywhere closes one.

From a review of that edit (2026-12-08): a tool could grant itself
consent through the context, a harness with no recorder acted on
consent no record carried, a call's own inbox could start a run, several
paths started runs with no declared producer, and the harness and the
client read "open" over different scopes.

## Changes since 0.3

From a review of the text, and from porting dax's background sub-agents
onto 0.3 (agentstudies `round12/tasks-events/notes-adopt-a.md`):

- Conventions: BCP 14 key words; a Conformance section gathers the
  requirements by party; "The harness's part" lists say MUST and SHOULD.
- Amendments to RFC 0001 are stated: a result may carry a task, the
  `Background` record (defined here, in The records), the task-resumer
  property.
- A detached handle closes `Done` but keeps the last, non-terminal,
  status it saw, so a terminal status still never changes; the harness
  writes no ended record and delivers nothing for it.
- Two producers of events are named apart, watched sources and emitting
  calls, and the harness's rules say which applies to which.
- Every delivered event MUST be traceable to its origin, which the
  harness stamps; an event MAY carry its cause
  (`EventOccurrence.Cause`), and the loop guard keys on it.
- An abort SHOULD cancel the tasks the run started (as dax does); a
  harness MAY keep them where the user asked.
- An event from a task whose call was approved MAY start runs: the
  approval is the consent. No producer grants itself the right.
- A late result MUST be framed as data and labelled with the trust its
  call's output would have had: the port lost dax's framing.
- Part III's record says what is recorded; agentsession's encoding is
  informative.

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
