# RFC 0002: Tasks

Status: draft 0.1 (proof of concept)
Author: Christopher Davenport
Discussion: the pull request that adds this file. It extends RFC 0001,
the tool contract; the Go module at the root is the reference binding.

## Summary

A **task** is a call whose work goes on after the call returns. The tool
answers at once with a result the model reads now and a **handle**; the
work runs on; when it ends, the handle says so and carries the call's
real result. The harness, not the tool, owns waiting for the end,
delivering the result to the model, recording it, cancelling it and,
where the work outlives the process, finding it again after a restart.

The lifecycle is MCP's Tasks extension (`io.modelcontextprotocol/tasks`,
SEP-2663, protocol revision 2026-07-28): the same five statuses, the same
rule for what is completed and what is failed, the same questions and
answers. The contract does not depend on MCP: an in-process tool, an MCP
server's tool and an A2A peer are three producers of the same handle.

## Motivation

Every host that runs long work has built its own way to say "started,
the result comes later". dax has three: the `background` tool's
processes, sub-agents started with `background: true`, and the
`Background` record (v0.0.34) that tells a client the work is still in
motion. Each carries its own id, its own end, its own delivery to the
session and its own cleanup on resume, and none of it is reachable by a
tool outside dax, or by a remote server whose tool is slow.

MCP has since specified the same thing on the wire, and A2A has had it
from the start. A contract here lets one harness take a task from any of
them, and lets a tool written once be a task under a harness that takes
tasks and a plain call under one that does not.

## Goals

- **One handle.** A harness waits on, reads, cancels and answers a task
  the same way whoever runs it.
- **The tool decides, the harness agrees.** A tool hands back a task
  only to a harness that said it takes them, as MCP requires; under any
  other harness the same tool runs its work in the call.
- **The harness never polls.** The handle signals its end. How the end
  is learned (a callback in process, a notification or polling over a
  wire) is the binding's.
- **Survive restarts where the work does.** A task whose owner outlives
  the harness's process can be found again by its id.
- **MCP-compatible by construction.** Statuses, fields and error rules
  are MCP's, so the MCP binding translates and never reinterprets.

## Non-goals

- How the late result reaches the model. That is the harness's: agentturn
  and dax decide whether it joins a run or starts one, and how it is
  framed. This RFC says only that it is the result of the call named.
- Durable storage of tasks. `LocalTasks` keeps tasks in memory; a server
  that must keep them across restarts brings its own store.
- Progress streams. MCP forbids progress notifications on a task; a task
  says how it is going in its message, and a tool that streams output
  keeps it somewhere the model can read (RFC 0001's kept outputs).

## Terminology

- **Task**: work a call started that goes on after the call returned.
- **Handle**: the value the harness holds for a task ([`Task`]).
- **Immediate result**: what the model reads when the call returns,
  MCP's `io.modelcontextprotocol/model-immediate-response`.
- **Owner**: whoever runs the work: this process (`LocalTasks`), an MCP
  server, an A2A peer.
- **Terminal**: completed, failed or cancelled.

## The task

A task has an id, a status, an optional message, the times it was
created and last updated, a TTL, and, by status, a result, an error or
questions.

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
has *completed*: the call ran and its result is the error result, the
same `Error: ...` output RFC 0001 gives a call that is not a task.
*Failed* is for work that produced no result at all: it panicked, it
was lost with the process that ran it, it expired, or the transport to
its owner failed. A harness shows the two differently; the model sees a
completed error as the tool's answer and a failure as the harness's.

A terminal status never changes. Cancel is cooperative: the task may
still complete or fail if the work ended first.

## Starting a task

A harness that takes tasks puts a `Tasks` on the call's context. Its
presence is the harness's consent; a tool MUST NOT hand back a task
without it, because a harness that does not know tasks would take the
immediate result as the call's whole answer.

A tool decides per call. `RunAsTask(ctx, immediate, fn)` runs `fn` as a
task when the context carries `Tasks` and returns `immediate` with the
handle in `Result.Task`; otherwise it runs `fn` in the call and returns
its result. A tool chooses on its arguments (the model asked for the
background), on what it knows (a build is slow), or always.

The work's context is detached from the call's: the call ending does
not stop it, the call's values (the recorder, the call id, the
elicitor) still reach it, and `Cancel` stops it. Work says how it is
going with `SetTaskMessage`.

## The handle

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
handle closes it from a push where the binding has one and from polling
where it does not, at the owner's poll interval; the harness never sees
the difference. `State` is for showing a task and for reading its end.

## Questions

