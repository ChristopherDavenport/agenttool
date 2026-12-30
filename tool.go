// Package agenttool is the tool contract for Go agents over Open
// Responses: what a tool is, how a typed Go function becomes one, how
// its JSON Schema is generated and validated, and how a batch of calls
// executes.
//
// The package imports openresponses and the standard library only, so a
// tool written with [New] can be handed to any loop that speaks Open
// Responses. agentturn is one such loop and depends on this module; the
// reverse never holds, and a test enforces the boundary. The MCP
// adapters, mcpclient and mcpserver, are nested modules that map to and
// from this contract.
//
//	type ReadFileArgs struct {
//		Path     string `json:"path" desc:"Absolute path to read"`
//		MaxBytes int    `json:"max_bytes,omitempty" desc:"Stop after this many bytes"`
//	}
//
//	var ReadFile = agenttool.New("read_file", "Read a file from disk",
//		func(ctx context.Context, a ReadFileArgs) (string, error) { ... })
//
// Errors returned from Execute become error outputs the model sees; a
// tool never encodes an error as normal content.
//
// Tasks, a call whose work goes on after it returns ([Task], [Tasks],
// [RunAsTask]), and events, things that happen with no call waiting
// ([EventOccurrence], [EventSource], [EventSink]), are experimental:
// they follow RFC 0002 (docs/rfcs/0002-tasks-and-events.md), which is a
// draft, and the API may change in a minor version.
package agenttool

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"github.com/ChristopherDavenport/openresponses"
)

// Tool is something the model can call. Name and Parameters become the
// function tool on the request; Execute runs one call. Everything else
// a tool declares is an optional interface, [Strict], [Sequential],
// [Barrier], [Resource], [CallResource], [Annotated], [Confined],
// [Replayable], [Factual] and [io.Closer], found by type assertion; a
// struct that embeds Tool forwards these four methods alone and drops
// all of those, so a tool that stands in for another is built with
// [Wrap].
type Tool interface {
	Name() string
	Description() string
	// Parameters is the JSON Schema of the arguments object. nil means
	// the tool takes no arguments.
	Parameters() json.RawMessage
	// Execute runs one call. On error the model sees the error and
	// Result.Output is ignored; Result.Details may still be set for
	// subscribers, as mcpclient does with the raw MCP result. The
	// context is the call's, and its cancellation is the host's
	// interrupt: a tool that owns a process stops it there and keeps
	// anything the tool value owns across calls, which [io.Closer]
	// releases.
	Execute(ctx context.Context, call Call) (Result, error)
}

// Call is one invocation of a tool.
type Call struct {
	// ID is the call_id of the function_call item.
	ID string
	// Args is the raw JSON arguments object as the model wrote it.
	Args json.RawMessage
	// IdempotencyKey names the logical operation this call is, for a
	// tool that deduplicates on it; see [ReplayKeyed]. The harness mints
	// it and keeps it the same when it runs this call again, and a new
	// call from the model, which has a new ID, gets a new key. It is
	// opaque, and it is not the ID: a call ID is unique within one
	// response, which is too narrow to deduplicate against a service
	// that outlives the session. Empty means the harness supplies none,
	// and a keyed tool then deduplicates nothing.
	IdempotencyKey string
	// OnUpdate, when set, receives progress before the final result. It
	// may be called from the tool's goroutine; the caller serialises it.
	OnUpdate func(Result)
}

// Update reports progress to the caller when it asked for it.
func (c Call) Update(r Result) {
	if c.OnUpdate != nil {
		c.OnUpdate(r)
	}
}

// Result is what a tool produced.
type Result struct {
	// Output is what the model sees.
	Output openresponses.FunctionCallOutputData
	// Details is app-only data for subscribers and fronts. It is never
	// sent to the model. A value that implements [Recordable] can also
	// be written to a session by a recorder that does not know its
	// type; see [RecordOf].
	Details any
	// Terminate hints that the loop should stop after this batch instead
	// of calling the model again. The loop honours it only when every
	// result in the batch sets it.
	Terminate bool
	// IsError reports that the call did not succeed, as MCP's isError
	// does. Output is still what the model is shown, and by convention
	// it begins "Error: "; the prefix is for the model and this flag is
	// what a program reads. A task that ends with such a result has
	// completed, not failed: failed is for a fault of the task itself.
	IsError bool
	// Task, when set, says the call's work goes on as a task: Output is
	// what the model reads now, and the call's real result is the
	// task's, which the harness delivers when the task ends. A tool sets
	// it only through [RunAsTask] or a [Tasks] on its context; see
	// RFC 0002.
	Task Task
}

