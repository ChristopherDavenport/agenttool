# Changelog

All user-visible changes to this library. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/) and the project
uses [Semantic Versioning](https://semver.org/); before v1.0.0 minor
versions may break the API.

## v0.0.56 - 2027-01-01

- Added: a call's idempotency key crosses MCP between mcpclient and mcpserver, in
  the `tools/call`'s `_meta` under
  `io.github.christopherdavenport.agenttool/idempotency-key`. mcpclient sends
  `Call.IdempotencyKey` only to a server whose claims the host takes
  (`WithClaims`) and that advertises `FactsCapability`. Every call to such a
  server that has a key carries it, of a keyed tool or not; so does a call run
  as a task, or retried to answer the server's questions. A key over 256 bytes
  is sent as `sha256:` and the hex of its SHA-256, so a served tool treats the
  key as opaque. mcpserver puts it in `Call.IdempotencyKey`, and fails, before
  the tool runs, a call whose key is not a string or is longer than 256 bytes.
  RFC 0001 draft 0.13.
- Changed: a tool that answers `ReplayKeyed` is served as `keyed`, and mcpclient
  under `WithClaims` reads it as `ReplayKeyed`; both sides had it as
  `ReplayUnknown`. A harness that runs a cut-off call again where its tool says
  it is safe to will now run these again, with the first attempt's key. A served
  call's ID is new each time: a served tool that cannot tell a repeat by the key
  alone must answer `ReplayUnknown`. A call cut off before both sides were
  upgraded never sent its key, so running it again afterwards can run it twice.
  An older mcpclient still reads `keyed` as unknown, and an older mcpserver never
  says it.

## v0.0.55 - 2026-12-31

- Fixed: mcpclient's `Connect` gave its context to the transport, and the SDK's
  HTTP+SSE transport holds its event stream under the context it is connected
  with, so ending that context after `Connect` had returned, as a timeout's
  deferred cancel does, ended the server: every later call failed with `EOF`.
  The context now bounds the connect and the first listing alone. The
  transport's context carries its values, has no deadline, and is cancelled
  only if it ends before `Connect` returns. A context that ends as the connect
  succeeds now fails it and closes the session, and a deadline that passes
  while an HTTP+SSE server initializes is reported as
  `context.DeadlineExceeded` rather than as `EOF`. A transport that relied on
  that context to end a live connection now lasts until `Remote.Close`.

## v0.0.54 - 2026-12-31

- Fixed: mcpclient's `Remote.ResumeTask` made a new handle each time, with a
  poll of its own that ran until the task ended or the remote closed, so a
  client that looked for a task again several times had as many streams of
  `tasks/get`, and under `WithQuestionsAsResults` answered one question
  cancel as many times. A task the remote follows now has one handle: it is
  what `ResumeTask` returns, the call's own included, with the read taken
  into it, until it ends. A `ResumeTask` the server answers with no such task
  now also ends that handle, lost, without waiting for its poll to find it.
  A server built on mcpserver with `TasksOptions.FindTask`, handing back a
  client's task it found again, so serves it under its own id each time,
  where the second was served under a new one.

## v0.0.53 - 2026-12-29

- Added: `FactCall.Implied` marks a call of a facts claim that follows from
  another of the claim's calls: what that one starts (`rm x` of
  `env rm x`), or that one by another name (`rm x` of `/bin/rm x`). It
  crosses MCP as `implied` in the `execution/facts` answer, and `facts` of
  the command line prints it. It is left out when false, so every other
  claim reads as it did on the wire, and a reader that does not know it
  takes the call as one more of the claim's. RFC 0001 draft 0.12.
- Added: a task's handle has the ref its work can be found again by, or ended,
  once the process that ran it is gone: `TaskRef`, an optional property of a
  `Task` that `TaskRefOf` reads. A tool gives it with `ContextWithTaskRef` on
  the context it starts the task with, and `LocalTasks` files it in the started
  record. It crosses MCP under `TaskRefMetaKey`, in the `_meta` of a task's
  results, and goes back to the server when mcpclient's `Remote.ResumeTask`, or
  a tool's `ResumeTask` with a started record, looks for the task:
  `TasksOptions.FindTask` reads it with `LostTaskRefFrom`, and checks it, since it
  is what the client says. A wrapper of a `Task` has
  to pass it on, as it does the other properties. `SetTaskRef`, for a ref learned
  after the start, is as it was, and does not cross a wire.
- Changed: what an error of `TasksOptions.FindTask` says beyond
  `ErrTaskLost` is told to the client, after "Task not found", as one line of at
  most 1 KiB. It was dropped.
- Changed: mcpserver asks a client to poll a young task more often: a tenth of
  the time the server has had it apart, `MinTaskPollInterval` (100 ms) at the least
  and `TasksOptions.PollInterval` (500 ms by default) at the most, which was
  asked from the start. A client hears of the end of a task of a second or two
  in about 50 ms, where it took 250 ms on average, and a task that runs for
  long is polled as before.
- Fixed: a server whose `tools/list` names a next page for ever filled
  mcpclient's memory until the context ended. A list of more than 1,000 pages,
  or of more than 8 MiB of definitions, is an error now: `Connect` fails, and a
  refresh keeps the list it had.

## v0.0.52 - 2026-12-28

- **Breaking.** The module requires Go 1.26 (was 1.25), as openresponses
  does from v0.0.28. A module that requires this one has to declare Go 1.26
  too.
- Dependencies: openresponses v0.0.28, up from v0.0.26.

## v0.0.51 - 2026-12-27

- Added: a task may say what its work is, in one line fixed when it starts, where
  `TaskState.Message` says where it is now: `TaskAbout`, an optional property of a
  `Task` that `AboutOf` reads without asking anyone. A tool says it with
  `ContextWithTaskAbout` on the context it gives `RunAsTask` or `RunAsTaskFunc`,
  and the work does not get it. `LocalTasks` keeps it, mcpserver sends it in a
  task's `_meta`, under `TaskAboutMetaKey`, and mcpclient's handle says it. A
  `Tasks` of your own reads it with `TaskAboutFrom`, and a wrapper of a `Task`
  has to pass it on, as it does the other properties. It is not in the record.
- Changed (breaking): mcpclient takes a record from a server only when the host
  asked for its namespace of that server, with the new option
  `WithRecords(ns...)`, by exact names. The default is none; it was every
  namespace of every server. It holds for a result, a failed one, the end of a
  task, a cancelled one and an event. A record not asked for is dropped: the
  `Details` are the SDK result, whose `_meta` still has it. A host that reads
  a server's record passes the option, or sees the record no more, with no
  error. The first one dropped of each namespace is logged at debug, through
  the logger in `WithClientOptions`. `ResultOf`, which knows no host, gives none.
- Fixed: mcpclient keeps the record of a call that hands back a task: the
  result's `Details` is a `RemoteRecord` when the server put a record beside
  the task, as it is for a plain result. It was the SDK result, so the record
  was lost. A result with no record is as before.
- Fixed: a question of a `LocalTasks` task is out of its state when `Answer`
  returns. It went when the work next ran, so a reader that answered and read
  the task at once, over `tasks/get` too, could find the question again.
- Added: a cancelled task may carry a record: a `TaskState` that is cancelled
  and has a `Result` whose `Details` are recordable is served with the record
  in the `_meta` of `tasks/get`, and mcpclient gives it back the same way.
- Added: `EventOccurrence.Record`, the emitter's record of an event for the
  harness's recorder, which no event item holds and no model reads. mcpclient's
  `EventSource` fills it, and a poll's `EventOccurrence.Record`, from a record
  under `RecordMetaKey` in the event's `_meta`.

## v0.0.50 - 2026-12-26

- Fixed: mcpserver no longer reads a subscription's lease while another poll
  of the same subscription renews it, a data race where two clients of one
  principal poll the same event.

## v0.0.49 - 2026-12-26

- Added: mcpclient `WithURLQuestions()`: under `WithQuestionsAsResults`, URL
  mode is declared too and an `http` or `https` question goes to the
  harness, never the model: a task's stays in its state, and one in the
  middle of a call goes to the elicitor on the call's context.
- Added: mcpserver `TasksOptions.FindTask` finds a task the server does not
  serve, such as one a server before a restart served, so `ResumeTask`
  follows it again. Setting it also serves a task a tool hands back under
  its own ID instead of a fresh one: the ids are then the host's to keep
  unique and stable, and the server is for one caller. Nil, the default,
  and nothing changes.
- Fixed: mcpserver keeps the questions of two tasks apart whatever their
  ids and keys hold.

## v0.0.48 - 2026-12-23

- Fixed: mcpserver also cancels the task of a call given up by a client
  that takes questions as results. Such a call runs detached from its
  request, and v0.0.47 left its task running.

## v0.0.47 - 2026-12-23

- Fixed: mcpserver cancels the task a tool hands back when its call was
  cancelled meanwhile, or when the answer that names the task cannot be
  made. The client never gets the id of such a task, so it ran on where no
  one could see or stop it: a command sent to the background and cancelled
  before the call had answered, say.

## v0.0.46 - 2026-12-22

- Changed (breaking): a task's output is for reading while the task runs,
  and no record of it. `LocalTasks` with `KeepOutput`, and so mcpserver
  with `TasksOptions.KeepOutput`, lets the bytes go when the work returns:
  `Output` then returns none, with the count of all the work wrote as next,
  and a read of the resource answers with an empty content at the end,
  done. What a task delivers is its result.
- Changed (breaking): a task's TTL counts from its end, not from when it
  was created, and is only the time a client has to fetch the result.
  `LocalTasks.TTL` and mcpserver's `TasksOptions.TTL` are how long an ended
  task is kept: a running task states none (`ttlMs` is null), and an ended
  one states the time it ran plus that, so `createdAt` plus `ttlMs` is its
  end plus the TTL. mcpserver forgets a task, one a tool handed back
  included, once the TTL has passed since it saw the task end; it forgot a
  task that ran longer than its TTL as soon as it ended. A handle handed
  back that stopped following its task counts from then, and states a TTL
  from then though its status is not terminal. `DefaultTaskTTL` is 10
  minutes, was an hour.
- Changed (breaking): mcpserver with `KeepOutput` serves the output of a
  task a tool hands back, when the task is an `agenttool.TaskOutput`, such
  as one of another server's: under the id the server serves it with, and
  read from the task itself, with no copy kept. It named no output for such
  a task.

## v0.0.45 - 2026-12-22