Work under a task asks as any tool asks, through the elicitor on its
context (RFC 0001, Questions). Where the asker is in this process, a
harness running its own tools, the question goes to the call's
elicitor as it would have. Where the asker reads the task from outside,
a server serving tasks over MCP, `LocalTasks.AskThroughTask` turns the
question into the task's state: the status is `input_required`, the
question sits under a fresh key, and `Answer` with that key resumes the
work. This is MCP's `inputRequests` and `tasks/update`.

## The harness's part

When a call returns a result with a task, the harness:

1. gives the model the immediate result as the call's output;
2. records the task beside the call: RFC 0001's `Background` record,
   started with kind `task` and the task's id, and ended with the
   terminal status as its reason;
3. waits on `Done`, then reads `State` and delivers the result (or the
   failure, or the cancellation) as the late result of that call;
4. offers the model a way to cancel and to wait, which are `Cancel` and
   `Done`;
5. on closing a session with tasks still running, keeps their ids; on
   resuming it, asks each tool that is a `TaskResumer` for its handle
   again, and records every other task as failed with `ErrTaskLost`.

## Bindings

### Go

| Contract | Go |
| --- | --- |
| task handle | `Task`, `TaskAnswerer` |
| a snapshot | `TaskState`, `TaskStatus` |
| harness consent | `Tasks` on the context: `ContextWithTasks`, `TasksFrom` |
| a tool becoming a task | `RunAsTask`; `Result.Task` |
| work's message | `SetTaskMessage` |
| finding a task again | `TaskResumer`, an optional property: `WithTaskResumer`, `ResumeTaskOf`; `Wrap` and `Follow` forward it |
| in-process owner | `LocalTasks` (`Start`, `Get`, `Forget`, `AskThroughTask`) |
| lost | `ErrTaskLost` |

### MCP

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

**mcpclient** declares the extension, turns a `CreateTaskResult` into a
`Result` with a remote `Task`, and implements `TaskResumer`.
**mcpserver** puts a `LocalTasks` (with `AskThroughTask`) on each call's
context for a client that declared the extension, answers the call with
`CreateTaskResult` when the tool hands back a task, and serves
`tasks/get`, `tasks/update` and `tasks/cancel` from `LocalTasks.Get`.

The proof of concept (`mcpclient/tasks_poc_test.go`) shows this works on
go-sdk v1.8.0, which has no Tasks support, and what it costs:

- the server side is receiving middleware on `tools/call` returning a
  result type of our own, and two custom methods;
- the SDK client decodes a `resultType: "task"` reply as an empty,
  successful `CallToolResult` and loses the task, so the client side
  wraps the transport's connection and rewrites that reply before the
  SDK reads it;
- the SDK sets `Mcp-Method` on `tasks/get` but not `Mcp-Name`, which
  must be the `taskId`: a round tripper, as `EventHeaders` is for
  events, adds it;
- the SDK's `subscriptions/listen` filter has no `taskIds` and no way to
  receive a custom notification, so `Done` is from polling until it has;
- over Streamable HTTP, 2026-07-28 needs `StreamableHTTPOptions.Stateless`;
  a stateful handler sends the client back to the 2025 handshake.

### A2A

| Contract | A2A task state |
| --- | --- |
| `working` | `submitted`, `working` |
| `input_required` | `input-required`, `auth-required` |
| `completed` | `completed` |
| `failed` | `failed`, `rejected`, `unknown` |
| `cancelled` | `canceled` |

## Prior art

- MCP Tasks, SEP-2663, and its TypeScript requester package
  `@modelcontextprotocol/ext-tasks` (call, settle, recover), whose shape
  the handle follows. The MCP C# SDK serves tools as tasks with a filter
  on `tools/call`, as the proof of concept does in Go.
- A2A's Task, the same lifecycle between agents.
- dax's background processes and sub-agents, and RFC 0001's `Background`
  record, which this generalises.

## Open questions

- **`Result.Task` or Details.** A field changes RFC 0001's result; a
  Details value would not, but a harness could miss it. The field is
  drafted because a missed task is a lost result.
- **The late result's shape.** Whether the record keeps it as a second
  output of the same call id, or as an input naming the call, is
  agentsession's; this RFC needs only that it names the call.
- **TTL.** `LocalTasks` states a TTL and keeps tasks until `Forget`. A
  server needs expiry; whether `LocalTasks` enforces it is open.
- **Progress.** `SetTaskMessage` is the only channel while working.
  Whether `Call.Update` under a task should set the message is open.
- **Push.** `Done` from `notifications/tasks` waits on the SDK, or on
  reading `subscriptions/listen` ourselves.