// ProgressInfo, when set as the Details of a progress update, carries
// the numbers behind it: how far the tool is, out of how much, and a
// message. The fields mirror the MCP progress notification so the two
// adapters forward it in either direction; a tool with no numbers to
// report leaves Details unset and sends text alone.
type ProgressInfo struct {
	Progress float64
	Total    float64
	Message  string
}

// Recordable is implemented by a Details value that is meant to outlive
// the run. A recorder that does not know the type can still write it,
// as a namespaced JSON entry beside the call it came from, through
// [RecordOf]. RecordNS names the entry's namespace, "owner:kind" by
// convention, and must not be empty. The data is the value's JSON as
// json.Marshal produces it, so a type shapes it with MarshalJSON like
// anywhere else; a MarshalJSON on a pointer receiver applies only when
// Details holds the pointer. Details for in-process subscribers alone,
// such as [ProgressInfo] or a live handle, do not implement it and are
// not recorded.
type Recordable interface {
	RecordNS() string
}

// Record is the durable form of a [Recordable] Details value: the
// namespace and the JSON a recorder writes under it.
type Record struct {
	NS   string
	Data json.RawMessage
}

// RecordOf returns the record of details when it implements
// [Recordable], and nil when it is nil or any other value, which is not
// an error: most Details are for subscribers in the same process. An
// empty namespace or a value that does not marshal is an error.
func RecordOf(details any) (*Record, error) {
	rec, ok := details.(Recordable)
	if !ok {
		return nil, nil
	}
	ns := rec.RecordNS()
	if ns == "" {
		return nil, fmt.Errorf("agenttool: record %T: empty namespace", details)
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return nil, fmt.Errorf("agenttool: record %s: %w", ns, err)
	}
	return &Record{NS: ns, Data: data}, nil
}

// RecordFunc writes one record durably. A harness installs it with
// [ContextWithRecorder] so that a tool can put a handle on the record
// at the moment the side effect begins, rather than at the end of the
// call, which is where [RecordOf] reads Result.Details. It is called
// from the tool's goroutine, possibly more than once and possibly
// concurrently with another call's, so an implementation must be safe
// for concurrent use and must have written the record durably before it
// returns; that is the whole point of the seam. The error it returns
// reaches the tool, which decides whether a record it could not write
// fails the call.
//
// The call the record belongs to is on the context: a recorder reads it
// with [CallFrom], which [Executor] fills in for every tool it runs.
type RecordFunc func(ctx context.Context, rec *Record) error

type recorderKey struct{}

// ContextWithRecorder returns ctx carrying fn as the recorder that
// [WriteRecord] calls. A harness installs it around a tool call, per
// call, so the record it writes can be filed beside that call; a nil fn
// removes any recorder already on the context.
func ContextWithRecorder(ctx context.Context, fn RecordFunc) context.Context {
	return context.WithValue(ctx, recorderKey{}, fn)
}

// RecorderFrom returns the recorder on ctx, if any. A tool that would
// spend real work building its details can ask first; [WriteRecord]
// makes the same check.
func RecorderFrom(ctx context.Context) (RecordFunc, bool) {
	fn, ok := ctx.Value(recorderKey{}).(RecordFunc)
	return fn, ok && fn != nil
}

// WriteRecord writes details to the record now, through the recorder on
// ctx, and returns when the write is durable. It is what a tool calls
// during Execute for the handle to something it has just started: a
// process group after the fork, a temporary directory after the
// mkdir, a remote job ID once the server has answered. A tool that is
// killed mid-call leaves nothing behind otherwise, since Result.Details
// is read only when the call ends, and that is the one case where the
// handle is wanted.
//
// It is a no-op returning nil when no recorder is installed, so a tool
// can call it unconditionally and tests need to install nothing. The
// namespace and JSON are [RecordOf]'s, so a value written here and
// returned again as Result.Details is recorded under one namespace
// twice, the later write describing the call as it ended.
func WriteRecord(ctx context.Context, details Recordable) error {
	fn, ok := RecorderFrom(ctx)
	if !ok || details == nil {
		return nil
	}
	rec, err := RecordOf(details)
	if err != nil {
		return err
	}
	if rec == nil {
		return nil
	}
	return fn(ctx, rec)
}