- Changed (breaking): MCP Tasks are used only over protocol 2026-07-28 and
  later, which the extension is defined for, by mcpclient and mcpserver
  alike. A Streamable HTTP server that keeps sessions is served 2025-11-25
  by the SDK, so **tasks over Streamable HTTP need a stateless handler**
  (`StreamableHTTPOptions.Stateless`). Over an older protocol, such a
  server's included, a long tool now holds its call until it ends instead
  of handing back a task, `ResumeTask` answers
  `agenttool.ErrTaskLost`, the tasks methods are refused and initialize no
  longer carries the extension on either side. A task reply to a request
  that did not declare tasks fails the call; mcpclient used to wait for
  such a task inside the call.
- Fixed: against a Streamable HTTP server older than 2026-07-28, an
  mcpclient with `WithTasks` never got the messages the server sends on its
  own, such as that a tool was added later, and sent no
  Mcp-Protocol-Version; against a newer one its notice of a cancelled call
  lacked that header and Mcp-Method. A `StreamableClientTransport` is now
  rewritten in its HTTP client, not by wrapping its connection. One inside
  a transport of the caller's own is still wrapped, with the old limit.
  Over any transport, a cancelled call is no longer remembered for the
  life of the connection.
- Fixed: mcpclient took a `TaskMetaKey` that a server put in an ordinary
  result for a task, and handed back a `Result.Task` from a call that had
  declared none.
- Fixed: mcpserver answered a client that asked initialize for 2026-07-28,
  and was agreed an older version, with a tool's questions as the call's
  result, which such a client reads as an empty success.

## v0.0.44 - 2026-12-21

- Added: mcpclient's `WithQuestionsAsResults`, with `RefuseQuestions`
  and `QuestionTTL`, and the `ContinueArgument` (`mcp_continue`). A
  server's multi round-trip request completes the call with its questions
  as the result, and the model's next call of the tool answers them,
  entitled by the token the result gave. Only form questions are offered,
  URL ones are cancelled, a server before 2026-07-28 and a task's question
  are answered cancel and noted, and no elicitor is asked. Off by default.

## v0.0.43 - 2026-12-21

- Added: `TaskNotifier`, an optional interface of a task whose `Changed`
  returns a channel closed when the task's status, message or questions
  have changed since it was obtained (channel, then `State`, then wait:
  no change is missed; closes may be spurious; closed once the task
  ended). `LocalTasks` tasks and mcpclient's remote tasks implement it,
  so a watcher answers a held task's questions without polling.
- Changed: mcpclient's `State` on a task returns the poll loop's read
  when it is younger than the poll interval and no answer or cancel has
  come since, instead of a `tasks/get` of its own.

## v0.0.42 - 2026-12-20

- Added: `EventsOptions.PrincipalOf`, which names the principal of an
  events request from its session as well as its `RequestExtra`, so a
  server on an in-memory or stdio transport, where `extra` is nil, can
  keep one client's events from another's in `Match` and `Transform`.
  Nil leaves `Principal` as it was; set, it wins.
- Fixed: mcpserver serves a task a tool hands back itself. A task in
  `Result.Task` that the server's own store does not hold was answered
  with a create-task result but "Task not found" by tasks/get,
  tasks/update and tasks/cancel. The server now adopts it under a fresh id
  of its own (never the tool's), serves its state, answers and cancel, and
  forgets it once ended and its TTL, counted from adoption, has passed.

## v0.0.41 - 2026-12-18

- Changed: an error result crosses MCP as a result. mcpserver marks a
  result a tool returned flagged `IsError` with no Go error with `_meta`
  `io.github.christopherdavenport.agenttool/errorResult` true
  (`ErrorResultMetaKey`, in mcpserver and mcpclient), for a call and for
  a task's result; mcpclient returns a marked result with its content
  mapped as a success's is, `IsError` set and no error, so the output is
  shown as written, not behind `Error: `. An `isError` result without
  the mark, a Go error, or one from another server, is an error as
  before.

## v0.0.40 - 2026-12-18

- Added: `Result.IsError`, MCP's `isError`. `ErrorResult` sets it, a task
  that ends with an error result has completed with the flag set, mcpclient
  sets it from an `isError` result and mcpserver serves `isError` for a
  flagged result with no error beside it. The text and the status rules
  are unchanged.

## v0.0.39 - 2026-12-17

- Added: events as items, experimental (RFC 0002, proposed 0.7).
  `EventItem` makes an item of type `agenttool:event` from an
  `EventOccurrence` (members `id`, `name`, `timestamp`, `data`, `cause`,
  `cursor`; data whole), and `EventGap` with `EventGapItem` one of type
  `agenttool:event_gap` (`dropped`, `lost`, `cursor`). `EventOf` and
  `EventGapOf` read them back from the item or from what
  `openresponses.Items` decodes (an `*openresponses.UnknownItem`).
- Dependencies: every module requires openresponses v0.0.26, up from
  v0.0.23.

## v0.0.38 - 2026-12-15

- Added: mcpserver `AddBlobTemplate`, a blob served under a URI template
  the server advertises and read from an offset. A read of
  `...?offset=N&limit=M` returns the bytes from N as a blob, with `_meta`
  for the offset its first byte is at (later than N when the source no
  longer keeps the bytes before it), all the bytes written so far and
  whether they are final (`BlobOffsetMetaKey`, `BlobSizeMetaKey`,
  `BlobDoneMetaKey`).
  `BlobSource` and `BlobSourceFunc` are its source side. It is not tied
  to tasks.
- Added: a task's output over MCP, experimental (RFC 0002, draft 0.6).
  mcpserver `TasksOptions.KeepOutput` keeps each task's output, the
  newest `DefaultTaskOutputBytes`, and serves it at
  `TaskOutputURITemplate`, `agenttool://tasks/{taskId}/output{?offset,limit}`,
  which a server with it advertises in resources/templates/list. A
  task's `tasks/get` and `CreateTaskResult` `_meta` names that URI under
  `TaskOutputMetaKey`. mcpclient gives a handle on such a task an
  `agenttool.TaskOutput` that reads the resource from the offset asked;
  a task the server does not mark is unchanged.
- Fixed: a task whose work returns a record and Terminate beside its error
  keeps both in the error result, as a call run inline does. The record
  and Terminate were dropped.
- Fixed: mcpserver serves a failed task's result as `isError` with the
  tool's record in `_meta`, on `tasks/get`. The record used to be dropped
  before it got there, on the root's side.
- Fixed: mcpserver's `tasks/get` says `isError` for a task whose work
  returned an error, whichever way the task was started. A task started
  directly on `TaskServer.Tasks()` said success.
- Fixed: mcpserver says `isError`, with the record in `_meta`, when a tool
  whose task ended with an error is waited for inline by a client that
  takes no tasks. It said success.
- Fixed: mcpclient returns a failed tool's error and its record as Details
  when the server answered the call with a task the client waited for
  inline, as a call answered in place does. It returned no error.
- Changed: `TaskState.Err` on a completed task is the error its work
  returned beside its error result, nil when the work succeeded. It was set
  only on a failed task. A reader that takes `Err != nil` to mean failed
  checks `Status` too.

## v0.0.37 - 2026-12-11

- Added: a tool names the shared state each call touches, from the
  call's arguments (RFC 0001, Properties, call resource): the
  `CallResource` interface, set with `WithCallResource(fn)` on a tool
  from `New` or `NewFunc` and read with `ResourceOfCall(t, args)`.
  `Resource` names one state for every call of a tool, so one tool that
  reaches many independent things, a message to one of several
  conversations, either ran all its calls one after the other or kept
  no order among the calls for one of them. `Executor` now chains a
  batch by the call's name: calls that name the same state run one
  after the other in the model's order, whichever tools they are calls
  of, and the rest run alongside. A call that names nothing has the
  tool's `Resource`, and a sequential or barrier tool names nothing, as
  for `Resource`. The function runs before the call is decided or run,
  so it must be cheap and act on nothing. `Wrap` and `Follow` forward
  it. It is not carried over MCP, which has no place for a name that
  depends on the call: a served tool keeps its `resource`, and
  `mcpclient.WithResource` is unchanged. A tool that declares none
  reads and runs as before.

## v0.0.36 - 2026-12-08

- Added: consent is declared in the record, experimental (RFC 0002,
  draft 0.5). `Background.Consent` says who allowed a producer's events
  to start runs (`ConsentConfig`, `ConsentPerson`, `ConsentRule`,
  checked by `ValidConsent`). Only the harness writes it: its recorder
  stamps the consent it decided for the call on the started records it
  files, replacing what a producer wrote.
- Added: a watched source's records, experimental (RFC 0002, A source's
  records): `Background` of kind `BackgroundKindSource`, with the new
  `Source` member, written by the harness with `SourceStart` and
  `SourceEnd`.
- Added: mcpclient `Remote.EventSource`, one subscription as an
  `agenttool.EventSource` whose `Watch` polls from the harness's cursor
  and tells its sink of a gap (with no cursor, which comes with the
  poll's last event instead, so it never passes an event not handed
  over), and `SourceID`, the subscription's id,
  stable however its arguments are spelt and carrying none of them
  verbatim (a hash). A poll that finds nothing tells a sink that is an
  `agenttool.EventPositioner` (new, optional: `Position(ctx, cursor)`)
  its cursor, so a watch resumed after a restart does not start from a
  later "now" and lose what came between. `RunEvents` is unchanged.

## v0.0.35 - 2026-12-07

- Added: tasks, a call whose work goes on after it returns, experimental
  (RFC 0002, draft 0.5, in `docs/rfcs`). A tool decides to be a task
  with `RunAsTask` or `RunAsTaskFunc`: under a harness that put a `Tasks`
  on its context, the call returns at once with the model's immediate
  answer and a `Task` in the new `Result.Task`, a handle the harness
  waits on, reads, cancels and answers (`TaskAnswerer`); under one that
  did not, the work runs in the call. `LocalTasks` is the in-process
  owner: it writes the call's `Background` started record before the
  work runs and the ended one when it ends, and keeps output for
  `TaskOutput` under `KeepOutput`. Work says how it is going with
  `SetTaskMessage`, writes output to `TaskWriter`, and names what finds
  it again with `SetTaskRef`, which the new `Background.Ref` carries.
  `TaskResumer`, declared with `WithTaskResumer` and read with
  `IsTaskResumer` and `ResumeTaskOf`, finds a task again from its
  started record after a restart; `ErrTaskLost` and `ErrTaskDetached`
  say when it cannot. `TaskIDFrom` names the task work runs under, and
  `ContextWithCancelReason` says why a task was cancelled. The statuses
  and rules are those of MCP Tasks (SEP-2663, protocol 2026-07-28).
- Added: events, things that happen with no call waiting, experimental
  (RFC 0002, draft 0.5). `EventOccurrence` is one; an `EventSource`
  delivers them in order to an `EventSink` from a cursor, and tells it
  of a `Gap` when its record no longer reaches back to the cursor, or
  never issued it. A tool emits through the harness's inbox on its
  context (`ContextWithEvents`, `EventsFrom`). `LocalEvents` is an
  in-process source and sink with replay. An event may name the call
  that caused it (`EventOccurrence.Cause`). The fields are those of MCP
  Events (SEP-3415).