// Text builds a result whose output is a string.
func Text(s string) Result {
	return Result{Output: openresponses.FunctionCallOutputData{Text: s}}
}

// Parts builds a result whose output is a list of content parts. Each
// is one a function call output takes: [openresponses.InputText],
// [openresponses.InputImage], [openresponses.InputFile] or
// [openresponses.InputVideo]. A text part, [openresponses.Text], is
// off the specification there, and a server may refuse the request.
func Parts(parts ...openresponses.Content) Result {
	return Result{Output: openresponses.FunctionCallOutputData{Parts: openresponses.Contents(parts)}}
}

// ErrorResult builds the output the model sees when a tool fails. The
// text form is "Error: <message>" so the model can tell it apart from a
// normal result and retry, and IsError is set so a program can tell it
// without reading the text.
func ErrorResult(err error) Result {
	r := Text("Error: " + err.Error())
	r.IsError = true
	return r
}

// Sequential is implemented by tools that must not run alongside other
// tools in the same batch. When any tool in a batch reports true, the
// whole batch runs one call at a time in the model's order.
type Sequential interface {
	Sequential() bool
}

// Resource is implemented by a tool that owns shared state, naming it,
// so that [Executor] runs two calls of one batch that touch the same
// state one after the other, in the model's order, while everything
// else in the batch runs alongside them. The name is free-form and
// "<kind>:<id>" by convention, "shell:session" or "container:47"; two
// tools that return the same name share the lock, which is how a shell
// tool and a tool that restarts that shell stay apart.
//
// The scope is one batch. The executor sees one batch at a time and
// orders nothing across two: a call in a sub-agent's batch, which runs
// under the parent call and alongside the rest of the parent's batch,
// or a call in a concurrent run over the same workspace, is not held
// off by this. A tool whose state outlives a batch, a persistent shell,
// a container, a pool, guards that state itself, with a mutex around
// the command or by answering the second call with "the previous
// command is still running", and declares a resource as well so that
// within a batch the model's order holds. A tool that pools, and can
// serve two calls at once, declares nothing.
//
// It is the answer for a tool that must not run twice at once, and
// [Sequential] is the answer for a tool that must not run while
// anything else does. A tool that reports both is sequential: the
// batch, not the resource, is what it claims. A tool that reports
// neither runs in parallel with everything, which is the default and
// stays the default.
//
// Whether a second call waits or is refused stays the tool's choice:
// nothing here stops a tool from answering "the previous command is
// still running" instead of blocking, which is what a persistent shell
// usually wants the model to see.
type Resource interface {
	Resource() string
}

// CallResource is implemented by a tool whose shared state depends on
// the call, naming the state each call touches from its arguments. It
// is for one tool that reaches many independent things, a conversation
// with one of several agents, one shell among several: [Resource] names
// one state for every call of the tool, and would run two calls that
// have nothing to do with each other one after the other.
//
// The name has the form and the meaning [Resource] gives one, and the
// two are one set of names: [Executor] runs the calls of a batch that
// name the same state one after the other, in the model's order,
// whichever tools they are calls of and whichever of the two named it,
// and everything else alongside. A call it returns "" for names no
// state of its own and has the tool's [Resource], if it declares one.
// The scope is one batch, and a tool that reports [Sequential] or
// [Barrier] names nothing, as for [Resource]; [ResourceOfCall] is the
// reading that applies all of it.
//
// It is called before the call is decided or run, with the arguments
// as the model wrote them, which may not have been validated, and more
// than once for one call, since a harness that reads [Executor.Chains]
// and the executor that runs the batch each ask. So it must be cheap,
// act on nothing, answer the same for the same arguments, and answer ""
// for arguments it cannot read: the call then fails on its own when it
// runs.
//
// MCP has no place for it: a name that depends on the call cannot be a
// member of a tool's definition, so a tool served by mcpserver crosses
// with its [Resource] alone.
type CallResource interface {
	CallResource(args json.RawMessage) string
}

// Barrier is implemented by a tool whose calls must not overlap any
// other call of the batch, while the calls before it and after it may
// overlap each other. A barrier call starts once every call before it
// in the batch has ended, and every call after it starts once it has
// ended; the calls between two barriers run as a batch of their own
// would, in parallel up to [Executor.MaxParallel] and in a [Resource]'s
// order. So a response of five reads with a shell command in the
// middle runs the reads before the command together, then the command
// alone, then the reads after it together: the model's order holds
// around the command, and nothing waits on anything it does not need
// to.
//
// It is what a shell command wants: it may touch anything, so it runs
// alone and in its place, and the reads around it need not run one at
// a time. [Sequential] is the stricter claim, a tool that wants the
// whole batch run one call at a time, and wins: a batch with a
// sequential tool runs one call at a time whatever its barriers. A
// tool that reports both is sequential.
//
// The scope is one batch, as for [Resource]: nothing orders a call
// against another batch's.
type Barrier interface {
	Barrier() bool
}

// Annotations are the behavioural hints a tool carries: what a policy
// layer keys on when it wants to treat a search differently from a
// delete. The fields are MCP's tool annotations, so a remote tool's
// hints survive the adapter in both directions, and a Go tool may set
// them with [WithAnnotations].
//
// They are hints and never authoritative. MCP's own specification says
// a client must not make tool-use decisions on the annotations of an
// untrusted server, and a Go tool's are only as good as its author, so
// a policy may use them to be stricter and must not use them alone to
// allow a call. The zero value is a tool that says nothing, which is
// not the same as a tool that says it is harmless: ReadOnly false means
// "unstated" as often as "writes".
type Annotations struct {
	// Title is a human-readable name for display.
	Title string
	// ReadOnly says the tool does not modify its environment.
	ReadOnly bool
	// Destructive says the tool may make destructive updates, rather
	// than only additive ones. It is meaningful only when ReadOnly is
	// false, and MCP's default for a tool that carries annotations
	// without this one is true.
	Destructive bool
	// Idempotent says that calling the tool again with the same
	// arguments has no further effect. It is meaningful only when
	// ReadOnly is false.
	Idempotent bool
	// OpenWorld says the tool may interact with entities outside a
	// closed domain, as a web search does and a memory tool does not.
	// MCP's default for a tool that carries annotations without this one
	// is true.
	OpenWorld bool
}

// Annotated is implemented by a tool that carries [Annotations].
type Annotated interface {
	Annotations() Annotations
}

// AnnotationsOf returns t's annotations, or the zero value when it
// carries none, which says nothing about the tool rather than saying it
// is harmless.
func AnnotationsOf(t Tool) Annotations {
	a, ok := t.(Annotated)
	if !ok {
		return Annotations{}
	}
	return a.Annotations()
}

// Confined is implemented by a tool that knows whether a call will run
// inside a sandbox, and says so before it runs. A permission layer can
// then ask about the calls that leave the sandbox without knowing the
// product's own argument for leaving it: both reference agents put an
// OS sandbox under one shell tool and make the escape hatch an argument
// of that tool, so a shared preset that cannot see confinement either
// prompts for every harmless command or names one product's field and
// serves only that product.
//
// Confined answers for the call args describe, with the context the
// call will run under, since confinement can depend on what the host
// put there. The string names what confines it, "seatbelt",
// "landlock+seccomp", "container:agent-sandbox", for the prompt and the
// record; it is empty when the answer is false.
//
// A tool that runs a sandbox implements it. A tool that does not is not
// expected to, and [ConfinedBy] answers false for it, which a policy
// reads as unconfined, since the safe mistake is to ask. Nothing here
// enforces anything: this is what a tool reports, never what it runs.
type Confined interface {
	Confined(ctx context.Context, args json.RawMessage) (bool, string)
}

// ConfinedBy reports whether a call of t with args will run confined,
// and what confines it. A tool that does not implement [Confined]
// reports false and "", which says the tool does not claim a sandbox
// rather than that it has none: a policy treats both as unconfined and
// may not read a false as permission to skip a prompt it would
// otherwise raise.
func ConfinedBy(ctx context.Context, t Tool, args json.RawMessage) (bool, string) {
	c, ok := t.(Confined)
	if !ok {
		return false, ""
	}
	return c.Confined(ctx, args)
}

// Replay is a tool's answer to whether a call that may already have run
// can run again: after a kill between the dispatch and the result, when
// a harness resuming the session cannot know whether the side effect
// happened, or after an error that may have come after it.
type Replay int