- Added: MCP Tasks in mcpclient and mcpserver, experimental.
  `mcpclient.WithTasks` takes the extension: a tools/call answered with
  a task becomes a `Result` whose `Task` follows the server's task by
  `tasks/get`, `TaskHeaders` sets the `Mcp-Name` header over Streamable
  HTTP, `Remote.ResumeTask` finds a task again by its id, and `Close`
  stops following the remote's tasks. A call whose harness takes no
  tasks is sent without the extension, and a task the server hands it
  anyway is waited for inside the call. `mcpserver.AddTasks` serves the
  tools that hand back tasks as MCP tasks, with `tasks/get`,
  `tasks/update` and `tasks/cancel`; `MissingTasksCapability` is the
  -32021 error for a client that did not declare the extension. A task
  a served tool hands back under a call that takes none is waited for,
  and its end is the call's result. The server passes the tasks scenarios of the MCP
  conformance suite (`mcpserver/examples/tasks-conformance`).
- Changed: mcpclient `EventLoop.OnGap` takes the cursor the loop
  resumes from, `func(ctx context.Context, cursor string)`: the events
  lost are those before it. A host that passes a gap on, such as to an
  `EventSink`, had only the stale cursor before.

## v0.0.34 - 2026-12-06

- Added: `Background`, the record of work a tool call started that goes
  on after the call returns (a process left running, a sub-agent run in
  the background), under `BackgroundNS`. A tool writes a started record
  while its call runs (`BackgroundStart`) and an ended one when the work
  ends by any path, a quiet one included (`BackgroundEnd`), both through
  `WriteRecord`, so the recorder files them beside the call and a
  client can show the call as running until the work has ended.

## v0.0.33 - 2026-12-06

- Added: `Outputs`, a harness's store of tool outputs it kept whole,
  which a tool finds on its context (`ContextWithOutputs`,
  `OutputsFrom`) as it finds the `Elicitor`. Package `harness` holds the
  tools and wrappers built on the harness's own capabilities:
  `harness.Cap` cuts a tool's results over a limit to their first and
  last halves and keeps the whole, naming the id it is kept under, and
  `harness.ReadOutput` is the `read_output` tool that reads a kept
  output back by lines or by pattern. Both moved here from dax, so any
  harness can offer them; the cut note no longer says "with the
  session".
- Added: a tool can fit its own result to the harness's limit.
  `harness.Cap` puts the limit on the call's context
  (`ContextWithOutputLimit`), bound to that call, and a tool reads it
  with `OutputLimit`; a result that fits is sent as the tool made it.
  `harness.Keep` keeps the whole and returns the note naming it, and
  `harness.Cut` is `Cap`'s own cut, for a tool to apply to one part.

## v0.0.32 - 2026-12-05

- Dependencies: every module requires openresponses v0.0.22, up from
  v0.0.17.

## v0.0.31 - 2026-11-25

- Added: MCP Events (SEP-3415), poll mode, experimental. `mcpserver.AddEvents`
  has a server advertise `io.modelcontextprotocol/events` and answer
  `events/list` and `events/poll`; event types are registered with
  `Events.Register`, either with a `Check` that pulls from an upstream and
  owns the cursor, or emit-only, kept in a bounded in-memory ring whose
  cursors read `e<epoch>.<n>` and whose gaps are answered with `truncated`.
  Polls hold leases with `OnSubscribe` and `OnUnsubscribe`, `nextPollMs` is
  clamped to half the lease, a type registered again with other schemas ends
  its leases with the SEP's `schema_changed` error, and `Mcp-Name` and
  `Mcp-Param-*` headers are checked against the params, with `-32020` and
  `data.mismatch`. The SDK sends that refusal as HTTP 200, not 400; wrap its
  Streamable HTTP handler with `Events.HTTPHandler` to send the 400 the SEP
  asks for.
  `events/stream` is answered with the unsupported error (-32026), as are
  `events/subscribe` and `events/unsubscribe` unless webhooks are turned on
  (below), and no event type lists push: the wire frames of a stream and a
  `streamSink` seam are defined and tested but not wired, since go-sdk
  v1.8.0 has no custom notifications.
  `mcpclient.WithEvents` takes the extension, `Remote.ListEvents` and
  `Remote.PollEvents` call it, and `Remote.RunEvents` runs a poll loop that
  saves its cursor in a `CursorStore` (in memory by default), skips event ids
  it has seen, polls at once on `hasMore` and otherwise waits `nextPollMs`,
  at least a floor, 1 second by default. `mcpclient.EventHeaders` is a round
  tripper that sends `Mcp-Name` and `Mcp-Param-*` over Streamable HTTP.
  The error codes -32023 to -32027 are provisional in the SEP.
- Added: MCP Events (SEP-3415), webhook delivery, experimental, on top of the
  poll mode above. `EventsOptions.Webhook` turns on `events/subscribe` and
  `events/unsubscribe` for emit-only event types, which then list `webhook`
  beside `poll`. The server does no authentication: `WebhookOptions.Principal`
  says who a request came from, there is no default, and without one every
  subscribe and unsubscribe is refused with -32024. A subscription is keyed by
  (principal, url, name, arguments), has a derived `sub_` id, a finite grant
  (`WebhookOptions.TTL`, an hour by default, floor 60 s; no expiry is never
  granted) and a client-supplied `whsec_` secret that a refresh rotates, with
  both secrets signing for 300 s. Deliveries are Standard Webhooks signed,
  carry `X-MCP-Subscription-Id` and a safe-to-persist watermark cursor, are
  retried five times at 5, 30, 120 and 300 s (410 and 413 are final), and send
  `gap` and `terminated` envelopes; delivery is suspended at over 95% failures
  in 100 attempts in an hour and resumed by a refresh, which reports
  `deliveryStatus`. A callback must echo a signed challenge before anything is
  delivered to it, within per-host limits. The callback's host is resolved at
  every send, refused if any address is special-purpose (IANA registries, IPv4
  mapped IPv6 included), dialed at the address checked with the name kept for
  SNI and Host, with no redirect, a 5 s timeout and a 64 KiB response cap;
  `WebhookOptions.TrustedOrigins` allows http and private addresses for named
  origins. `WebhookStore` holds the subscriptions (a map by default),
  `Events.Close` stops all delivery. Webhook is not served for types with a
  `Check`.
  `mcpclient` adds `Remote.SubscribeEvents` and `UnsubscribeEvents`,
  `NewWebhookSecret`, `Remote.KeepSubscribed`, which refreshes before each
  grant ends with jitter and the last cursor, and `NewWebhookReceiver`, an
  `http.Handler` that verifies the signature over the raw body, refuses
  timestamps over five minutes off, answers the challenge, deduplicates by
  webhook id and by event id per subscription, and hands events, gaps and
  terminations with their cursors to a callback.

## v0.0.30 - 2026-11-05

- Added: MCP Events, embedder controls and catalog paging, experimental.
  `Events.TerminateWebhook(id, cause)` ends one webhook subscription with a
  signed `terminated` envelope, `Events.GapWebhook(id)` sends one a `gap`
  envelope with a fresh cursor, and both return `ErrWebhookNotFound` for an id
  that is not there. They check no principal and are for embedder code, never
  for a client-reachable handler. `EventsOptions.ListPageSize` (default 100)
  pages `events/list` with an opaque `nextCursor`. An emit-only type may now
  offer `webhook` without `poll` (`Delivery: []string{DeliveryWebhook}`); a
  poll of it is answered with -32026 as before, and a type with a `Check`
  still needs poll.