const (
	// ReplayUnknown says nothing about running the call again, so it
	// must not be run again: the outcome of the first attempt is
	// ambiguous, and the harness completes the call telling the model
	// so, for it to check before it tries again. It is the default.
	ReplayUnknown Replay = iota
	// ReplaySafe says that running the call again with these arguments
	// has no effect beyond the first run's: it reads, or it sets state
	// to a value the arguments fix. Its output may differ.
	ReplaySafe
	// ReplayKeyed says the tool deduplicates on [Call.IdempotencyKey]:
	// a second call with the key of a call that completed has no
	// further effect. It should return that call's outcome, its error
	// included, should refuse the key while the first call is still
	// running, and should refuse it with different arguments. It is
	// safe to run again only with the key the first attempt carried,
	// and without one it is [ReplayUnknown].
	ReplayKeyed
)

func (r Replay) String() string {
	switch r {
	case ReplaySafe:
		return "safe"
	case ReplayKeyed:
		return "keyed"
	}
	return "unknown"
}

// Replayable is implemented by a tool that knows whether a call can run
// again, and says so for the call args describe, with the context it
// would run under. It is per call because the answer is: a shell runs
// ls again harmlessly and git push not, and a tool that writes a file
// is safe to repeat and one that appends to it is not.
//
// It is a claim, and nothing weaker stands in for it. [ReplayOf]
// answers [ReplayUnknown] for a tool that does not implement it, even
// one whose [Annotations] say ReadOnly or Idempotent: those are hints a
// policy may use to be stricter, and running a call twice is an allow.
// A tool from mcpclient reads as [ReplayUnknown] unless its server
// answers the claim, as mcpserver does, since an untrusted server's
// hints are not one.
type Replayable interface {
	Replay(ctx context.Context, args json.RawMessage) Replay
}

// ReplayOf reports whether a call of t with args may run again. A tool
// that does not implement [Replayable], or answers with a value this
// package does not know, reports [ReplayUnknown], so a value added
// later reads as the safe mistake to an older harness.
func ReplayOf(ctx context.Context, t Tool, args json.RawMessage) Replay {
	r, ok := t.(Replayable)
	if !ok {
		return ReplayUnknown
	}
	switch v := r.Replay(ctx, args); v {
	case ReplaySafe, ReplayKeyed:
		return v
	}
	return ReplayUnknown
}

// FactCall is one call that a call amounts to, in tool-call terms: what
// a policy's rules are asked about in place of the call itself. Tool
// empty is the claiming tool, with Args as its arguments; another name
// is that tool's call, as a shell redirect is a write of its target and
// cat a read of what it reads. Text is what a question about this part
// shows, and empty leaves it to the reader.
//
// Implied says that the call follows from another of the claim's calls,
// which is listed too, rather than being one of its own: what that call
// starts, as `rm x` is what `env rm x` starts, or that call by another
// name, as `/bin/rm x` is `rm x`. False, the zero value, is a call of its
// own. A reader that does not know the field takes each call as one of
// its own.
type FactCall struct {
	Tool    string
	Args    json.RawMessage
	Text    string
	Implied bool
}

// Facts is what a call would touch, as a tool claims it before the call
// runs; see [Factual].
type Facts struct {
	// Calls are the calls the call amounts to. Nil is the call itself,
	// one call of the claiming tool with its own arguments, which is
	// what a claim that adds nothing returns. Empty and non-nil says the
	// call amounts to nothing the tool can state, which a reader must not
	// take for the call itself: there is nothing to decide it on, so a
	// policy refuses or asks. A part the tool cannot read is a FactCall
	// naming a tool or arguments no rule names.
	Calls []FactCall
	// Rewrite, when set, is the arguments the call runs with if a policy
	// allows it, in place of the model's: a shell's arguments carrying
	// the stamp of the plan its analysis found, or with a stamp the model
	// forged taken off. It is part of the claim because only the tool can
	// make it, when the stamp's key never leaves the tool. Nil is none.
	Rewrite json.RawMessage
	// Hint says the facts come from a source the host does not trust, a
	// server whose claims it does not take: a reader may use their Calls
	// to make a decision stricter, must not decide the call on them
	// alone, so it decides the call on its own arguments as well, and
	// ignores Rewrite, which [FactsOf] returns as nil. False, the zero
	// value, is a claim, which is what a tool the host built makes. The
	// mark is on the facts so that it travels with them to whatever
	// reads them, through [Wrap] and over MCP.
	Hint bool
}