- Added: a host sees where an MCP server's session is, and hears when
  it ends (#104). `mcpclient.Remote.State` returns the session's
  `SessionState`, live, ended, restarting, failed with the last
  restart's error, or closed, and `mcpclient.WithEnded` is called once
  per session when the remote sees it end, with an error wrapping
  `ErrSessionEnded`, with or without `WithReconnect`, and not for a
  session the host closed or one `Connect` discarded. A restarted
  session's end is reported after `WithReconnected` has reported its
  restart and the restart is over, so the hook may send requests.
  Before, a server that had exited read as
  running until a call failed or restarted it, and without
  `WithReconnect` nothing told the host. RFC 0001 draft 0.11 adds the
  MCP binding's `session` row.
- Changed: the first result from an MCP server after `WithReconnect`
  restarted it carries a notice at its head, for the model (#105): a
  success's output gains an `input_text` part before its content, so
  text alone reads the notice, a newline, then the text, and an error's
  message is the notice, a newline, then the message. `RestartNotice`
  is the default text, and `mcpclient.WithRestartNotice` gives the
  host's, or "" to tell the model another way. Two restarts with no
  result between them mark one result, of parallel calls one carries
  it, and a call refused unsent with `ErrToolChanged` or cut does not
  use it up. Details stay the server's result as sent. Before, only
  `WithReconnected` heard of a restart, and a model that held a page, a
  transaction or a REPL through the server read the next result as if
  they still existed. RFC 0001 draft 0.11 states the rule in the
  `session` row and under Content.

## v0.0.29 - 2026-11-03

- Added: the command line answers a call's facts without running it
  (toolbundle#4). `program facts <command line>`, or `cli.Runner.Facts`
  for a program that dispatches its own commands, parses the line as the
  call would and prints the tool's claim as one JSON object in the shape
  of an `execution/facts` answer, `{"facts": {"calls": …, "rewrite": …},
  "hint": …, "replay": …}`; a tool that makes no claim has no `facts`, a
  claim that failed has `error` and status 1, and a line not understood
  status 2. `cli.Command.Facts` says whether a command's tool makes the
  claim, and the usage marks each one that does. Before, the command
  line carried no facts, so a host reading the shell decided a bundle's
  calls by name. RFC 0001 draft 0.10 states the rule under Command line
  and adds a conforming command-line program.
- Changed: `cli.Commands` refuses a tool named `facts`, which is now a
  command of the program's own, as `help` and `schema` are. A breaking
  change for a set with a tool of that name.
- Added: `Follow(current)`, a stand-in for whichever tool `current`
  returns when it is asked (agentkit#96). Every property, the facts
  claim and its presence above all, and every call resolve through
  `current`, so a host that swaps a tool, as agentkit's `ReloadSkills`
  swaps its skill tool, never has a call decided on the claim of a tool
  it no longer runs. `Wrap` around the first tool with an exec that runs
  the one in force answered from the first, and a stand-in written
  outside the package could not follow facts presence, which the
  package keeps unexported. It owns nothing and is not a closer;
  `Unwrap` returns the tool in force. RFC 0001 draft 0.10 states the
  rule under Binding and forwarding.
- Fixed: mcpserver lists a tool as it is when a client lists, not as
  it was when `AddTools` added it, and a call of a tool whose definition
  or properties changed since adds it again, so the SDK tells every
  client the list changed. A served `Follow` tool that gained a facts
  claim kept the listing it was added with, so a client that takes the
  server's claims never asked for it and decided the calls by name, the
  agentkit#96 failure over MCP. A call from a client session last
  listed the tool as it was before the change is refused, as an error
  result telling it to list again, and not run, since it was decided
  on that listing; the check is per session, and a session that never
  listed, as over stateless HTTP, runs.
- Fixed: mcpserver validates a call's arguments against the schema the
  tool gives at the call, resolved again only when it changes, not the
  one it had when its handler was built. A served `Follow` tool whose
  schema changed was held to the old one for every call.
- Added: mcpclient's `Remote.InstructionsReads`, the labels a host
  records a server's instructions under (agentkit#112): always
  `untrusted`, since a third party wrote them. `WithClaims` does not
  change it, since believing a server about what its calls touch is not
  trusting its prose; a host that trusts the instructions relabels them
  from its own configuration. `ReconnectInfo.InstructionsChanged` says a restarted server gave
  other instructions, so a host that gives the model them, or records
  them as a part, takes the new ones. RFC 0001 draft 0.10 adds the
  SHOULDs to the MCP `instructions` row: a host that offers a server's
  tools gives the model its instructions while it offers them, and
  records them as a part of their own, labelled `untrusted` unless it
  trusts the server.

## v0.0.28 - 2026-11-02

- Added: `Answer.By`, who gave an answer, in the session format's terms:
  `ByHuman`, `ByPolicy` or `ByAgent`, or empty for nobody named, which
  is the user's (agentturn#267). An answer passes through MCP, child
  agents and fronts, so a harness that answered by rule could only say
  so beside the answer, and every hop that dropped the context recorded
  a rule's answer, and its note, as the user's. `Elicitation.Check`
  refuses a decider it does not know rather than read it as the user's,
  as it refuses an unknown action. RFC 0001 draft 0.9 states the rule
  under Questions: an answer MAY name who gave it, a harness that
  answers by rule MUST name `policy` or `agent`.
- Added: the decider and the note cross MCP in the elicitation result's
  `_meta` under `AnswerMetaKey`,
  `io.github.christopherdavenport.agenttool/answer`, as `{"by": …,
  "note": …}`, since MCP's result has no field for either; the note was
  dropped at the client before. mcpclient writes each member only when
  the answer has it, and mcpserver reads them into the answer its tool
  is given, refusing an entry that is not an object, a `by` or `note`
  that is not a string, or a decider it does not know. A `null` entry
  or member is absent, as the command line reads `"by": null` and as an
  answer's `null` content is none.
- Added: the command line's object answer takes `by`, `{"action": …,
  "by": "agent"}`; a decider other than `human`, `policy` or `agent`
  ends the run with status 2 before the call runs.
- Changed: `cli.Prompt` and `cli.PromptNotes` name `human` on an
  answer the person at the terminal typed; the *cancel* an end of input
  gives names nobody.
- Changed: a *cancel* the library gives without asking anyone names
  `policy`: mcpclient's for a call with no elicitor, or one that ended
  while its question was open; mcpserver's for a mode the client does
  not take or a question the client's answers left out; and the command
  line's for a question after the last `--answer` with no `Ask`. A
  reader can now tell a cancel nobody was asked for from a user's
  dismissal.

## v0.0.27 - 2026-10-27

- Added: `mcpserver.Options.Instructions`, served by `Options.NewServer`
  as the server's instructions at initialize (#98). A server built with
  mcpserver gave none, so a client such as Claude Code, which reads them
  to decide when to look for a server's tools, found the tools by their
  names alone. mcpclient already reads them with `Remote.Instructions`.
  RFC 0001 draft 0.8 states the mapping: the contract has no field for
  them, the serving host gives them and the consuming host decides
  whether the model reads them.
- Fixed: mcpclient's `ResultOf` builds the text of a result with an
  image, audio or resource in it as `input_text` parts, not `text`
  (#100). A `function_call_output` takes `input_text`, `input_image`,
  `input_file` and `input_video` parts only, and Ollama refused the
  whole request at a browser server's first screenshot with `unknown
  content type: text`. Embedded text resources, resource links and
  structured content go out as `input_text` too. RFC 0001 states the
  rule under "A result": a binding builds no other part type, and a
  reader takes `text` and `output_text` as `input_text`, as mcpserver
  and the command line still do. `Parts`'s doc names the four types.
- Fixed: mcpclient's `ResultOf` keeps what a resource says about itself
  (#93). An embedded blob with a media type is sent as a data URL of
  that type, an `input_image` when the type is PNG, JPEG, GIF or WebP
  and an `input_file` for any other image type, an SVG or a TIFF, which
  a provider would refuse as an image; image content follows the same
  rule, and one of no stated type is a file too. So a
  screenshot returned as `screenshot://page/1` is no longer refused by
  an adapter that types a file by its name's extension; the
  `input_file` keeps the URI as its name. An embedded text resource is
  preceded by the line `resource <uri> (<mimeType>)`, and a resource
  link is the line `resource_link <uri>: <name>, <description>,
  <mimeType>, <size> bytes` where it was `resource: <uri>`, so the model
  can tell which file a block is and what a link points at. A content
  block whose audience leaves out the assistant is left out of the
  output; the SDK result in `Details` keeps it. RFC 0001's MCP output
  row becomes a Content table stating every rendering both ways.
- Fixed: content mcpclient consumed and mcpserver serves again is the
  content the origin sent (#97). mcpclient sends audio as an
  `input_file` whose `file_data` is a data URL of its media type, where
  it was bare base64, and mcpserver's `ContentOf` serves an `input_file`
  with a data URL of an `audio/*` type as audio; a file named
  `audio.wav` is not taken for audio. Any other `input_file` with data
  is a blob resource with a `mimeType`: the data URL's, or for bare
  base64 the one RFC 0001's fixed extension table gives. A blob's URI is
  the filename when that is already a URI, so `db://report` no longer
  comes back as `file:///db://report`.
- Fixed: mcpclient sends a result's structured content to the model
  once (#95). MCP asks a server to send it as text too, and `ResultOf`
  appended it whatever the text held, so a spec-following server's
  result reached the model twice. It is now appended only when no text
  block parses to a value equal to it under RFC 8785.
- Added: mcpclient validates a consumed tool's structured content
  against the `outputSchema` it lists, with the validator mcpserver uses
  for arguments (#95). A result that fails it, or has no structured
  content, is an error beginning `invalid result: the call ran, but`,
  so the model does not trust it and does not read it as a call that
  failed and may be made again. A `$schema` naming draft-07 or 2020-12
  is read over `http` or `https`, with or without a trailing `#`, and
  given to the validator in the spelling it takes; a
  schema the validator cannot read leaves the tool unchecked and is
  reported through the SDK logger from `WithClientOptions`. mcpclient
  now requires
  `github.com/google/jsonschema-go` directly. An output schema on
  `agenttool.Tool`, served by mcpserver, is a follow-up.
- Fixed: mcpclient no longer offers roots it never fills (#99). It kept
  the SDK's default capability `roots: {listChanged: true}` and gave
  none, so a server that scopes itself to its client's roots asked,
  got an empty list and refused every path. Added: `WithRoots(roots…)`
  offers the host's roots and answers `roots/list` with them; without it
  the client offers no roots. A capability set through
  `WithClientOptions` still wins.
- Added: `mcpclient.WithLogging(level, fn)` takes a server's log
  messages and hands each to the host's `fn`, with the call on the
  context when the message belongs to one the client can name (#99).
  The level goes in each call's `_meta` under
  `io.modelcontextprotocol/logLevel`, without which a 2026-07-28 server
  sends nothing, and an older server that advertises logging is sent
  `logging/setLevel` when its session starts, a restarted one included.
  A log message never reaches a call's output or the model.
- Added: `mcpclient.WithCallTimeout(idle, max, names…)` bounds a call
  by an idle time, which each progress notification for the call
  restarts, and a maximum time that holds whatever progress says, for
  every tool of the server or for the named ones (#96). On expiry the
  request is cancelled, which sends the server `notifications/cancelled`,
  and the call returns a `*TimeoutError` naming the limit and saying the
  call may or may not have taken effect; it is not sent again. Time a
  question of the call waits on the user counts toward neither limit. A
  call under an idle limit asks for progress whether or not its caller
  takes updates. A call used to wait as long as its caller's context, so
  a hung server held a headless run until the harness killed it. RFC
  0001 states the rule for any harness under "Stopping a call", and the
  context of a call now lists the elicitor.
- Added: `mcpclient.Remote.ResourceTools()`, two read-only tools for a
  server that advertises resources, `list_resources` and
  `read_resource` under the remote's prefix (#94). The model can list
  the resources a page at a time, with the URI templates, and read one
  by its URI, so a `resource_link` a tool returned can be followed. A
  host offers them by appending them to `Tools()`. A server tool of the
  same name wins, and a server without resources has none. RFC 0001
  states their definitions word for word, since a definition is hashed,
  with their outputs, and states the consumed-tool naming rule,
  `<prefix>__<name>`. `list_resources` lists every page of
  URI templates on its first page, and fails rather than return a
  listing cut short: on a repeated cursor, past 100 pages, on a later
  page refused or at the end of the call; a server that refuses the
  first page has none. `WithCallTimeout` bounds both tools as it bounds
  the server's own.
- Fixed: `agenttool/cli` no longer takes a JSON `--answer` to a
  question that asked for no fields as consent (#85). Any object was
  accept with itself as content, so `--answer '{"note":"not before
  Friday"}'` to "Delete the note?" deleted it. Each `--answer` is now
  checked against its question: content only on accept, and only of
  the members the question's form defines. One that fails is not given:
  the tool is told, and the run ends with the new status 4,
  `ExitAnswerRefused`, printing the question with `refused` and what
  the tool returned, since the tool has run. An `--answer` malformed
  before the call runs is still status 2.
- Added: `--answer '{"action": "decline", "note": "…"}'`, the object
  form that gives an action with `Answer.Note`, and `content` for a
  form on accept (#85). The question on stdout always carries
  `schema`, `null` for a confirmation, and the usage text describes the
  form. `cli.PromptNotes` is `Prompt` with a line for a note after each
  answer.
- Added: `Elicitation.Check(answer)`, the rules RFC 0001's new
  Questions section states for an answer, for a harness to apply
  before it gives one (#85): content only on accept, an empty object
  the same as none with any action, and on accept the form's required
  members present and each member of its type, bounds, format and
  choices, within the schema MCP's elicitation allows. The command
  line, mcpclient and mcpserver all apply it. RFC 0001 gains a Command line binding.
- Added: `Flow`, a tool property read by `FlowOf` and set by
  `WithFlow` (#92). It labels a tool's output `LabelUntrusted`, content
  an outside party wrote, or `LabelPrivate`, content that must not leave
  the session, and says whether a call sends data out (`Sends`) and
  through which arguments (`To`, `Carries`). It has presence, so a tool
  that said nothing is told apart from one that declared it reads and
  sends nothing, and `FlowOf` reads a label it does not know as
  untrusted. `Wrap` forwards it. A policy and a recorder read it in
  place of a product's map of tool names.
- Added: the MCP binding carries flow (#92). mcpclient reads a tool's
  `openWorldHint`, true or absent, with or without an annotations
  block, as reading untrusted content and sending, and a hint of false
  as saying nothing. A server's own flow, which mcpserver serves in the
  tool's `_meta` under `ToolMetaKey`, is taken as stated under
  `WithClaims`; otherwise it can only add labels to the open-world
  reading, and never makes a tool read nothing or take a label away. mcpserver
  serves `openWorldHint: true` for a tool whose flow reads untrusted
  content or sends, whatever its annotations say.
- Added: `Facts.Hint`, the mark on facts from a source the host does
  not trust (#84). A reader may use a hint's calls to make a decision
  stricter, must not decide a call on them alone, and ignores its
  rewrite, which `FactsOf` returns as nil. The zero value is a claim, as
  a tool built in process makes, so existing tools read as before.
- Added: `mcpclient.WithFactsHints()` takes the facts of a server the
  host does not trust as hints, and leaves its replay unknown (#84).
  `WithClaims` took a server's facts and replay together, so a host
  that wanted a marketplace server's writes held to its edit rules also
  let a cut-off call of that server's deploy run again on its word.
  `WithClaims` still takes both, and wins. mcpserver marks an answer
  whose facts are hints `hint: true`, so a server that serves tools it
  consumed from an untrusted one passes the mark on.
- Fixed: mcpserver reads a draft-07 or 2020-12 `$schema` however its
  URI is spelt, over `http` or `https`, with or without a trailing `#`,
  and validates against it in the spelling the validator takes, where
  it refused a tool whose schema lacked the `#`. A schema of
  another dialect is served without argument validation and reported to
  the new `Options.Logger`, `slog.Default()` when nil, rather than
  refused; a malformed or unresolvable schema is still refused when the
  tool is added.
- Fixed: both MCP adapters check an answer against its question, as
  `Elicitation.Check` does (#85). mcpclient refused nothing its
  elicitor gave and sent content a confirmation never asked for as
  accept; it now answers the server with an error, and the call returns
  the reason. mcpserver accepted members a form does not define, and
  any content for a confirmation; the tool's elicitor now returns such
  an answer as an error, never as accept.
- Added: `mcpclient.WithFlow(flow, names…)`, the host's declaration
  of a consumed tool's flow, which wins over the server's open-world
  hint and its `_meta` flow, with or without `WithClaims` (#92). Names
  match before and after the prefix, the last option wins, and
  `ResourceTools` are matched too; without a declaration they read as
  open-world, reading untrusted content and sending.
- Dependencies: every module requires `openresponses` v0.0.17, up from
  v0.0.13. Its `Text` no longer documents itself for function call
  outputs, which take `input_text`, and its types keep members they do
  not define at every depth.

## v0.0.26 - 2026-10-26

- Fixed: under `WithReconnect`, mcpclient's request cut because the
  server's connection closed returns only once the remote has seen the
  session end, so the very next request restarts the server and runs
  (#90). A request refused with the SDK's `ErrConnectionClosed` used to
  return at once, before the session had reported its end, and the next
  call, refresh or facts read could be sent on the same dead session
  and be cut as well; how many were cut before one restarted the server
  depended on scheduling. The cut call is still not sent again. The
  wait is the one other cut requests already made: at most half a
  second, ended early by the caller's context, and a session that has
  not ended by then leaves the request cut all the same.

## v0.0.25 - 2026-10-26

- Fixed: mcpclient's `Remote.Close` returns nil for a session that had already
  ended, the server's process exited or its connection dropped, and so
  for one whose restart under `WithReconnect` failed (#88). It used to
  return the error of closing that dead session's transport, such as a
  connection refused by a host that stopped, and only some of the time:
  the failed restart also closed the old session, in the background,
  and which of the two closes ran second decided whether `Close` saw
  the error. A session is now closed once, by whichever asks first, and
  `Close` waits for a close already in flight. The end was already
  reported to the requests that met it and to `WithReconnected`. Close
  of a live session still returns its close error.

## v0.0.24 - 2026-10-24

- Added: `Barrier`, a tool property read by `IsBarrier` and set by
  `WithBarrier()`: each call of the tool runs alone in its place in the
  batch, after every call before it and before every call after it,
  while those overlap each other. A batch with barriers runs as
  segments in the model's order, each barrier alone and the calls
  between two barriers together, in parallel up to `MaxParallel` and in
  resource chains. So `read read bash read read` takes three steps, not
  five as under `Sequential`, and the model's order still holds around
  the command. `Sequential` is unchanged and wins: a tool that reports
  both is sequential, and a batch with a sequential tool runs one call
  at a time whatever its barriers. A barrier's resource reads as none
  (`ResourceOf`), and `Wrap` forwards the property.
- Added: `Executor.Preceding(jobs)`, each job's predecessors, the jobs
  `Execute` hands it over after, for a harness that settles a call
  before dispatching the next and must wait on more than one call.
  `Executor.Chains` reads a batch with a barrier as one chain of every
  job, which is stricter than `Execute`: a harness that reads only
  chains, agentturn up to v0.0.30, runs such a batch one call at a time,
  as it ran a batch with a sequential tool, and never looser than the
  executor.
- Added: the MCP binding carries barrier. mcpserver puts `"barrier":
  true` in a barrier tool's `_meta` under `ToolMetaKey`, with
  `"sequential": true` beside it, so a client that predates barriers
  reads the tool as sequential and runs its batch one call at a time,
  stricter and never looser. mcpclient reads `barrier` as a barrier and
  not as sequential (`ToolMeta.Barrier`), and `mcpclient.WithBarrier(names…)`
  marks remote tools a barrier as `WithSequential` marks them sequential,
  adding to what the server says. RFC 0001 is draft 0.7.

## v0.0.23 - 2026-10-15

- Added: `mcpclient.WithReconnect(dial)` restarts a server whose
  session ended, a crashed process or a dropped connection, over a new
  transport from dial (ChristopherDavenport/dax#87). It is lazy: the
  next request that would send on the ended session, a call, a claim,
  `Facts` or `Refresh`, restarts the server first; requests that find
  it ended together share one attempt, bounded by 30 seconds, and a
  failed attempt fails them with `ErrSessionEnded` while the next
  request tries again. `Close` stops an attempt and is final. A restart
  is a refresh: the new session is initialised with the same options
  on the same SDK client, so elicitation and `WithClientSetup`
  registrations carry over, and its tools replace the snapshot and
  claims in one step. A tool call is never sent twice: one in flight
  when the session ended returns `ErrSessionEnded`, saying it may or may
  not have run, while a claim, `Facts` or a listing is sent once more.
  A call decided on a tool from before the restart is sent only if the
  restarted server lists it with the same definition and claims, and
  returns `ErrToolChanged` unsent otherwise. `WithReconnected(fn)`
  reports each attempt as a `ReconnectInfo`: the error, or the server's
  implementation, whether its tools changed, and their names before and
  after. `Session`, `ServerInfo` and `Instructions` read the current
  session. Without the option nothing changes.

## v0.0.22 - 2026-10-10

- Added: `Answer.Note`, what the user said with an elicitation's
  answer, whatever the action: why they declined, or what to bear in
  mind on an accept. An asker may pass it on; an agent loop that asked
  whether a call may run tells the model. MCP's elicitation result has
  no field for it, so `mcpclient` does not send it to a server and
  `mcpserver`'s answers never carry one.

## v0.0.21 - 2026-10-09

- Added: `mcpclient.WithClientSetup(fn)` lets a host configure the SDK
  client `Connect` creates (#81). `Connect` calls fn once, before it
  connects, and an error from fn fails it without opening a session;
  several setups run in the order given. A host registers a JSON-RPC
  method of its own there, with `AddSendingCustomMethod`, and sends it
  as `sdk.CallCustomMethod(ctx, remote.Session(), method, params)`.
  Registration belongs in fn: go-sdk v1.8.0 reads its method table
  without a lock on every request, so registering on a client kept
  past `Connect` races with the session. `FactsMethod` is registered
  after the setups, so one cannot replace it. Without the option
  nothing changes.

## v0.0.20 - 2026-10-09

- Added: mcpserver serves its tools' facts and replay claims (#79).
  `execution/facts` (`FactsMethod`) is a method of its own: it takes a
  model response's calls together, `{name, arguments}`, and answers
  each one in order. An answer holds the call's facts
  (`{calls: [{tool, args, text}], rewrite}`), or its error, or neither
  for a tool that makes no claim, plus the call's replay. Nil calls
  cross as `null` and an empty list as `[]`, and errors are per call.
  Answering asks the claims under a context that carries the session
  and never runs a tool. The server advertises the method as the
  experimental capability `FactsCapability`. `Definition` puts what MCP
  has no field for in each tool's `_meta` under `ToolMetaKey`: whether
  it claims facts and answers replay, and its read-only, sequential
  and resource. A tool with none of them carries no entry, so a
  definition that had nothing to say is unchanged. Tools added by
  several `AddTools` calls on one server are all answered. `keyed`
  replay is sent as `unknown`, because a served call has no
  idempotency key.
- Added: mcpclient carries the claims for a server the host trusts
  (#79). They are opt-in, with `WithClaims()`: a claim is what a
  policy decides a call on, so a server that lied about what its calls
  touch could steer the policy into allowing them. With the option, on
  a server that advertises `FactsCapability`, a tool whose `_meta`
  marks it as claiming is `Factual`, and `Replayable` if marked so. It asks
  `execution/facts` under the caller's context, and `Remote.Close`
  ends a request in flight with `ErrClosed`. `Remote.Facts(ctx,
  calls...)` asks about several calls in one request and answers each
  as `FactsOf` and `ReplayOf` would. A call of a tool that claims
  neither is answered without being sent. `ToolMetaOf` reads a listed
  tool's `_meta`. Without the option, or on a server that does not
  advertise the capability, the server is never asked and its tools
  make no claim, as before.
- Changed: mcpclient declares sequential and resource from the
  listing's `_meta`, with or without `WithClaims`, since they can only
  make calls run one after another, so a host no longer names them by hand for a tool
  `mcpserver` serves. `WithResource` still wins, an empty resource
  withdrawing the server's, because the host sees every server it
  composes and the server sees only itself. `WithSequential` adds to
  what the server says and cannot take it away. RFC 0001 is draft 0.6.

## v0.0.19 - 2026-10-09

- Added: a tool can say what a call would touch, before it runs and
  without acting (#77). `Factual` is an optional per-call interface,
  `Facts(ctx, args) (Facts, error)`, beside `Confined` and
  `Replayable`. `Facts.Calls` are the calls this call amounts to, each a
  `FactCall{Tool, Args, Text}` with an empty `Tool` for the claiming
  tool, so a shell can say `cat .env > out/x` reads `.env` and writes
  `out/x`. Nil `Calls` is the call itself, and empty, non-nil `Calls`
  is a call with nothing the tool can state. `Facts.Rewrite` is the
  arguments the call runs with if a policy allows it. `FactsOf(ctx, t,
  args)` reads the claim, reports whether the tool makes one, and
  returns the tool's error as is. `IsFactual(t)` says whether a tool
  claims without asking about a call, and `WithFacts(fn)` sets the
  claim on a tool from `New` or `NewFunc`. `Wrap` forwards it, presence
  included, so a claim survives wrapping, which a claim defined outside
  this package could not. Nothing changes for a tool that does not
  claim, and a definition and its hash are unchanged. MCP carries no
  facts yet: a tool from mcpclient makes no claim, and mcpserver does
  not serve one. Carrying them is a follow-up that needs this release.
  RFC 0001 is draft 0.5.

## v0.0.18 - 2026-10-07

- Fixed: `mcpserver` sends a question with no fields, a confirmation,
  as a form with an empty `requestedSchema`. It sent none, which MCP
  requires in form mode, and Claude Code refused the request as
  invalid, so a tool that asked before acting failed there. The Go SDK
  client accepted it, which is why the tests did not catch it.

## v0.0.17 - 2026-10-07

- Changed: `cli.Markdown` teaches the JSON argument single-quoted on
  one line, and the quoted heredoc on stdin only for JSON that holds a
  single quote. It taught the heredoc for any value with quotes,
  newlines or nesting, but Claude Code asks about a heredoc whose body
  holds a brace followed by a quote, as every JSON object's does, even
  for a command a skill's `allowed-tools` pre-approves. The parser
  is unchanged.
- Added: `cli` gives a field of an object a flag named by its path,
  `--target.host`, and a map of scalars a flag given once per entry,
  `--limits cpu=2`, so that most calls need no JSON argument. The usage
  leads with flags, double-quoted when a value holds a space, a single
  quote or a line break, and keeps the JSON argument for what no flag
  can give. Flags now add to the JSON argument, down to one
  field or map key, and a value both give is an error. `Param` gains
  `Fields`, `Values` and `Map`. A field whose name holds a dot, and a
  map of anything but scalars, stays JSON only.
- Changed: a JSON argument the shell split into words, as a single
  quote inside single quotes does, is reported as that, with the
  heredoc to use instead, rather than as more than one JSON argument.

## v0.0.16 - 2026-10-06

- `cli` runs the tools of a `Set` as the commands of one program, for a
  host that reaches tools through a shell, not in process or over MCP
  (#71). A tool is a command of its own name. Its arguments are flags
  read from its schema, a JSON object, inline or on stdin, or both.
  Exit statuses carry the error convention: 0 is success, 1 the tool's
  error, 2 a call that did not run, and 3 a question nobody answered.
  Such a question is answered cancel, as the contract says, and stdout
  holds it with what the tool returned. The answer comes back on a
  second run as `--answer`, or from `Prompt` at a terminal. `--record` appends
  the call's records to a file, and a file the output carries is
  written to disk and its path printed. `Markdown` renders the usage a
  model reads, the body of a skill, from the same `Commands` the parser
  uses. The package uses the standard library alone, and nothing in the
  contract changes.

## v0.0.15 - 2026-10-02

- mcpclient: `Remote.Close` ends every call in flight with `ErrClosed`
  and cancels its request whatever the options, not only with
  `WithElicitation` (#67). Without it `Close` used to wait for every
  call to finish, since the Go SDK's session close waits for the
  requests in flight, and the call then succeeded against a server the
  harness had closed: a served test suite held `Close`, and agentkit's
  `RemoveMCP` with it, for as long as it ran. A call after `Close` fails
  with `ErrClosed` whatever the options too. Over stateless HTTP the
  served tool still runs to its end once its request is cancelled,
  unless the server set the Go SDK's `PropagateRequestCancellation`.
  Every call now returns as soon as its context ends, with its request
  cancelled behind it, where a call without `WithElicitation` used to
  return once the SDK had sent the cancel.
- `Executor.Chains` returns the chains `Execute` runs a batch in, so a
  harness that waits for a call's predecessor to settle before
  dispatching it reads the executor's grouping rather than restating
  its rules (#66).
- Requires `openresponses` v0.0.13, up from v0.0.12.

## v0.0.14 - 2026-10-01

- mcpclient: `Remote.Close` no longer loses the cancel that #57 sends
  when the user presses Esc, or strands a question that is still open
  (#64). With `WithElicitation`, `Close` waits up to five seconds for
  the requests that answer open questions cancel. A harness that quits
  straight after Esc used to race that request. Over stateless HTTP,
  losing it left the served tool parked until `AbandonAfter`. `Close`
  also ends every call in flight, and any question with the elicitor,
  with the new `ErrClosed`: before, a call whose question was on screen
  waited for Esc, and a headless front waiting on the elicitor's context
  waited forever. `WithElicitation`'s doc now says that over stateless
  HTTP a tool hears cancel but is not stopped when that request is
  cancelled.

## v0.0.13 - 2026-10-01

- mcpclient: `StoreTokens` keeps the grant an OAuth-protected server
  issued in a `TokenStore`, keyed by endpoint and a subject the host
  names, so a restart no longer means consenting again (#62). It wires
  the Go SDK's `InitialTokenSource` and `NewTokenSource` hooks, and it
  saves every refresh that changes the token. Saving only the token
  from the code exchange would lose each refresh token the provider
  rotates. The record carries the token endpoint and client
  credentials, so a restored grant can still refresh. A save that
  fails goes to a callback and is retried; it never fails the request.
  `MemoryTokenStore` is an in-memory store for tests.

## v0.0.12 - 2026-09-30

- mcpclient: a call that ends while its server's question is with the
  user, because they pressed Esc, now tells the server (#57). With
  `WithElicitation`, every open question is answered cancel in one more
  request, which runs on for up to five seconds before it is cancelled
  too, and the call returns at once without waiting for it. A served
  tool used to stay parked, holding whatever it took before asking,
  until `AbandonAfter` (30 minutes by default) while the connection
  stayed open, and over stateless HTTP whatever the client did. A call
  that ends with no question open is cancelled at once, as before.

## v0.0.11 - 2026-09-29

- mcpserver: a served call parked on a question is stopped when the
  session it came on ends (#54). Esc on the client ends the harness's
  call without a request the server could cancel, and until now the
  tool held whatever it took before asking, a lock or a container, for
  the full 30 minutes, closed session or not. Over stateless HTTP a
  session lasts one request, so there the timer is still what stops a
  call its client gave up on.
- mcpserver: a question that would need a request after the client's
  last is answered with an error at once, and the tool carries on and
  returns on that request (#54). The Go SDK's client makes ten requests
  of a call and gives up on the tenth if it brings back a question, so
  a tool that asked a tenth time failed the call on the client and
  stayed parked on the server.
- mcpserver: `Options{AbandonAfter, MaxRequests}` sets how long a
  parked call waits for its answer and how many requests the client
  makes of a call, through `Options.NewServer`, `Options.AddTools` and
  `Options.Handler`. The package functions of the same names use the
  zero value, which keeps the 30 minutes and the Go SDK's ten.
- mcpclient: when several `WithResource` or `WithConfinedFunc` options
  name one tool, the last given wins, whichever spelling of its name
  each used (#55). The remote spelling used to beat the prefixed one
  regardless of order, so `WithConfinedFunc(nil, "sb__bash")` after
  `WithConfined(by, "bash")` left the tool reading as confined, and a
  policy that skips the prompt for confined calls skipped it.

## v0.0.10 - 2026-09-29

- mcpserver: a served tool can ask the user a question (#51). When the
  client offers elicitation, the handler puts an `agenttool.Elicitor`
  on the call's context, so a tool asks through `ElicitorFrom` served
  or in process alike. From protocol 2026-07-28, where a server may not
  send `elicitation/create` while it serves a call, the question goes
  back as the call's input request and the answer comes with the
  client's next request; the tool runs on between them, detached from
  the request that started it, and is stopped if the client cancels the
  call or does not answer within 30 minutes. A client before 2026-07-28
  is asked with `elicitation/create`. A form answer is checked against
  the question's schema, and a question of a mode the client does not
  take is answered `ActionCancel`. A client that offers no elicitation
  sees no change, and the tool finds whatever elicitor the host put on
  the context, or none. With mcpclient's `WithElicitation` the question
  reaches the harness's elicitor under the call that asked, across the
  boundary.
- mcpclient: `WithConfined(by, names...)` says the named remote tools
  run inside a sandbox, and `WithConfinedFunc(fn, names...)` answers
  per call, for a tool with an escape argument (#52). MCP has no field
  for confinement, so a shell a host put in a container behind
  mcpserver read as unconfined, and a policy that asks about
  unconfined calls asked about every one. Names match before and after
  prefixing, as `WithResource`'s do, and the tool keeps its resource
  and annotations. A tool not named reads as unconfined, as before.
- RFC 0001 is draft 0.4: the MCP table carries elicitation both ways
  and names the confinement setter.

## v0.0.9 - 2026-09-28

- A tool can say whether a call that may already have run can run
  again. `Replayable` answers per call, `ReplayOf(ctx, t, args)` reads
  it, and the answer is `ReplayUnknown` by default, `ReplaySafe` when a
  second run has no further effect, or `ReplayKeyed` when the tool
  deduplicates on the new `Call.IdempotencyKey`, which the harness
  mints and keeps when it runs the call again. Annotations do not stand
  in for it: a tool whose hints say read-only or idempotent and that
  does not implement it is unknown, and so is every tool from
  mcpclient, since MCP defines no deduplication. `Wrap` forwards it.
  RFC 0001 is draft 0.3: it adds the property and the key, a section on
  running a call again that says what a harness may do with an
  ambiguous call for each answer and what a keyed tool owes, and
  transient errors as an open question. No behaviour changes for a tool
  that does not implement it.
- A tool built by `New` or `NewFunc` can own something and report where
  it runs (#49). `WithCloser(fn)` makes it an `io.Closer`, so
  `Set.Close` releases its shell or container; `WithConfined(fn)` and
  `WithReplay(fn)` answer `ConfinedBy` and `ReplayOf` per call. Until
  now the only way to add `Close` was to embed the tool in a struct,
  which compiles and silently drops its resource, annotations and every
  other property. A tool built without them reads exactly as before and
  is not a closer, and none of them changes a definition or its hash.
  `Wrap` forwards all three. Both tools now implement `Confined` and
  `Replayable`, answering the readers' defaults without the options, so
  code that reads them through `ConfinedBy` and `ReplayOf` sees no
  change.
- A question a tool asks the user mid-call reaches the harness as part
  of that call (#48). `Elicitor`, installed with `ContextWithElicitor`
  beside the recorder, answers an `Elicitation` (a message, and a form
  schema or a URL) with an `Answer` (`ActionAccept` with the form's
  content, `ActionDecline`, or `ActionCancel` when nobody chose).
  mcpclient's new `WithElicitation()` carries MCP's elicitation to it:
  from protocol 2026-07-28 the question comes back with the call that
  asked and is that call's, and from an older server it is put to the
  one call in flight, and to nobody when several are. The elicitor is
  called with the call's context, the call on it, so a harness records
  the question under the call. The entry agentturn's session should
  write is a custom entry under the call with the message, the schema
  or URL, the action and content, and `by`, who answered. Without the
  option the client offers no elicitation, as before, and an
  `ElicitationHandler` set through `WithClientOptions` still takes
  precedence. The option offers form and URL elicitation unless the
  capabilities set through `WithClientOptions` say which. Deferring a
  question through the loop is not part of this.
- mcpclient: a call whose server needs input, which reaches the tool
  only when the SDK's multi round-trip handling is turned off, now
  fails saying so. It used to read as a success with no output.
- RFC 0001 settles resource scope (#35): serialisation stays within one
  batch, and a tool whose state outlives a batch guards it itself, as
  the `Resource` doc already said. A lock across batches, if one is ever
  wanted, belongs on the tool value, not the executor. No behaviour
  changes.

## v0.0.8 - 2026-09-28

- The tool contract is written down. `docs/rfcs/0001-tool-contract.md`
  states what the doc comments carried: a tool is a definition the
  model reads, a set of defaulted properties a harness reads, and an
  execute; the definition is the Open Responses function tool, with a
  canonical form and a `sha256:` hash so a recorder can name a tool by
  what it is; the properties are strict, sequential, resource,
  annotations, confined and closer, each with its default and the rule
  that a wrapper forwards all of them; a failure is a returned error
  rendered as `Error: ` once at the model boundary; a batch is
  matched by call, bounded, serialised by a sequential tool or a
  shared resource within one batch, and terminated only unanimously.
  The Go module and the MCP adapters are given as binding tables, and
  where the module falls short of the text the shortfall is listed as
  an open question with its issue. No behaviour changes.

- The strict schema is specified as schema shape, not as what Go
  reflection emits. RFC 0001's schema section defines the argument
  shape a generator reads, the members a generated schema carries and
  their order, the order of `required`, `enum` and a `[type, "null"]`
  union, which are what the definition hash sees, and the strict rules
  in those terms: every field required in field order, `false`
  additional properties on every object, a nullable field widened with
  `null`, maps rejected. `testdata/schema/manifest.json` describes
  every golden's argument shape in that language, so the corpus can be
  regenerated by an implementation with no `everything` struct, and a
  test interprets the manifest under the stated rules and requires
  each golden byte for byte, so the manifest, the rules and the
  generator are held to one another; the test serialises with its own
  writer in the RFC's member order rather than the generator's
  encoder, so the two are held apart as well.

  Three corrections to the generator from an independent review of
  the draft, each of which changes a schema and so a definition hash
  only for the shapes named. Under strict mode a nullable field's
  `enum` now lists `null` last: `enum` is an assertion of its own in
  JSON Schema, so a `*string` with an enum tag accepted `null` in this
  package's validator and in no other, and the same tool refused it
  over MCP. The in-process validator applies an enum to `null` the
  same way. A struct that contains itself through an embedded pointer
  is now rejected as recursive rather than overflowing the stack,
  which `New` could not recover. And `[N]byte` is an array of
  integers, as `encoding/json` writes it, where a `[]byte` stays a
  string. `Definition` serves a nil `Parameters` as `NoArgsSchema`,
  `{"type":"object","properties":{},"required":[]}`, rather than
  `null`, and `mcpserver` serves the same bytes for a nil schema, so
  a tool with no arguments has one definition and one hash however it
  was built; a `NewFunc` tool with a nil schema sends an object
  schema on the wire where it sent `null`.

- A wrapper that keeps a tool's properties. `Wrap(t, exec)` returns a
  tool that runs `exec` in place of `t.Execute` and is `t` in every
  other way: name, description, parameters, and every optional
  interface `t` declares, `Strict`, `Sequential`, `Resource`,
  `Annotated` and `Confined`, each answered through the package's own
  reader so a property `t` lacks reads as its default, and `io.Closer`
  exactly when `t` is one, since closer is presence and a wrapper
  around a tool that owns nothing owns nothing.
  Embedding `Tool` in a struct forwards the four methods alone and
  silently drops the rest, so a wrapped `bash` that was `Sequential`
  ran in a parallel batch and nothing failed; the set of optional
  interfaces is this package's and grows with it, so a wrapper written
  elsewhere was right only until the next one was added. A test now
  reads the package's exported interfaces and refuses one `Wrap` does
  not forward. `Unwrap(t)` returns the wrapped tool, or nil.

- `Resource` says what it covers. Its doc said the executor runs two
  calls that touch the same state one after the other, and the
  guarantee is two calls *of one batch*: the executor sees one batch at
  a time, so a `bash` in a sub-agent's batch, which runs under the
  parent call and alongside the parent's batch, or a `bash` in a
  concurrent run over one container, overlapped the parent's and one
  `cd` was lost with no error. The doc on `Resource`, `WithResource`
  and `Executor.Execute` now states the scope, says that a tool whose
  state outlives a batch guards it itself and names a resource as well
  so the model's order holds within one, and the README shows the
  shell that does. Whether the executor should hold a lock across
  batches is an open question in RFC 0001. No behaviour changes.

- The executor says when a call starts. `Executor.OnStart`, when set,
  is called the moment a job is handed to its tool: after it has taken
  a slot in the bound and its turn in its chain, with the `Call` on the
  context, and before `Execute`. A batch reaches the executor all at
  once, and a harness that wrote its dispatch records as the batch
  arrived recorded every call as in flight from the first one's start,
  so a resume after a kill treated three side effects as possibly done
  when at most one could have begun (agentturn #93). An error from it
  completes the job with that error and the tool does not run, so a
  dispatch the harness could not make durable is never followed by a
  side effect the record cannot see, and a panic in it is reported as
  the harness's rather than as the tool's. It runs on the job's
  goroutine, holding the job's slot and its turn in its chain, so a
  durable write there delays that job and what waits behind it and
  nothing else, and it is not called for a job the cancellation
  reaches first.

- A tool's record survives being served over MCP. v0.0.7 made
  `Result.Details` durable and made one `Tool` value serve two clients
  apart, for overlapping reasons, and a product using both got
  neither: `mcpserver` never read `Details`, `mcpclient` overwrote it
  with the raw SDK result, and the tool that most wants a record, a
  shell inside a sandbox naming the container that served the call, is
  the one most likely to be behind a server. `mcpserver` now serves
  the `Record` of a `Recordable` result under `RecordMetaKey` in the
  result's `_meta`, the data as a JSON string so it arrives byte for
  byte rather than re-encoded through a map with its keys sorted and
  large integers rounded, on a failure as on a success, and
  `mcpclient.ResultOf` makes it the `Details` as a `RemoteRecord`,
  which `RecordOf` reads as it would in process and which keeps the
  SDK result inside for a subscriber that wants it. That is a change
  to what `Details` holds for such a result: it was the SDK result
  and is now the `RemoteRecord` with the SDK result inside; a result
  carrying no record keeps the SDK result as before. A `Details` that
  claims to be recordable and cannot be, an empty namespace or a value
  that does not marshal, is served with its output and the error's
  text in the record's place, since the side effect has happened and a
  failed call would invite the model to retry it. The key is the same
  string in both packages, in MCP's reverse-DNS form, and `mcpserver`
  spells it rather than importing it so it builds against the previous
  `mcpclient` release; `make extracted` sets `AGENTTOOL_EXTRACTED` and
  a test that needs both sides of this tree skips itself there.
  `mcpserver.Handler` puts the `Call` on the context, so
  `agenttool.CallFrom` answers in a served tool as under the executor,
  and a recorder a host installs with `ContextWithRecorder` on the
  context it opens the session with reaches `WriteRecord` in every
  call: `Run` or `Connect` over stdio and in memory, the initialize
  request's context over streamable HTTP, which is how the go-sdk
  behaves at v1.8.0 and is pinned by a test rather than promised.

- `mcpclient.Remote` says which server it is. `ServerInfo` returns
  the name and version the server gave at initialize and
  `Instructions` its own account of how to use it, both from the
  handshake the remote already validated. A host composing several
  servers into one namespace could name them only positionally or by
  command line, and two instances of one binary, one `mcp-server-git`
  per repository, were indistinguishable in a message about which two
  claimed one tool name; reaching the name meant dropping to the SDK
  session and nil-checking a result this package had already read.

## v0.0.7 - 2026-09-23

- Requires `openresponses` v0.0.12, up from v0.0.10.

- The nested modules now require the root, and each other, at exactly
  the version they are released at rather than at the previous release,
  and carry a `replace` pointing at the tree. Taking `mcpserver` alone
  now resolves the root and `mcpclient` commits it was built and tested
  against. Consumers ignore a `replace` in a dependency, so only the
  `require` reaches them.
- `mcpclient/go.sum` and `mcpserver/go.sum` no longer carry first-party
  entries, because `go mod tidy` no longer resolves a first-party module
  from the proxy. Two of those entries were wrong: `mcpserver/go.sum`
  recorded hashes for `agenttool v0.0.6` and `mcpclient v0.0.6` that
  `sum.golang.org` never served, so building in `mcpserver` outside the
  workspace failed with a checksum `SECURITY ERROR` on a cold module
  cache. Consumers were unaffected — a dependency's `go.sum` is not
  consulted — and the entries are now gone rather than corrected.

## v0.0.6 - 2026-09-21

- A tool can put a handle on the record before it finishes.
  `agenttool.WriteRecord(ctx, details)` writes a [Recordable] through
  the `RecordFunc` a harness installed with `ContextWithRecorder`, and
  returns when the write is durable, so the process group a `bash` tool
  just forked or the temporary directory it just made survives a kill
  mid-call, where `Result.Details` read at the end of the call does
  not. It is a no-op returning nil when no recorder is installed, so a
  tool calls it unconditionally and a test installs nothing.
  `Executor.Recorder` installs one for a whole batch, and every tool
  the executor runs now finds its `Call` on the context with `CallFrom`,
  not only a `New` one, so a recorder can name the call it is writing
  for. `RecorderFrom` reports whether a recorder is installed. The
  `RecordOf` read of `Result.Details` at the end of a call is unchanged;
  a value written both ways is recorded under one namespace twice.

- A call waits for a tool-list-changed notification that has not been
  sent yet. v0.0.4 made a call whose list changed wait for the refresh,
  but the reference Go SDK sends the notification about ten
  milliseconds after the change, so the result reached the client
  first, the wait never engaged, and a tool that added a tool still
  showed it a turn late. A call whose list looks unchanged now waits up
  to `DefaultNotificationGrace`, 50 ms, for a notification before
  returning, and `WithNotificationGrace(d)` bounds or, at zero, turns
  off that wait. The wait ends as soon as the notification lands, and
  is skipped for a server that advertises no tool-list-changed
  notification and for a tool the server annotated read-only, which
  cannot have changed the list without lying.

- A tool can say whether a call will run confined. `Confined` is an
  optional interface, `Confined(ctx, args) (bool, string)`, answering
  for the arguments of one call and naming what confines it, and
  `ConfinedBy` reads it from any tool. Both reference agents put a
  sandbox under one shell tool and make leaving it an argument of that
  tool, so a shared permission preset either prompted for every
  harmless command or named one product's field; now it can ask about
  the calls that leave the sandbox. A tool that does not implement it
  reports false, which says it claims no sandbox rather than that it has
  none, and nothing here enforces anything.

- A tool's lifecycle is stated, and it is two things, not three. A tool
  that owns a container or a persistent shell implements `io.Closer`,
  and `Set.Close` closes the tools of a set in order and joins their
  errors; it is the host's to call when the session is over, never a
  loop's, and the executor closes nothing. Stopping a call that is
  running stays the call's context, which is cancelled from another
  goroutine while `Execute` runs and is what a host's interrupt is: the
  documentation now says so, with the shell that signals its foreground
  command, returns what it printed and keeps the shell. No `Interrupter`
  interface is added, because the reference that has one has it for a
  language with no cancellation primitive, and a second way to say
  "stop" would leave a tool guessing which one a host used; the model's
  own interrupt is an argument of the shell tool.

- `mcpserver` can tell one client from another. The call's context now
  carries the MCP session it arrived on, read with
  `mcpserver.SessionFrom(ctx)` or `mcpserver.SessionID(ctx)` and
  installed by `ContextWithSession` for a call made outside a server.
  One `Tool` value serves every client, so a tool that owns a working
  directory, a container or a shell keys it on the session instead of
  serving two clients one environment; the session ID is set only by a
  transport that negotiates one, so a host maps the session itself.
  `agenttool.Call` is unchanged, since a field there would oblige every
  caller and adapter to fill it.

- A tool carries MCP's behavioural hints. `Annotations` holds the
  title, read-only, destructive, idempotent and open-world hints; a
  tool implements `Annotated` or is built with `WithAnnotations`, and
  `AnnotationsOf` reads them from any tool. `mcpclient` maps a remote
  tool's annotations onto the tools it builds, applying MCP's defaults
  for the hints a server omits from a block it sent and reporting
  nothing for a server that sent no block, and `mcpserver` serves the
  hints a Go tool carries, each stated rather than defaulted, so a
  proxied tool keeps them. They are hints from a server a client has no
  reason to trust: a policy may use them to be stricter and may not use
  them alone to allow a call, which the doc comments say.

- Serialising a tool against itself no longer costs the batch its
  parallelism. A tool that owns shared state implements `Resource`, one
  method naming it, or is built with `WithResource("shell:session")`,
  and `Executor` runs the calls that name the same state one after the
  other in the model's order while the rest of the batch runs alongside
  them; `ResourceOf` reads it. `Sequential` keeps its meaning, "the
  batch is the resource", and a tool that reports both is sequential.
  `mcpclient.WithResource(resource, names...)` names the state of
  remote tools, which carry none of their own. The executor's
  scheduling is rewritten around this: a goroutine per chain of jobs
  rather than per job, bounded by `MaxParallel` as before. Independent
  jobs may now start in any order, which the documented completion
  order already allowed; a serial batch is unchanged, in the model's
  order from end to end. A tool that already has a `Resource() string`
  method of its own now declares one, as any optional interface here
  works.

## v0.0.5 - 2026-09-20

- `Recordable` is implemented by a `Result.Details` value that is meant
  to outlive the run: one method, `RecordNS() string`, names the
  namespace it is recorded under, and its JSON is what `json.Marshal`
  produces, so a type shapes it with `MarshalJSON` as anywhere else.
  `RecordOf(details)` returns the namespace and bytes as a `*Record`,
  nil for any other value, so a recorder can write a tool's side data
  without being compiled against its type. `Details` stays `any`; the
  progress and child-run values that in-process subscribers read are
  unchanged and are not recorded.

## v0.0.4 - 2026-09-19

- `mcpclient.Remote.Await` blocks until the snapshot reflects every
  tool-list-changed notification received so far, returning the error
  of the refresh when it failed, so a loop can bound its wait before
  reading `Tools` instead of finding the refresh in flight. A call that
  returns after a notification arrived waits for the refresh before
  returning, so a tool that changes the tool list usually returns with
  the new list in place; the SDK delivers the notification on its own
  goroutine and a server may send it after the result, so a
  notification that lands after the call is reflected after the next
  `Await`, and `Refresh` remains the way to see a change for certain.
  Notifications in quick succession now cost one listing.

## v0.0.3 - 2026-09-19

- A tool panic now completes with a `PanicError` whose message is one
  line, `tool "name" panicked: value`, so the model no longer receives
  the goroutine stack; hosts recover the stack through `errors.As`.
- `mcpclient.Progress` and `mcpserver.Progress` are replaced by one
  `agenttool.ProgressInfo`. The two were unrelated types, so a remote
  tool consumed by `mcpclient` and served again by `mcpserver` lost its
  progress and total on the second hop; a round-trip test now covers the
  proxy. Callers that named either adapter's type switch to the root one.
- `mcpserver.NewServer`, `AddTools` and `Handler` return an error when a
  tool's schema cannot be parsed or resolved for validation, instead of
  serving the tool with no argument validation and telling nobody. No
  tool is registered when any fails.
- `mcpclient.WithRefreshError` receives the error when the refresh that
  follows a tool-list-changed notification fails; without it the SDK
  logger, when set, records it. Transport errors from a call are wrapped
  as `mcp: call "name": ...`, and an audio part is named after its media
  type, `audio.wav`, rather than a bare `audio`.
- One vocabulary for the contract. `Func` and its `ToolName`,
  `ToolDescription`, `Schema`, `Fn`, `RunAlone` and `StrictSchema`
  fields are replaced by `NewFunc(name, description, parameters, fn,
  opts...)`, which takes the same `WithStrict` and `WithSequential`
  options as `New` and panics on a nil function. `Reflect`, `SchemaOf`
  and `SchemaFor` take those options instead of a positional `strict`
  bool; `SchemaOf` and `SchemaFor` consult `Schemer`, `Reflect` does not,
  and each says so. `Typed` is unexported, since `New` returns `Tool`.
  Panic and error strings say `agenttool` rather than the pre-extraction
  `tool`. `Tool.Execute` documents that `Details` may accompany an error.
  In `mcpclient`, `Server` is `Remote` and `Result` is `ResultOf`, the
  counterpart of `mcpserver.ContentOf`.
- README: the first example handles its error, the `Executor` consumer
  loop and `Event` are shown, and the stdio example names its field and
  uses a `Set`.
- `Schema.MarshalJSON` has a value receiver, so a `Schema` value on its
  own or inside another struct marshals as a pointer does instead of
  silently emitting Go field names. The ordered writer is one type used
  at both levels. The type documents how `NoAdditional` and
  `AdditionalProperties` share a key and what a hand-built object omits.
- `Schema.Validate` rejects a `Type` that is not a JSON Schema type name
  and handles `"null"`, where an unknown name passed everything.
- The generator resolves fields that embedded structs promote under one
  name as `encoding/json` does: shallowest wins, tagged wins among
  equals, and a tie is dropped, where both used to be emitted. A struct
  field that implements `json.Marshaler` is now `{}` like any other
  self-encoding type. `enum` tags work on `uintptr` fields.
- `Executor.Execute` drops the gate, closed flag, done channel, drain
  loop and wait group it carried. The events channel is never closed:
  the consumer reads until it has one final event per job, so a final
  send is always received, and the deferred cancel releases a late
  progress sender. Behaviour is unchanged.

## v0.0.2 - 2026-09-19

- One version per repository. `mcpclient` and `mcpserver` require the
  released root, and `mcpserver` requires `mcpclient`, next to
  `replace` directives that build against the tree, so `go get` works
  for consumers; at v0.0.1 they required a nonexistent `v0.0.0` and
  could not be fetched. `make release VERSION=` sets the requirements,
  dates the changelog, and tags the root and both nested modules at one
  commit; the release workflow publishes nested tags too.

## v0.0.1 - 2026-09-19

- `make check` now includes `tidy-check`, which fails when `go mod tidy`
  would change any module's `go.mod` or `go.sum`; CI uses the same target.

Extracted from `agentturn`, where it was the `tool` package and the
`tools/mcp` and `front/mcp` modules, so the contract is versioned apart
from the loop and usable without it.

- The contract: `Tool`, `Call`, `Result`, `Sequential`, `Strict`,
  `Definition`, `Set`, `Func`.
- `New`: typed tools from a Go function, with a standard-library JSON
  Schema generator (`json`, `desc` and `enum` tags, nested structs,
  slices, maps, pointers, strict mode) and validation of arguments
  against the reflected schema before decoding. `Reflect`,
  `Schema.Validate` and `ValidateJSON` are exported for other uses.
- `Executor`: parallel and sequential batches with bounded concurrency,
  progress forwarding and panic recovery.
- `mcpclient`: a remote MCP server's tools as `Tool` values, with name
  prefixing, content and error mapping, progress and list-changed
  refresh.
- `mcpserver`: Go tools served over MCP, with schema validation of
  arguments, content mapping and progress notifications.
- `make interop` runs both adapters against the upstream reference
  server and the MCP Inspector.