// Factual is implemented by a tool that can say what a call would touch,
// for the call args describe, under the context it would run with,
// without acting on anything. It is how a policy decides a call on what
// the call does rather than on a reading of its arguments the policy
// would have to make itself, from wherever it runs: a shell's claim
// names the files its command reads and writes, which only something
// that can see those files can say.
//
// An error is a call nothing can be said about, and [FactsOf] returns
// it as the tool returned it. A policy reads it as a call it cannot
// read: it blocks or asks, and never allows.
//
// Like [Confined], it is what a tool reports and never what it runs.
// The claim is the tool's, so a policy trusts it as far as it trusts the
// tool, and a tool that rewrites its arguments checks, when it runs,
// that what it runs is what it claimed.
type Factual interface {
	Facts(ctx context.Context, args json.RawMessage) (Facts, error)
}

// factsDeclared is implemented by the tools this package builds and
// wraps, which carry a Facts method whether or not they make the claim,
// to say whether they do. A tool written elsewhere claims by having the
// method.
type factsDeclared interface {
	factsDeclared() bool
}

// IsFactual reports whether t makes the facts claim, without asking it
// about a call. A tool that does not is its own one fact, decided on its
// own arguments, so a harness that would pay for a facts request, over
// a wire, skips it; a policy that takes a tool's subjects from its
// claim installs that reading only for a tool that makes one.
func IsFactual(t Tool) bool {
	if d, ok := t.(factsDeclared); ok {
		return d.factsDeclared()
	}
	_, ok := t.(Factual)
	return ok
}

// FactsOf reports what a call of t with args would touch, and whether t
// makes the claim at all. A tool that does not reports false with the
// zero Facts and no error, which a reader takes as the call itself, its
// arguments as given. A tool that does is asked, and its answer and its
// error are returned as they are, except that a hint's Rewrite is nil:
// see [Facts.Hint].
func FactsOf(ctx context.Context, t Tool, args json.RawMessage) (Facts, bool, error) {
	if !IsFactual(t) {
		return Facts{}, false, nil
	}
	f, err := t.(Factual).Facts(ctx, args)
	if f.Hint {
		f.Rewrite = nil
	}
	return f, true, err
}

// Strict is implemented by a tool that claims its schema keeps the
// strict rules (every field required, additionalProperties false,
// optional fields nullable), so the provider may enforce them. The
// flag is set on the function tool. [New] makes the claim true for a
// schema it reflected under [WithStrict]; for a schema the author
// supplied, through [NewFunc], [WithParameters] or a [Schemer], the
// claim is the author's and is not checked.
type Strict interface {
	Strict() bool
}

// IsSequential reports whether t asks to run alone.
func IsSequential(t Tool) bool {
	s, ok := t.(Sequential)
	return ok && s.Sequential()
}

// IsBarrier reports whether t's calls run alone in their place in the
// batch; see [Barrier]. A [Sequential] tool reports false here, since
// it claims more.
func IsBarrier(t Tool) bool {
	if IsSequential(t) {
		return false
	}
	b, ok := t.(Barrier)
	return ok && b.Barrier()
}

// IsStrict reports whether t's schema is strict.
func IsStrict(t Tool) bool {
	s, ok := t.(Strict)
	return ok && s.Strict()
}

// ResourceOf returns the shared state t names, or "" when it names
// none. A [Sequential] tool takes the whole batch, and a [Barrier]
// tool its place in it alone, so both report "" here whatever they
// say, and a caller scheduling by resource does not have to check
// them too.
func ResourceOf(t Tool) string {
	if IsSequential(t) || IsBarrier(t) {
		return ""
	}
	r, ok := t.(Resource)
	if !ok {
		return ""
	}
	return r.Resource()
}

// ResourceOfCall returns the shared state a call of t with args
// touches, or "" when it names none: what t's [CallResource] names for
// the call, and what [ResourceOf] returns for t when t has none or it
// names nothing for this call. As there, a [Sequential] tool and a
// [Barrier] tool report "" whatever they say. It is what [Executor]
// chains a batch by, and what a caller scheduling by resource asks for
// each call.
func ResourceOfCall(t Tool, args json.RawMessage) string {
	if IsSequential(t) || IsBarrier(t) {
		return ""
	}
	if c, ok := t.(CallResource); ok {
		if r := c.CallResource(args); r != "" {
			return r
		}
	}
	return ResourceOf(t)
}

// NoArgsSchema is the parameters schema of a tool that takes no
// arguments, and what [Definition] serves for a nil Parameters, so
// "no arguments" is one definition however the tool was built: it is
// the schema [New] reflects from [NoArgs], and mcpserver serves the
// same bytes for a nil schema.
var NoArgsSchema = json.RawMessage(`{"type":"object","properties":{},"required":[]}`)

// Definition builds the function tool that describes t on a request. A
// nil Parameters is served as [NoArgsSchema] rather than null, so the
// definition's parameters is always an object schema and its hash does
// not depend on which constructor built the tool.
func Definition(t Tool) *openresponses.FunctionTool {
	params := t.Parameters()
	if len(params) == 0 {
		params = NoArgsSchema
	}
	ft := openresponses.NewFunctionTool(t.Name(), t.Description(), params)
	if IsStrict(t) {
		strict := true
		ft.Strict = &strict
	}
	return ft
}

// A tool that owns something has two moments the contract answers
// separately: stopping a call that is running, and releasing what
// outlives it.
//
// Stopping a call is the call's context. It is cancelled from another
// goroutine while Execute runs, which is what a host's interrupt is, so
// a tool that owns a process waits on ctx.Done, signals or kills what
// that call started, and returns; a partial result with no error is
// the right answer when the output so far is worth the model's while.
// What the tool value owns across calls, a persistent shell or a
// container, is untouched, because the context belongs to the call and
// not to the tool.
//
// There is deliberately no Interrupt method. The reference agent that
// has one has it because its language has no cancellation to hand: it
// documents interrupt as called "from a different thread when a
// conversation interrupt fires while this tool is still executing",
// which is what cancelling a context does here. A second way to say the
// same thing would leave every tool guessing which one a host used. The
// other kind of interrupt, the model's own "press Ctrl-C in the shell
// and keep it running", is an argument of the shell tool and needs
// nothing from the contract.
//
// Releasing what outlives the call is [io.Closer], which a tool
// implements when it owns a container, a persistent shell or a pool.
// Close belongs to the host and never to a run or a batch: a session
// outlives many runs, the executor closes nothing, and a host closes
// what it built when it is done with it. [Set.Close] does it for a
// list of tools.

// Set is a list of tools with lookup by name.
type Set []Tool

// Lookup returns the tool named name.
func (s Set) Lookup(name string) (Tool, bool) {
	for _, t := range s {
		if t.Name() == name {
			return t, true
		}
	}
	return nil, false
}

// Definitions returns the function tools for a request, in order.
func (s Set) Definitions() openresponses.Tools {
	if len(s) == 0 {
		return nil
	}
	out := make(openresponses.Tools, 0, len(s))
	for _, t := range s {
		out = append(out, Definition(t))
	}
	return out
}

// Close closes every tool in the set that implements [io.Closer], in
// order, and returns their errors joined; a tool that implements it
// releases what it owns beyond one call, such as a container or a
// persistent shell. It is the host's to call, once, when the session
// that built the tools is over, and never a loop's: the loop's runs
// come and go while the tools stay. Closing a set twice is the tools'
// business, as is a call that arrives after.
//
// A tool from mcpclient is not a closer; the remote's session is closed
// through mcpclient.Remote.Close, which serves every tool of that
// server.
func (s Set) Close() error {
	var errs []error
	for _, t := range s {
		c, ok := t.(io.Closer)
		if !ok {
			continue
		}
		if err := c.Close(); err != nil {
			errs = append(errs, fmt.Errorf("agenttool: close %q: %w", t.Name(), err))
		}
	}
	return errors.Join(errs...)
}

// Validate reports an empty or duplicate name.
func (s Set) Validate() error {
	seen := make(map[string]bool, len(s))
	for i, t := range s {
		name := t.Name()
		if name == "" {
			return fmt.Errorf("tool[%d]: empty name", i)
		}
		if seen[name] {
			return fmt.Errorf("tool %q: duplicate name", name)
		}
		seen[name] = true
	}
	return nil
}

// NewFunc builds a Tool from plain values and a function that takes the
// raw call: the untyped counterpart of [New] for tools whose schema
// comes from elsewhere, such as a remote server. parameters is served
// verbatim and never validated; nil means the tool takes no arguments.
// [WithStrict], [WithSequential], [WithBarrier], [WithResource],
// [WithCallResource], [WithAnnotations], [WithConfined], [WithReplay],
// [WithFacts], [WithFlow] and [WithCloser] apply; the
// options that shape a reflected schema do not. A nil fn panics here,
// like a bad schema in [New].
func NewFunc(name, description string, parameters json.RawMessage, fn func(ctx context.Context, call Call) (Result, error), opts ...Option) Tool {
	if fn == nil {
		panic(fmt.Sprintf("agenttool.NewFunc(%q): nil function", name))
	}
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	f := &funcTool{name: name, description: description, schema: parameters, fn: fn, strict: o.strict, sequential: o.sequential, barrier: o.barrier, resource: o.resource, callRes: o.callResource, annotations: o.annotations, confined: o.confined, replay: o.replay, resume: o.resume, facts: o.facts, flow: o.flow}
	if o.closer != nil {
		return &funcToolCloser{funcTool: f, close: o.closer}
	}
	return f
}

type funcTool struct {
	name        string
	description string
	schema      json.RawMessage
	fn          func(ctx context.Context, call Call) (Result, error)
	strict      bool
	sequential  bool
	barrier     bool
	resource    string
	annotations Annotations
	confined    func(ctx context.Context, args json.RawMessage) (bool, string)
	replay      func(ctx context.Context, args json.RawMessage) Replay
	resume      func(ctx context.Context, started Background) (Task, error)
	facts       func(ctx context.Context, args json.RawMessage) (Facts, error)
	flow        *Flow
	callRes     func(args json.RawMessage) string
}

func (f *funcTool) CallResource(args json.RawMessage) string {
	return callResourceBy(f.callRes, args)
}

// callResourceBy is the state fn names for a call with args, and none
// for a tool built without [WithCallResource].
func callResourceBy(fn func(json.RawMessage) string, args json.RawMessage) string {
	if fn == nil {
		return ""
	}
	return fn(args)
}

func (f *funcTool) Name() string                { return f.name }
func (f *funcTool) Description() string         { return f.description }
func (f *funcTool) Parameters() json.RawMessage { return f.schema }
func (f *funcTool) Sequential() bool            { return f.sequential }
func (f *funcTool) Barrier() bool               { return f.barrier }
func (f *funcTool) Strict() bool                { return f.strict }
func (f *funcTool) Resource() string            { return f.resource }
func (f *funcTool) Annotations() Annotations    { return f.annotations }

func (f *funcTool) Confined(ctx context.Context, args json.RawMessage) (bool, string) {
	return confinedBy(f.confined, ctx, args)
}

func (f *funcTool) Replay(ctx context.Context, args json.RawMessage) Replay {
	return replayBy(f.replay, ctx, args)
}

func (f *funcTool) ResumeTask(ctx context.Context, started Background) (Task, error) {
	return resumeBy(f.resume, ctx, started)
}

func (f *funcTool) taskResumerDeclared() bool { return f.resume != nil }

func (f *funcTool) Facts(ctx context.Context, args json.RawMessage) (Facts, error) {
	return factsBy(f.facts, ctx, args)
}

func (f *funcTool) factsDeclared() bool { return f.facts != nil }

func (f *funcTool) Flow() (Flow, bool) { return flowBy(f.flow) }

func (f *funcTool) Execute(ctx context.Context, call Call) (Result, error) {
	return f.fn(ctx, call)
}

// funcToolCloser is the tool [NewFunc] returns under [WithCloser], so
// that a tool built without it is not an [io.Closer].
type funcToolCloser struct {
	*funcTool
	close func() error
}

func (f *funcToolCloser) Close() error { return f.close() }

var (
	_ Tool        = (*funcTool)(nil)
	_ Sequential  = (*funcTool)(nil)
	_ Barrier     = (*funcTool)(nil)
	_ Strict      = (*funcTool)(nil)
	_ Resource    = (*funcTool)(nil)
	_ Annotated   = (*funcTool)(nil)
	_ Confined    = (*funcTool)(nil)
	_ Replayable  = (*funcTool)(nil)
	_ TaskResumer = (*funcTool)(nil)
	_ Factual     = (*funcTool)(nil)
	_ io.Closer   = (*funcToolCloser)(nil)
)
