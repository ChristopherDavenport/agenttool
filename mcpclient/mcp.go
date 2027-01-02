// Package mcpclient wraps the tools of a remote MCP server as
// agenttool.Tool values: the consume side of MCP.
//
// The native contract is the centre and MCP is an edge: an MCP tool is a
// name, a description, an input schema and a call over a transport, which
// is a subset of agenttool.Tool, so this package is a mapping and nothing more.
// The official Go SDK owns transports and protocol negotiation. A harness
// that only writes Go tools never imports this package.
//
//	s, err := mcpclient.Connect(ctx, &sdk.CommandTransport{Command: cmd}, mcpclient.WithPrefix("fs"))
//	...
//	defer s.Close()
//	tools := s.Tools()
//
// A remote tool's annotations, the read-only and destructive hints MCP
// carries, reach the local tool through [agenttool.AnnotationsOf]; they
// are the server's word, so a policy may read them and must not trust
// them alone. Its open-world hint, true or absent, is also its
// [agenttool.Flow]: untrusted content, and a call that sends, which only
// a server whose claims the host takes can say otherwise. A record a served
// tool returned with its result, under [RecordMetaKey] in the result's _meta,
// becomes the local Details as a [RemoteRecord], so [agenttool.RecordOf] reads
// it here as it would in process, when the host asked for its namespace of this
// server ([WithRecords]).
//
// A server that serves its tools with mcpserver says more than MCP has
// fields for. Each listed tool's _meta under [ToolMetaKey] says whether
// it is sequential or a barrier and the shared state it names, which the local tool
// declares, and whether it makes the facts and replay claims. The
// claims are taken only from a server the host trusts, by
// [WithClaims]: a claim is what a policy decides a call on, so a server
// that lied about what its calls touch could steer the policy into
// allowing them. With the option, and a server that advertises
// [FactsCapability], a tool the server marks as claiming is
// [agenttool.Factual], or [agenttool.Replayable], and answers by asking
// the server with [FactsMethod] under the caller's context;
// [Remote.Facts] asks about a model response's calls in one request.
// Such a server is also sent each call's idempotency key (see
// [WithClaims]), so a tool of its that answers replay as keyed can be run
// again.
// Without either, the server is never asked and its tools make no
// claim, as before. [WithFactsHints] takes the facts of a server the
// host does not trust as hints, which a policy reads only to be
// stricter, and leaves its replay unknown.
//
// Tools returns a snapshot. The remote subscribes to the server's
// tool-list-changed notification and refreshes it, so a loop that reads
// its tool list each turn should call Tools then rather than hold the
// slice. The refresh is a listing round trip, and until it lands the
// snapshot is the old list: [Remote.Await] blocks until every
// notification received so far is reflected, and a call that returns
// after a notification was received waits for that refresh before
// returning, so a tool that changes the tool list returns with the new
// list in place. A server need not notify before it answers, and the
// reference Go SDK does not, so a call whose list looks unchanged waits
// [DefaultNotificationGrace] for a notification before returning; see
// [WithNotificationGrace], which bounds or disables that wait. A
// notification that arrives after all of it is reflected after the next
// Await, and a consumer that must see a change now calls Refresh. A refresh that fails leaves the
// snapshot as it was and reports through [WithRefreshError], or the
// SDK logger when one is set; Await returns the same error until a
// refresh succeeds.
//
// A session that ends, a server process that crashed or a connection
// that dropped, stays ended unless the host passes [WithReconnect].
// With it, the next request that would send on the ended session
// restarts the server over a new transport first, and a restart is a
// refresh: the restarted server's tools replace the snapshot, whatever
// they are now. A call is never sent twice and never sent against a
// tool that changed: a call cut by the end of its session returns its
// error, and may or may not have run, and a call decided on a tool the
// restarted server no longer lists as it was returns [ErrToolChanged]
// unsent. [WithReconnected] reports each restart.
//
// A host that speaks more than MCP to its server, a JSON-RPC method of
// its own, registers the method on the SDK client [Connect] creates,
// with [WithClientSetup], and sends it on [Remote.Session].
package mcpclient

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/openresponses"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// progressGrace is how long a call's progress token stays routable after
// the call returns.
const progressGrace = time.Second

// cancelGrace is how long the request that answers a call's questions
// cancel, after the call ended while they were open, may run before it
// is cancelled itself; see [WithElicitation].
const cancelGrace = 5 * time.Second

// ErrClosed is the cause a call in flight ends with when its remote is
// closed. It is what the call returns, what a call made after Close
// returns, and what [context.Cause] reports on the context its elicitor
// was given, with [WithElicitation] on.
var ErrClosed = errors.New("mcp: connection closed")

// DefaultNotificationGrace is how long a call waits for a
// tool-list-changed notification the server has not sent yet; see
// [WithNotificationGrace]. The reference Go SDK arms the notification on
// a 10 ms timer after the change, so a tool that adds a tool returns
// before it is sent.
const DefaultNotificationGrace = 50 * time.Millisecond

// Option configures [Connect].
type Option func(*options)

type options struct {
	prefix     string
	sequential map[string]bool
	barrier    map[string]bool
	resources  map[string]claim[string]
	confined   map[string]claim[func(context.Context, json.RawMessage) (bool, string)]
	flows      map[string]claim[agenttool.Flow]
	// seq numbers the claims in the order their options were given, so
	// the later of a claim on a tool's remote name and one on its
	// prefixed name wins, whichever spelling each used.
	seq            int
	grace          *time.Duration
	client         sdk.Implementation
	clientOpts     sdk.ClientOptions
	setups         []func(*sdk.Client) error
	onRefreshError func(error)
	elicitation    bool
	// questions is [WithQuestionsAsResults]'s, nil without it.
	questions *questionOptions
	events    bool
	tasks     bool
	claims    bool
	hints     bool
	// records are the namespaces [WithRecords] names.
	records records

	// urlQuestions is [WithURLQuestions].
	urlQuestions bool

	// host is the roots and log messages the host takes part in; see
	// [WithRoots] and [WithLogging].
	host hostOptions
	// timeout is every call's limits, and timeouts a tool's own; see
	// [WithCallTimeout].
	timeout     callTimeout
	timeouts    map[string]claim[callTimeout]
	dial        func(context.Context) (sdk.Transport, error)
	onReconnect func(ReconnectInfo)
	onEnded     func(error)
	// restartNotice is the host's text for [WithRestartNotice].
	restartNotice func(ReconnectInfo) string
	// protocolVersion is the version the session offers, the SDK's
	// latest when empty; tests set it to reach an older server's path.
	protocolVersion string
	// afterList, when set, is called as adopt has listed a session's
	// tools, with the listing's error; tests set it to end a session at
	// that point.
	afterList func(l *link, err error)
}

// RecordMetaKey is the _meta key under which a served tool's record
// crosses MCP. mcpserver puts the [agenttool.Record] of a result's
// Details there as {"ns": …, "data": …}, the data as a JSON string so
// it arrives byte for byte, and a [Remote] whose host asked for the
// namespace ([WithRecords]) makes it the local Details
// as a [RemoteRecord], so a recorder on this side writes it under the
// tool's own namespace as it would have in process. MCP reserves _meta
// for exactly this, in the reverse-DNS form the key takes, and a
// server that knows nothing of the key sets nothing there. mcpserver
// spells the same string as its own RecordMetaKey rather than
// importing this one, so it builds against the mcpclient release that
// predates it; a test on that side holds the two together.
const RecordMetaKey = "io.github.christopherdavenport.agenttool/record"

// ErrorResultMetaKey is the _meta key whose value true marks an isError
// result as an error result: one the served tool returned with
// [agenttool.Result.IsError] set and no Go error, whose output is its own
// and is to be shown as it stands. [ResultOf] returns a marked result as a
// result, its content mapped as a successful result's is, with IsError set
// and no error; an isError result without the mark, from a server that
// knows nothing of the key or a tool that returned a Go error, becomes an
// error as before. mcpserver spells the same string as its own
// ErrorResultMetaKey, as it does [RecordMetaKey].
const ErrorResultMetaKey = "io.github.christopherdavenport.agenttool/errorResult"

// AnswerMetaKey is the _meta key of an elicitation result under which
// an answer says who gave it and what was said with it, since MCP's
// result has no field for either: {"by": …, "note": …}, the answer's
// By, [agenttool.ByHuman], [agenttool.ByPolicy] or [agenttool.ByAgent],
// and its Note. The client writes each member only when the answer has
// it, and an answer that names nobody is the user's; mcpserver reads
// the entry back into the answer its tool is given.
// mcpserver spells the same string as its own AnswerMetaKey, as it does
// [RecordMetaKey].
const AnswerMetaKey = "io.github.christopherdavenport.agenttool/answer"

// RemoteRecord is the record a served tool returned with its result,
// made the local Details so that [agenttool.RecordOf] writes it under
// the namespace the tool chose. Result is the SDK result it came with,
// which is the Details of a result carrying no record, kept here for a
// subscriber that reads it.
type RemoteRecord struct {
	NS     string
	Data   json.RawMessage
	Result *sdk.CallToolResult
}

// A claim is what an option said about a tool, numbered in the order
// the options were given.
type claim[T any] struct {
	v   T
	seq int
}

// claimOn records v for each name, after every claim made before it.
func claimOn[T any](o *options, m *map[string]claim[T], v T, names []string) {
	if *m == nil {
		*m = make(map[string]claim[T], len(names))
	}
	o.seq++
	for _, n := range names {
		(*m)[n] = claim[T]{v: v, seq: o.seq}
	}
}

// latest returns the later of the claims on a tool's remote name and
// its local one, and false when neither is named.
func latest[T any](m map[string]claim[T], remote, name string) (T, bool) {
	c, ok := m[remote]
	if n, nok := m[name]; nok && (!ok || n.seq > c.seq) {
		c, ok = n, true
	}
	return c.v, ok
}

// RecordNS returns the namespace the served tool chose.
func (r RemoteRecord) RecordNS() string { return r.NS }

// MarshalJSON returns the record's data as the served tool wrote it.
func (r RemoteRecord) MarshalJSON() ([]byte, error) {
	if len(r.Data) == 0 {
		return []byte("null"), nil
	}
	return r.Data, nil
}

// records are the namespaces whose records are taken, none for the zero
// value, and what is told the namespace of one that is not.
type records struct {
	taken   map[string]bool
	dropped func(ns string)
}

// WithRecords takes the server's records of the namespaces ns, exact names,
// beside its results, the ends of its tasks and its events, and may be given
// more than once. The default is none. A record is what a harness writes into
// its session, reads back from it and acts on, and a server may send one of any
// namespace: so a host asks each server for those it knows it to write, and no
// other. One not asked for is dropped: the result's Details are the SDK result
// and the event has no Record, with the _meta each came with left as it was. The
// first of each namespace is logged at debug, through the logger of
// [WithClientOptions] when one is set.
func WithRecords(ns ...string) Option {
	return func(o *options) {
		if o.records.taken == nil {
			o.records.taken = map[string]bool{}
		}
		for _, n := range ns {
			o.records.taken[n] = true
		}
	}
}

// in is the record in the _meta of what a server sent, with no result, when
// its namespace is one taken. The data travels as a JSON string, because the
// SDK decodes _meta into map[string]any and a record decoded that way would
// come back with its keys sorted and any integer past 2^53 rounded. A missing
// or malformed entry, and an entry carrying the server's record error instead
// of a record, is no record: the SDK result stands as Details, its _meta intact
// for a subscriber that wants to know why.
func (r records) in(meta map[string]any) (RemoteRecord, bool) {
	m, _ := meta[RecordMetaKey].(map[string]any)
	ns, _ := m["ns"].(string)
	data, _ := m["data"].(string)
	if ns == "" || !json.Valid([]byte(data)) {
		return RemoteRecord{}, false
	}
	if !r.taken[ns] {
		if r.dropped != nil {
			r.dropped(ns)
		}
		return RemoteRecord{}, false
	}
	return RemoteRecord{NS: ns, Data: json.RawMessage(data)}, true
}

// details are res's: its record, or the SDK result.
func (r records) details(res *sdk.CallToolResult) any {
	if rec, ok := r.in(res.Meta); ok {
		rec.Result = res
		return rec
	}
	return res
}

// octetStream is the media type for bytes of unknown type.
const octetStream = "application/octet-stream"

// WithPrefix prefixes every tool name with prefix and a double
// underscore, so WithPrefix("fs") turns a remote "read" into "fs__read"
// and two servers with a "read" tool do not collide in one request.
func WithPrefix(prefix string) Option {
	return func(o *options) { o.prefix = prefix }
}

// WithSequential marks the named tools agenttool.Sequential. Names are
// matched before and after prefixing, so either form works. A remote
// tool is otherwise sequential only when its server says so under
// [ToolMetaKey]. The option adds to what the server says and cannot
// take it away: running alone is the safe mistake, and a host that
// overrode it would run in parallel a tool its server says must not.
func WithSequential(names ...string) Option {
	return func(o *options) {
		if o.sequential == nil {
			o.sequential = make(map[string]bool, len(names))
		}
		for _, n := range names {
			o.sequential[n] = true
		}
	}
}

// WithBarrier marks the named tools agenttool.Barrier: each call runs
// alone in its place in the batch, after the calls before it and before
// the calls after it. Names are matched before and after prefixing, so
// either form works. A remote tool is otherwise a barrier only when its
// server says so under [ToolMetaKey]. Like [WithSequential] it adds to
// what the server says and cannot take it away, and a tool both
// options, or the server, name sequential is sequential.
func WithBarrier(names ...string) Option {
	return func(o *options) {
		if o.barrier == nil {
			o.barrier = make(map[string]bool, len(names))
		}
		for _, n := range names {
			o.barrier[n] = true
		}
	}
}

// WithResource names the shared state the named tools touch, so the
// executor runs two calls of them one after the other and the rest of
// the batch alongside; see [agenttool.Resource]. Names are matched
// before and after prefixing, so either form works, and several tools
// of one server named in one call share the state. When several options
// name a tool, in either form, the last one given wins. It is what a remote
// shell or container session needs, since a remote tool names no
// resource of its own: MCP has no field for one. A server that says
// under [ToolMetaKey] which state a tool touches is taken at its word,
// and this option wins over it, an empty resource withdrawing it: the
// host sees every server it composes and the server sees only itself,
// so the host is the one that can name state two servers share, or say
// that two servers' "shell:session" are not the same shell.
//
//	mcpclient.WithResource("shell:session", "bash", "run_tests")
func WithResource(resource string, names ...string) Option {
	return func(o *options) { claimOn(o, &o.resources, resource, names) }
}

// WithConfined says the named tools run inside a sandbox, and by says
// what confines them, "container:agent-sandbox", for the prompt and the
// record; see [agenttool.Confined]. Names are matched before and after
// prefixing, as [WithResource]'s are. MCP has no field for confinement,
// so a remote tool claims none of its own, and a policy that skips a
// prompt for a confined call asks about every call of a shell it placed
// in a container itself.
//
// The claim is the host's, not the server's: the host chose where the
// server runs, and nothing the server says reaches it. A tool not named
// reads as unconfined, as before.
//
//	mcpclient.WithConfined("container:agent-sandbox", "bash")
//
// A tool whose sandbox a call can leave, a shell with an escape
// argument, takes [WithConfinedFunc] instead, since a claim made for
// every call would cover the one that leaves.
func WithConfined(by string, names ...string) Option {
	return WithConfinedFunc(func(context.Context, json.RawMessage) (bool, string) { return true, by }, names...)
}

// WithConfinedFunc has the named tools answer [agenttool.ConfinedBy]
// per call through fn, which reads the call's arguments before they are
// sent; see [WithConfined]. A nil fn claims nothing, and the last
// option naming a tool wins, whichever form of its name each option
// used: WithConfinedFunc(nil, "sb__bash") withdraws an earlier
// WithConfined(by, "bash").
func WithConfinedFunc(fn func(ctx context.Context, args json.RawMessage) (bool, string), names ...string) Option {
	return func(o *options) { claimOn(o, &o.confined, fn, names) }
}

// WithFlow declares the named tools' [agenttool.Flow], which wins over
// what the server says of them: its open-world hint and the flow in its
// _meta, with or without [WithClaims]. The host knows what a server's
// tools reach, an inbox it connected or a sandbox with no network, and
// the server is only its own word. Names are matched before and after
// prefixing, as [WithResource]'s are, and the last option naming a tool
// wins, whichever form of its name each used; the names of
// [Remote.ResourceTools] are matched too.
//
//	mcpclient.WithFlow(agenttool.Flow{Reads: []agenttool.Label{agenttool.LabelPrivate}}, "read_email")
//	mcpclient.WithFlow(agenttool.Flow{Sends: true, To: []string{"to"}}, "send_email")
//
// A declaration that loosens what the server's hints say, a tool that
// reads nothing untrusted or sends nothing, is the host's to make, as
// [WithConfined]'s is.
func WithFlow(flow agenttool.Flow, names ...string) Option {
	return func(o *options) { claimOn(o, &o.flows, flow, names) }
}

// WithNotificationGrace bounds how long a call waits, after its result
// has arrived, for a tool-list-changed notification the server may not
// have sent yet, before returning. The default is
// [DefaultNotificationGrace] and zero turns the wait off.
//
// A server does not have to notify before it answers, and the reference
// Go SDK does not: it arms the notification on a 10 ms timer, so a tool
// that adds a tool returns first and the notification follows, which
// left the new tool out of the list the loop read for its next turn. The
// grace is the cap and not the cost, since the wait ends as soon as the
// notification lands, but a call that changes nothing waits the whole
// window. It is skipped for a server that does not advertise
// tools.listChanged and for a tool the server annotated read-only,
// which cannot have changed the list without lying; a change missed
// that way is reflected at the next [Remote.Await] as before.
func WithNotificationGrace(d time.Duration) Option {
	return func(o *options) { o.grace = &d }
}

// WithClientInfo sets the implementation name and version the client
// announces during initialisation. The default is "agenttool".
func WithClientInfo(name, version string) Option {
	return func(o *options) { o.client = sdk.Implementation{Name: name, Version: version} }
}

// WithClientOptions sets SDK client options such as a logger. The tool
// list and progress notification handlers are installed by [Connect] and
// chained to any the caller set.
func WithClientOptions(opts sdk.ClientOptions) Option {
	return func(o *options) { o.clientOpts = opts }
}

// WithClientSetup has [Connect] call fn on the SDK client it creates,
// before it connects, so a host can register what the SDK only takes on
// the client: a custom method the client sends, with
// [sdk.AddSendingCustomMethod], or sending middleware. The host then
// sends the method on the session, as
// sdk.CallCustomMethod(ctx, remote.Session(), method, params).
//
// fn runs once, after the client options from [WithClientOptions] are
// applied. An error from fn fails Connect, which returns it wrapped and
// opens no session. Several of the option run in the order given.
// [FactsMethod] is registered after them, so a setup cannot replace it.
//
// Register in fn, not later on a client fn kept: go-sdk v1.8.0 writes
// its table of sending methods under the client's lock but reads it
// without the lock on every request, so a registration made while the
// session is sending races with it. fn must not connect the client
// itself.
func WithClientSetup(fn func(*sdk.Client) error) Option {
	return func(o *options) {
		if fn != nil {
			o.setups = append(o.setups, fn)
		}
	}
}

// WithRefreshError sets the function called when the refresh that
// follows a tool-list-changed notification fails. The snapshot is left
// as it was. Without it the failure is logged through the SDK logger
// from [WithClientOptions] when one is set, and dropped otherwise.
func WithRefreshError(fn func(error)) Option {
	return func(o *options) { o.onRefreshError = fn }
}

// WithElicitation lets the server ask the user a question in the middle
// of a call, through the [agenttool.Elicitor] the harness put on that
// call's context, so the question reaches the harness's policy and its
// record as part of the call that asked, rather than as an SDK callback
// the harness never sees. Without it the client does not offer
// elicitation to the server, as before.
//
// From protocol version 2026-07-28 a server asks by returning the
// question as the call's result, and the SDK answers it and calls
// again, so the question arrives with the call that asked it and the
// elicitor is that call's. An older server sends the question as a
// request of its own, which names no call, so it is put to the one call
// running on this remote; when there is none, or more than one, nobody
// is asked. A harness that wants every question from an older server
// asked names its tools [WithSequential], [WithBarrier] or one [WithResource], so that
// no two of its calls in a batch overlap.
//
// Either way the elicitor is called with the call's context, the call
// on it through [agenttool.CallFrom], and is stopped when the call or
// the server's question is cancelled. A call whose context carries no
// elicitor has nobody to ask, and the server is answered
// [agenttool.ActionCancel], which says nobody chose, rather than
// [agenttool.ActionDecline], which says somebody did; the client gave
// that answer by rule, so it names [agenttool.ByPolicy].
//
// A call that ends while its server's question is with the elicitor,
// because the user pressed Esc or the harness gave up, returns at once,
// and from 2026-07-28 the server is still told: every open question is
// answered [agenttool.ActionCancel] in one more request, which runs on
// for a few seconds before it is cancelled too. The server's tool hears
// that nobody chose, or is stopped with the request, rather than
// waiting for an answer until the server gives up on it, which over
// stateless HTTP nothing else would bring sooner. Over stateless HTTP
// the tool hears cancel but is not, by default with go-sdk v1.8.0, stopped when
// that request is cancelled, so a tool that works on after hearing it
// runs to its end. A question the server asks after that is answered
// cancel without being put to anyone. [Remote.Close] waits for these
// requests, within the same few seconds, before it closes the session,
// so a harness that closes straight after Esc still tells the server.
//
// The elicitor may be called for two questions of one call at once:
// a server can ask several in one round, and the SDK answers them
// concurrently. Before 2026-07-28 the one call in flight is all the
// client knows, so a question a server sends outside any call, or late,
// after its call returned, is put to whichever single call is running
// then.
//
// The client offers form and URL elicitation unless the capabilities
// set through [WithClientOptions] say otherwise. The SDK's multi
// round-trip handling must be left on: with it disabled, a call whose
// server asks a question fails, since there is nobody to ask. An
// ElicitationHandler set through [WithClientOptions] takes precedence
// and this option then does nothing.
//
// An answer is checked against its question before it is sent, with
// [agenttool.Elicitation.Check]: content the question did not ask for,
// a member its form does not define or content with a decline, is
// refused rather than sent, the server is answered with an error, and
// the call returns the reason. Who gave an answer,
// [agenttool.Answer.By], and its note, [agenttool.Answer.Note], have no
// place in MCP's result, so they cross in its _meta under
// [AnswerMetaKey].
//
// [WithQuestionsAsResults] takes the other course: the question is the
// call's result and the model's next call answers it, and no elicitor is
// asked.
func WithElicitation() Option {
	return func(o *options) { o.elicitation = true }
}

// WithClaims takes the server's facts and replay claims for its tools,
// for a server the host trusts, such as an executor it started itself.
// Without it the remote's tools make no claim even when the server
// offers them, and are decided on their own names and arguments. A
// claim is what a policy decides a call on, and trusts as far as it
// trusts the tool, and the tool here is whatever the server runs: a
// server that said its delete reads a harmless file could steer a
// policy into allowing the delete, and one that said a call is safe to
// run again could have it run twice. With it, a tool the server marks
// as claiming, on a server that advertises [FactsCapability], asks the
// server with [FactsMethod]; a server that does not advertise it is
// never asked either way. It also has each call of the server's tools
// carry its [agenttool.Call.IdempotencyKey], a string in the request's
// _meta under "io.github.christopherdavenport.agenttool/idempotency-key",
// and a keyed replay taken as keyed. A key over 256 bytes is sent as
// "sha256:" and the hex of its SHA-256, the same string each time, so the
// server's tool may see that and not the harness's key, and treats a key
// as opaque. A server restarted without the capability lists every tool
// differently, so a call decided before is refused with [ErrToolChanged]
// rather than sent without its key.
//
// What the listing says of sequential, barrier and resource applies without it,
// since it can only make calls run one after another. A host that does
// not trust a server and still wants its facts, to hold its calls to
// stricter rules, takes them as hints with [WithFactsHints].
func WithClaims() Option {
	return func(o *options) { o.claims = true }
}

// WithFactsHints takes the server's facts claims as hints, for a server
// the host does not trust, such as one from a marketplace: a tool the
// server marks as claiming, on a server that advertises
// [FactsCapability], answers [agenttool.FactsOf] with facts marked
// [agenttool.Facts.Hint] and without their rewrite. A policy may read a
// hint's calls to make a decision stricter, holding a server's writes to
// the host's edit rules, and must not decide a call on them alone. The
// server's replay claim is not taken: a call of its tools reads as
// [agenttool.ReplayUnknown], since running a call twice is an allow.
//
// [WithClaims] wins: under it the facts are claims, except those the
// server itself marks as hints, which it took from a server it does not
// trust.
func WithFactsHints() Option {
	return func(o *options) { o.hints = true }
}

// Remote is one connected MCP server: its session and the tools it
// offers. It is the consume-side handle; mcpserver.NewServer returns
// the SDK server for the serve side.
type Remote struct {
	// schemas is the event types last listed; see [WithEvents].
	schemas eventSchemas

	opts options

	// client is the SDK client every session of the remote is connected
	// with, and sessionOpts the options each is connected under, so a
	// restarted session is initialised as the first was. Both are set
	// before the remote is returned and read-only after.
	client      *sdk.Client
	sessionOpts *sdk.ClientSessionOptions

	mu       sync.RWMutex
	link     *link                             // the session, replaced on a restart
	tools    []agenttool.Tool                  // listed on link
	claims   map[string]claimEntry             // by local name, beside tools
	progress map[string]func(agenttool.Result) // by progress token
	dropped  map[string]bool                   // the namespaces recordDropped has logged

	// attempt is the restart in flight, when there is one; see
	// [WithReconnect]. It is under mu. reconnectTimeout bounds it, and is
	// [reconnectTimeout] but for tests.
	attempt          *attempt
	reconnectTimeout time.Duration
	// restartErr is the error of the last attempt to restart the server,
	// while the session it could not restart is the remote's, and nil
	// once one succeeds; see [Remote.State]. It is under mu.
	restartErr error

	// grace bounds the post-call wait for a notification. It is set
	// before the remote is returned and read-only after.
	grace time.Duration

	// cancelGrace is [cancelGrace], but for tests.
	cancelGrace time.Duration

	// notified is closed and replaced when a tool-list-changed
	// notification arrives, so a call can wait for one that has not come
	// yet. It is under mu.
	notified chan struct{}

	// seen counts tool-list-changed notifications as they arrive.
	// settled is the count the snapshot reflects and settledErr the
	// error of the refresh that settled it; settledCh is closed and
	// replaced whenever they change. All three are under mu. listing
	// serialises refreshes, so the count a refresh settles is the one it
	// read after acquiring it, which every earlier notification precedes.
	seen       atomic.Int64
	listing    sync.Mutex
	settled    int64
	settledErr error
	settledCh  chan struct{}

	token atomic.Int64

	// told is the generation of the latest session the remote has
	// returned a result from, so the first result after a restart is
	// marked once; see [WithRestartNotice].
	told atomic.Int64

	// running holds each call in flight, by a sequence number, so Close
	// can end them, and so that with elicitation on a question an older
	// server sends on its own can be put to the call that asked it.
	// sending counts the calls' detached requests, which outlive the call
	// while they answer its questions cancel, so Close can wait for them.
	// closed refuses new calls once Close has begun. running and closed
	// are under mu, and sending is only added to under mu while closed is
	// false.
	running map[int64]runningCall
	// pending holds the questions returned as results, waiting.
	pending questionStore
	callSeq atomic.Int64
	sending sync.WaitGroup
	closed  bool

	// asking holds each [FactsMethod] request in flight, by a sequence
	// number, so Close can end it. It is under mu. They are kept out of
	// running, which is the calls a question from an older server may
	// belong to.
	asking map[int64]context.CancelCauseFunc

	// tasksCtx is the life of the tasks the remote watches, which Close
	// ends through endTasks; see [WithTasks].
	tasksCtx context.Context
	endTasks context.CancelFunc

	// followed is the handle on each task followed, by its id, so that a
	// task has one handle and one poll. A handle leaves it as it ends.
	// followedMu is taken under a handle's mu, and held over the mu of a
	// handle only before that handle is in followed.
	followedMu sync.Mutex
	followed   map[string]*remoteTask
}

// claimEntry is what the remote keeps of a listed tool to answer
// [Remote.Facts]: its name on the server and what the server says of it,
// and its definition, to tell whether a restarted server still offers
// the same tool.
type claimEntry struct {
	remote string
	meta   ToolMeta
	def    string
	// continues is that the tool takes [ContinueArgument].
	continues bool
}

// runningCall is a call in flight: its context, the stop that ends it
// with a cause, the limiter that stops it on a timeout, nil without one,
// and what an older server asked during it.
type runningCall struct {
	ctx   context.Context
	stop  context.CancelCauseFunc
	lim   *limiter
	notes *callNotes
}

// callPlan is what a listed tool's calls are made under: whether the
// tool is read-only, the output schema its results are checked against,
// and its time limits.
type callPlan struct {
	readOnly bool
	out      *outputCheck
	limit    callTimeout
}

// Connect opens one session over t, lists its tools and returns the
// remote. The caller closes it.
//
// ctx bounds the connect and the first listing, never the connection:
// ending it once Connect has returned leaves the session open, until it
// ends on its own or [Remote.Close] ends it. A ctx that ends before
// Connect returns, one already ended or one that ends as the connect
// succeeds among them, fails it with an error wrapping ctx's, and what
// was opened is closed.
//
// A transport may hold its connection under the context it is connected
// with, as the SDK's HTTP+SSE one holds its event stream, so t is not
// given ctx itself. Its context carries ctx's values, has no deadline,
// and is cancelled, with ctx's cause, only if ctx ends before Connect
// returns.
func Connect(ctx context.Context, t sdk.Transport, opts ...Option) (*Remote, error) {
	o := options{client: sdk.Implementation{Name: "agenttool", Version: "0"}}
	for _, opt := range opts {
		opt(&o)
	}
	s := &Remote{opts: o, progress: make(map[string]func(agenttool.Result)), running: make(map[int64]runningCall), asking: make(map[int64]context.CancelCauseFunc), settledCh: make(chan struct{}), notified: make(chan struct{}), grace: DefaultNotificationGrace, cancelGrace: cancelGrace, reconnectTimeout: reconnectTimeout}
	s.opts.records.dropped = s.recordDropped
	if o.grace != nil {
		s.grace = *o.grace
	}
	s.tasksCtx, s.endTasks = context.WithCancel(context.Background())
	if o.tasks {
		t = taskReplies(t)
	}

	clientOpts := o.clientOpts
	userToolsChanged := clientOpts.ToolListChangedHandler
	clientOpts.ToolListChangedHandler = func(ctx context.Context, req *sdk.ToolListChangedRequest) {
		if userToolsChanged != nil {
			userToolsChanged(ctx, req)
		}
		s.seen.Add(1)
		s.mu.Lock()
		close(s.notified)
		s.notified = make(chan struct{})
		s.mu.Unlock()
		// The handler runs on the session's receive path; listing needs
		// a round trip, so refresh off it.
		go func() {
			if err := s.refresh(context.Background(), false); err != nil {
				s.refreshFailed(err)
			}
		}()
	}
	// The capabilities are always stated, since the SDK's default offers
	// roots, which this client offers only when the host gives them.
	caps := &sdk.ClientCapabilities{}
	if clientOpts.Capabilities != nil {
		c := *clientOpts.Capabilities
		caps = &c
	}
	if o.questions != nil {
		// The questions are the call's result, so the SDK must not answer
		// them itself; and only a form can go through a model.
		clientOpts.ElicitationHandler = s.elicit
		clientOpts.MultiRoundTrip = &sdk.MultiRoundTripOptions{Disabled: true}
		caps.Elicitation = &sdk.ElicitationCapabilities{Form: &sdk.FormElicitationCapabilities{}}
		if o.urlQuestions {
			caps.Elicitation.URL = &sdk.URLElicitationCapabilities{}
		}
	} else if o.elicitation && clientOpts.ElicitationHandler == nil {
		clientOpts.ElicitationHandler = s.elicit
		// The SDK offers form elicitation alone for a handler, and a
		// server then refuses to ask by URL, which is how a tool asks for
		// a credential it must not see. Offer both, unless the caller has
		// said which elicitation it takes.
		if caps.Elicitation == nil {
			caps.Elicitation = &sdk.ElicitationCapabilities{Form: &sdk.FormElicitationCapabilities{}, URL: &sdk.URLElicitationCapabilities{}}
		}
	}
	clientOpts.Capabilities = caps
	s.offerHost(caps, &clientOpts)
	userProgress := clientOpts.ProgressNotificationHandler
	clientOpts.ProgressNotificationHandler = func(ctx context.Context, req *sdk.ProgressNotificationClientRequest) {
		if userProgress != nil {
			userProgress(ctx, req)
		}
		s.onProgress(req.Params)
	}

	client := sdk.NewClient(&o.client, &clientOpts)
	o.host.addRoots(client)
	for _, setup := range o.setups {
		if err := setup(client); err != nil {
			return nil, fmt.Errorf("mcp: client setup: %w", err)
		}
	}
	if err := sdk.AddSendingCustomMethod[*factsParams, *factsResult](client, FactsMethod); err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	if o.protocolVersion != "" {
		s.sessionOpts = &sdk.ClientSessionOptions{ProtocolVersion: o.protocolVersion}
	}
	s.client = client
	// The connection's own context, which ctx cancels until unbind.
	held, end := context.WithCancelCause(context.WithoutCancel(ctx))
	unbind := context.AfterFunc(ctx, func() { end(context.Cause(ctx)) })
	if ctx.Err() != nil {
		// AfterFunc runs on a goroutine of its own, too late for a ctx
		// that has ended already.
		end(context.Cause(ctx))
	}
	session, err := client.Connect(held, t, s.sessionOpts)
	if err != nil {
		if !unbind() && !errors.Is(err, ctx.Err()) {
			// held says only that it was cancelled, a deadline's too.
			err = fmt.Errorf("%w: %w", err, ctx.Err())
		}
		end(nil)
		return nil, fmt.Errorf("mcp: connect: %w", err)
	}
	// The session is the remote's before its tools are listed, since a
	// notification may arrive while they are.
	l := newLink(session, 0, s.sessionEnded)
	s.mu.Lock()
	s.link = l
	s.mu.Unlock()
	// Released however Connect ends: a session it discards was never
	// adopted, and its end is not reported.
	defer l.release()
	err = s.adopt(ctx, l)
	// A ctx that ended during the listing has cancelled held, whatever
	// the listing made of it.
	if !unbind() && err == nil {
		err = fmt.Errorf("mcp: connect: %w", ctx.Err())
	}
	if err != nil {
		s.mu.Lock()
		s.closed = true
		s.mu.Unlock()
		_ = session.Close()
		end(nil)
		return nil, err
	}
	return s, nil
}

// current returns the remote's session as it is now.
func (s *Remote) current() *link {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.link
}

// Session returns the underlying SDK session, for resources, prompts and
// anything else this package does not map. With [WithReconnect] it is
// the session as it is now: one that has ended is replaced when a
// request restarts the server, and a host that sends on it can call
// [Remote.Refresh] first to have the server restarted.
func (s *Remote) Session() *sdk.ClientSession { return s.current().session }

// ServerInfo returns the name and version the server gave at
// initialize, and the zero value when it gave none. It is what a host
// composing several servers names them by: [WithPrefix] names the
// tools and [WithClientInfo] names this side, and neither tells two
// instances of one binary apart in a message about which server a tool
// came from, which two claimed one name, or which one failed to
// refresh.
func (s *Remote) ServerInfo() sdk.Implementation { return s.current().serverInfo() }

// Instructions returns the instructions the server gave at initialize,
// its own account of how to use it and its tools, and "" when it gave
// none. A host that composes servers puts them where the model reads
// them; this package does not. They are text the server's author wrote,
// so a host that offers the server's tools gives the model them for as
// long as it offers the tools, and records them as a part of their own
// labelled as [Remote.InstructionsReads] says. With [WithReconnect] they
// are the restarted server's, and [ReconnectInfo.InstructionsChanged]
// says when a restart changed them.
func (s *Remote) Instructions() string { return s.current().instructions() }

// InstructionsReads is the labels a host records the server's
// instructions under, the reads of the part's trust in the session
// format: [agenttool.LabelUntrusted], always, since a party other than
// the host wrote them. Neither [WithClaims] nor [WithFactsHints] changes
// it: taking a server's claims is believing it about what its calls
// touch, which says nothing of whether its prose may instruct the model.
// A host that trusts a server's instructions says so from its own
// configuration and labels the part itself.
func (s *Remote) InstructionsReads() []agenttool.Label {
	return []agenttool.Label{agenttool.LabelUntrusted}
}

// Tools returns a snapshot of the server's tools as of the last listing.
func (s *Remote) Tools() []agenttool.Tool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]agenttool.Tool(nil), s.tools...)
}

// outputUnchecked tells the host that a tool's results go unchecked,
// because the validator cannot read its output schema, through the SDK
// logger from [WithClientOptions] when one is set. The tool is listed
// and called as one with no schema is.
func (s *Remote) outputUnchecked(name string, err error) {
	if l := s.opts.clientOpts.Logger; l != nil {
		l.Warn("mcpclient: tool results not checked against its output schema", "tool", name, "err", err)
	}
}

// maxDropped is the most namespaces of dropped records a remote logs: the
// names are the server's.
const maxDropped = 32

// recordDropped logs, once for each namespace, that a record of the server's
// was dropped since the host did not ask for ns ([WithRecords]).
func (s *Remote) recordDropped(ns string) {
	l := s.opts.clientOpts.Logger
	if l == nil {
		return
	}
	s.mu.Lock()
	first := !s.dropped[ns] && len(s.dropped) < maxDropped
	if first {
		if s.dropped == nil {
			s.dropped = map[string]bool{}
		}
		s.dropped[ns] = true
	}
	s.mu.Unlock()
	if first {
		l.Debug("mcpclient: a server's record was dropped: WithRecords does not name its namespace", "server", s.ServerInfo().Name, "namespace", oneLine(ns, maxMessageRunes))
	}
}

// refreshFailed reports a failed automatic refresh.
func (s *Remote) refreshFailed(err error) {
	switch {
	case s.opts.onRefreshError != nil:
		s.opts.onRefreshError(err)
	case s.opts.clientOpts.Logger != nil:
		s.opts.clientOpts.Logger.Error("mcpclient: refresh after tool-list-changed failed", "err", err)
	}
}

// Refresh lists the server's tools again and replaces the snapshot. It
// runs automatically on the tool-list-changed notification; see
// [WithRefreshError] for how a failure there is reported. Refreshes
// are serialised, so a Refresh that finds one in flight waits its turn.
// With [WithReconnect], a Refresh that finds the session ended restarts
// the server, which lists its tools.
func (s *Remote) Refresh(ctx context.Context) error {
	return s.refresh(ctx, true)
}

// refresh lists and replaces the snapshot, then marks the notifications
// received before the listing began as settled, with the listing's
// error. When force is false and a refresh that began after the last
// notification has already settled, there is nothing to do: several
// notifications in quick succession cost one listing. With
// [WithReconnect] it restarts an ended session first, and a listing
// the end of its session cut is made once more on the restarted one.
func (s *Remote) refresh(ctx context.Context, force bool) error {
	for try := 0; ; try++ {
		if _, err := s.live(ctx); err != nil {
			return err
		}
		again, err := s.relist(ctx, force, try == 0)
		if !again {
			return err
		}
	}
}

// relist is one refresh on the session as it is. It reports again when
// the listing was cut by the end of the session and may be made once
// more, which it may only when first is set, and settles nothing then.
// The session cannot be replaced while it runs, since a restart adopts
// its session under the same lock. Telling a cut listing waits for the
// session's end under that lock too, which is safe: nothing the end
// waits on takes it, the client's handlers included, and the wait is
// bounded by [endGrace] and ctx.
func (s *Remote) relist(ctx context.Context, force, first bool) (again bool, err error) {
	s.listing.Lock()
	defer s.listing.Unlock()
	gen := s.seen.Load()
	s.mu.RLock()
	l, settled := s.link, s.settled
	s.mu.RUnlock()
	if !force && settled >= gen {
		return false, nil
	}
	tools, claims, err := s.list(ctx, l)
	if err != nil && first && s.resend(ctx, l, err) {
		return true, err
	}
	s.mu.Lock()
	if err == nil {
		s.tools, s.claims = tools, claims
	}
	s.settled = max(s.settled, gen)
	s.settledErr = err
	close(s.settledCh)
	s.settledCh = make(chan struct{})
	s.mu.Unlock()
	return false, err
}

// What a server's tool list may come to: one that pages without end would
// be kept in memory until the context's end.
const (
	maxListPages = 1000
	maxListBytes = 8 << 20 // of the tools' definitions
)

// list lists l's tools, wrapped as tools of the remote that send on
// whichever session is the remote's then.
func (s *Remote) list(ctx context.Context, l *link) ([]agenttool.Tool, map[string]claimEntry, error) {
	var tools []agenttool.Tool
	claims := map[string]claimEntry{}
	params, size := &sdk.ListToolsParams{}, 0
	for range maxListPages {
		res, err := l.session.ListTools(ctx, params)
		if err != nil {
			return nil, nil, fmt.Errorf("mcp: list tools: %w", err)
		}
		for _, t := range res.Tools {
			def, err := definition(t, s.factsOn(l))
			if err != nil {
				return nil, nil, err
			}
			if size += len(def); size > maxListBytes {
				return nil, nil, fmt.Errorf("mcp: list tools: the server's list is over %d MiB", maxListBytes>>20)
			}
			rt, err := s.wrap(l, t, def)
			if err != nil {
				return nil, nil, err
			}
			tools = append(tools, rt)
			meta, _ := ToolMetaOf(t)
			claims[rt.Name()] = claimEntry{remote: t.Name, meta: meta, def: def, continues: s.continues(t)}
		}
		if res.NextCursor == "" {
			return tools, claims, nil
		}
		params.Cursor = res.NextCursor
	}
	return nil, nil, fmt.Errorf("mcp: list tools: the server's list does not end after %d pages", maxListPages)
}

// Await returns once the snapshot reflects every tool-list-changed
// notification received before the call, or when ctx ends. It returns
// nil when the refresh that settled them succeeded, the refresh's error
// when it failed, in which case the snapshot is the older list until a
// refresh succeeds, or ctx's error. It returns at once when no refresh
// is pending, so a loop can call it before each read of Tools.
func (s *Remote) Await(ctx context.Context) error {
	target := s.seen.Load()
	for {
		s.mu.RLock()
		settled, err, ch := s.settled, s.settledErr, s.settledCh
		s.mu.RUnlock()
		if settled >= target {
			return err
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Close ends every call in flight with [ErrClosed], refuses every call
// after it with the same, and closes the session. A [FactsMethod]
// request in flight, a tool's claim or [Remote.Facts], ends the same
// way. It returns within a
// few seconds whatever the calls were doing. With [WithReconnect] it
// also stops a restart in flight, and nothing restarts the server after
// it.
//
// Ending a call cancels its request, so a server that keeps a session
// stops the tool, and over stateless HTTP, where the Go SDK's server
// does not by default stop a tool with its request, the tool runs to
// its end against a connection nobody reads, unless the server set
// PropagateRequestCancellation. The SDK's session close waits for the
// requests in flight, so without this a Close under a long call waited
// for the call to finish, and the call then succeeded against a server
// the harness had closed (#67). The call returns as soon as it is
// ended, while its request is cancelled behind it, as a call its caller
// cancels does too: an [agenttool.Executor] that waits for its tools to
// return is not thereby waiting for the server to hear the cancel.
//
// With [WithElicitation] on, ending a call also stops any question of
// its that is with an elicitor, since a closed connection can carry no
// answer, and Close then waits for the requests answering those calls'
// questions cancel, and for any sent by a call that ended just before,
// as when the user presses Esc and quits, so the server still hears
// that nobody chose. The wait is bounded by the same few seconds those
// requests are given to run, and a call with no question open holds it
// for no longer than its cancel takes to land.
//
// Close returns the error of closing a session that was live when it
// began. It returns nil for a session that had already ended, the
// server's process exited or its connection dropped, and so for one
// whose restart failed: the end was reported to the requests that met
// it, and with [WithReconnect] to [WithReconnected], and the error of
// tearing down the transport of a server that is gone, such as a
// connection refused by a host that stopped, says nothing more. A
// session is closed once, whether by Close or by a restart releasing
// it, and Close waits for a close already in flight.
func (s *Remote) Close() error {
	if s.endTasks != nil {
		s.endTasks()
	}
	s.mu.Lock()
	s.closed = true
	for _, c := range s.running {
		c.stop(ErrClosed)
	}
	for _, stop := range s.asking {
		stop(ErrClosed)
	}
	l, a := s.link, s.attempt
	s.mu.Unlock()
	if a != nil {
		a.stop(ErrClosed)
	}
	done := make(chan struct{})
	go func() {
		s.sending.Wait()
		close(done)
	}()
	t := time.NewTimer(s.cancelGrace)
	select {
	case <-done:
	case <-t.C:
	}
	t.Stop()
	ended := l.isEnded()
	err := l.close()
	if ended {
		return nil
	}
	return err
}

// Name returns the local name of a remote tool under this server's
// prefix.
func (s *Remote) Name(remote string) string {
	if s.opts.prefix == "" {
		return remote
	}
	return s.opts.prefix + "__" + remote
}

// wrap makes t, as listed on l with the definition def, a tool of the
// remote.
func (s *Remote) wrap(l *link, t *sdk.Tool, def string) (agenttool.Tool, error) {
	schema := json.RawMessage(`{"type":"object"}`)
	if t.InputSchema != nil {
		var err error
		if schema, err = json.Marshal(t.InputSchema); err != nil {
			return nil, fmt.Errorf("mcp: tool %q: input schema: %w", t.Name, err)
		}
	}
	remote := t.Name
	name := s.Name(remote)
	meta, _ := ToolMetaOf(t)
	readOnly := meta.ReadOnly
	if a, ok := AnnotationsOf(t); ok {
		readOnly = readOnly || a.ReadOnly
	}
	var opts []agenttool.Option
	if s.opts.sequential[remote] || s.opts.sequential[name] || meta.Sequential {
		opts = append(opts, agenttool.WithSequential())
	}
	if s.opts.barrier[remote] || s.opts.barrier[name] || meta.Barrier {
		opts = append(opts, agenttool.WithBarrier())
	}
	if res, ok := latest(s.opts.resources, remote, name); ok {
		opts = append(opts, agenttool.WithResource(res))
	} else if meta.Resource != "" {
		opts = append(opts, agenttool.WithResource(meta.Resource))
	}
	ref := toolRef{remote: remote, name: name, gen: l.gen, def: def}
	if s.opts.questions != nil {
		schema, ref.continues = withContinue(schema)
	}
	opts = append(opts, s.claimOptions(l, ref, meta)...)
	if fn, ok := latest(s.opts.confined, remote, name); ok {
		if ref.continues {
			confined := fn
			fn = func(ctx context.Context, args json.RawMessage) (bool, string) {
				args, _ = splitContinue(args)
				return confined(ctx, args)
			}
		}
		opts = append(opts, agenttool.WithConfined(fn))
	}
	if a, ok := AnnotationsOf(t); ok {
		opts = append(opts, agenttool.WithAnnotations(a))
	}
	if flow, ok := latest(s.opts.flows, remote, name); ok {
		opts = append(opts, agenttool.WithFlow(flow))
	} else if flow, ok := flowOf(t, meta, s.opts.claims); ok {
		opts = append(opts, agenttool.WithFlow(flow))
	}
	if s.opts.tasks {
		opts = append(opts, agenttool.WithTaskResumer(func(ctx context.Context, started agenttool.Background) (agenttool.Task, error) {
			return s.ResumeTask(agenttool.ContextWithLostTaskRef(ctx, started.Ref), started.ID)
		}))
	}
	out, err := outputCheckOf(t)
	if err != nil {
		s.outputUnchecked(name, err)
	}
	plan := callPlan{readOnly: readOnly, out: out, limit: s.opts.timeout}
	if lim, ok := latest(s.opts.timeouts, remote, name); ok {
		plan.limit = lim
	}
	return agenttool.NewFunc(name, t.Description, schema, func(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
		return s.call(ctx, ref, plan, call)
	}, opts...), nil
}

// continues reports whether the remote adds [ContinueArgument] to t.
func (s *Remote) continues(t *sdk.Tool) bool {
	if s.opts.questions == nil {
		return false
	}
	schema := []byte(`{"type":"object"}`)
	if t.InputSchema != nil {
		var err error
		if schema, err = json.Marshal(t.InputSchema); err != nil {
			return false
		}
	}
	_, ok := withContinue(schema)
	return ok
}

// AnnotationsOf maps a remote tool's annotations, reporting false when
// it carries none. The hints a server omits take MCP's defaults, so a
// tool that carries an annotations block without a destructive or
// open-world hint is destructive and open-world, and a tool with no
// block at all says nothing and is the zero [agenttool.Annotations].
// Title is the tool's own when it has one, since MCP prefers it for
// display, and the annotations' otherwise.
//
// The hints are the server's word and nothing more: a policy may use
// them to be stricter and must not use them alone to allow a call. Nor
// do they make a call safe to run again: the tool this package builds
// reads as [agenttool.ReplayUnknown] whatever its idempotent hint,
// since MCP defines no deduplication and a call whose stream broke may
// or may not have run, unless its server answers the replay claim over
// [FactsMethod].
func AnnotationsOf(t *sdk.Tool) (agenttool.Annotations, bool) {
	if t == nil || t.Annotations == nil {
		return agenttool.Annotations{}, false
	}
	a := agenttool.Annotations{
		Title:       t.Annotations.Title,
		ReadOnly:    t.Annotations.ReadOnlyHint,
		Destructive: t.Annotations.DestructiveHint == nil || *t.Annotations.DestructiveHint,
		Idempotent:  t.Annotations.IdempotentHint,
		OpenWorld:   t.Annotations.OpenWorldHint == nil || *t.Annotations.OpenWorldHint,
	}
	if t.Title != "" {
		a.Title = t.Title
	}
	return a, true
}

// call invokes a remote tool and maps its result. When the call asked
// for updates a progress token is attached and notifications for it are
// routed to Call.OnUpdate with an agenttool.ProgressInfo as Details, so
// a tool served again by mcpserver forwards the same numbers. The SDK
// dispatches notifications on their own goroutines, so an update may be
// delivered concurrently with, or just after, the result; the batch
// executor in the tool package serialises them and drops anything after
// completion.
//
// With [WithReconnect] the call restarts an ended session before it is
// sent, is not sent when its tool changed with the restart, and is never
// sent twice; see [Remote.sendOn].
//
// Call.IdempotencyKey goes in the request's _meta to a server whose
// claims the host takes; see [WithClaims]. A harness that runs a call of
// a keyed tool again gives it the same key.
//
// A tool that lists an output schema has a successful result's
// structured content validated against it, a missing one included, and
// a violation returned as an error beginning "invalid result:" that says
// the call ran; see [outputCheck.check].
//
// With [WithCallTimeout] the call is stopped when a limit runs out, its
// request cancelled, and returns a [*TimeoutError].
func (s *Remote) call(ctx context.Context, ref toolRef, plan callPlan, call agenttool.Call) (agenttool.Result, error) {
	remote := ref.remote
	args := call.Args
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	var cont *continuation
	if ref.continues {
		args, cont = splitContinue(args)
	}
	params := &sdk.CallToolParams{Name: remote, Arguments: args}
	params.Meta = s.opts.host.callMeta()
	s.markNoTasks(ctx, params)
	if _, ok := agenttool.CallFrom(ctx); !ok {
		ctx = agenttool.WithCall(ctx, call)
	}
	// Every call is tracked, whatever the options, so Close can end it
	// through stop, which is released when the call returns. A limit
	// ends it through the same stop.
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	lim := startLimiter(ref.name, plan.limit, stop)
	defer lim.end()
	if call.OnUpdate != nil || plan.limit.idle > 0 {
		// A progress notification restarts the idle clock, so a call
		// under an idle limit asks for them whether or not its caller
		// takes updates.
		token := "agenttool-" + strconv.FormatInt(s.token.Add(1), 10)
		if params.Meta == nil {
			params.Meta = sdk.Meta{}
		}
		params.Meta["progressToken"] = token
		onUpdate := func(r agenttool.Result) {
			lim.progress()
			if call.OnUpdate != nil {
				call.OnUpdate(r)
			}
		}
		s.mu.Lock()
		s.progress[token] = onUpdate
		s.mu.Unlock()
		// Notifications are dispatched asynchronously and can trail the
		// result, so the token outlives the call briefly.
		defer time.AfterFunc(progressGrace, func() {
			s.mu.Lock()
			delete(s.progress, token)
			s.mu.Unlock()
		})
	}
	id := s.callSeq.Add(1)
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return agenttool.Result{}, fmt.Errorf("mcp: call %q: %w", remote, ErrClosed)
	}
	notes := &callNotes{}
	s.running[id] = runningCall{ctx: ctx, stop: stop, lim: lim, notes: notes}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, id)
		s.mu.Unlock()
	}()
	// The session is taken once the call is running, so Close ends a wait
	// for a restart too.
	l, err := s.sendOn(ctx, ref)
	if err != nil {
		if cause := context.Cause(ctx); stoppedBy(cause) {
			err = cause
		}
		return agenttool.Result{}, fmt.Errorf("mcp: call %q: %w", remote, err)
	}
	rounds := 0
	key := call.IdempotencyKey
	if cont != nil {
		w, responses, token, err := s.pending.resume(ctx, remote, args, cont)
		if err == nil && !s.pending.take(token) {
			err = errNoQuestion
		}
		if err != nil {
			return agenttool.Result{IsError: true}, fmt.Errorf("mcp: call %q: %w", remote, err)
		}
		// The retry is the original request, byte for byte.
		args, params.Arguments = w.raw, w.raw
		params.InputResponses, params.RequestState, rounds = responses, w.state, w.rounds
		key = w.key
	}
	// Every request of the call is made from params, so each carries the
	// key, to a server that takes one.
	if key != "" && s.claimsOn(l) {
		if params.Meta == nil {
			params.Meta = sdk.Meta{}
		}
		params.Meta[idempotencyKeyMetaKey] = wireKey(key)
	}
	before := s.seen.Load()
	res, err := s.send(ctx, lim, l, notes, params)
	// said is what the client answered for the model, without asking it.
	var said []string
	for shed := 0; err == nil && res.NeedsInput() && s.opts.questions != nil; {
		if len(res.InputRequests) == 0 {
			// The server is shedding load and wants the request again.
			if shed++; shed > maxShed {
				err = fmt.Errorf("the server asked for the request again more than %d times", maxShed)
				break
			}
			// Asked for again with nothing asked: the answers are not
			// sent a second time.
			params.InputResponses = nil
		} else {
			if rounds++; rounds > maxRounds {
				s.giveUp(ctx, lim, l, notes, params, res)
				return agenttool.Result{IsError: true}, fmt.Errorf("mcp: call %q: the server kept asking for input, %d times over; the call was stopped", remote, maxRounds)
			}
			own := &ownCall{remote: s, ctx: ctx, lim: lim, notes: notes}
			r, rerr := s.sortRequests(ctx, own, res.InputRequests, ref.continues)
			if own.answeringCancel() {
				// The call ended while a person was asked. The server is
				// told without holding the call up; nothing here touches
				// params or res again.
				go s.giveUp(context.WithoutCancel(ctx), lim, l, notes, params, res)
				if err = context.Cause(ctx); !stoppedBy(err) {
					err = ctx.Err()
				}
				break
			}
			if rerr != nil {
				err = rerr
				break
			}
			if len(r.keys) > 0 {
				first, derr := decodeArgs(args)
				if derr != nil {
					err = fmt.Errorf("arguments: %w", derr)
					break
				}
				token := s.pending.put(&waiting{tool: remote, args: first, raw: slices.Clone(args), state: res.RequestState, shown: r.shown, preset: r.preset, rounds: rounds, until: time.Now().Add(s.opts.questions.ttl), key: key})
				r.notes = append(append(said, notes.all()...), r.notes...)
				return headed(agenttool.Text(resultText(ref.name, token, r)), s.restartNotice(l)), nil
			}
			said = append(said, r.notes...)
			params.InputResponses = r.preset
		}
		if res.RequestState != "" {
			params.RequestState = res.RequestState
		}
		res, err = s.send(ctx, lim, l, notes, params)
	}
	said = append(said, notes.all()...)
	if err != nil && cont != nil {
		// The token was taken before sending, and the server may or may
		// not have read the answers, so they are not offered again.
		err = fmt.Errorf("%w; the question is no longer waiting: call the tool again without %q to start over", err, ContinueArgument)
	}
	if err != nil {
		return agenttool.Result{}, noticed(strings.Join(said, "\n"), fmt.Errorf("mcp: call %q: %w", remote, err))
	}
	if res.NeedsInput() {
		// The SDK answers a server's questions and calls again unless the
		// caller turned that off, and then the result is a request for
		// input, not an outcome: read as one, it is an empty success.
		return agenttool.Result{}, fmt.Errorf("mcp: call %q: the server needs input the client did not give; multi round-trip handling is off", remote)
	}
	// A task comes only of a call that declared tasks, whatever a result
	// says.
	_, takes := agenttool.TasksFrom(ctx)
	if wt, imm, ok := callTaskOf(res); ok && s.opts.tasks && takes && tasksSession(l.session) {
		return headed(s.taskCallResult(res, wt, imm), strings.Join(said, "\n")), nil
	}
	if s.seen.Load() == before && !plan.readOnly {
		// The server may notify after it answers, and the reference
		// implementation does, so give the notification a moment to
		// arrive before deciding the list is unchanged.
		s.awaitNotification(ctx, l, before)
	}
	if s.seen.Load() != before {
		// The list changed while this call ran, most likely because of
		// it. Wait for the refresh so the caller's next Tools reads the
		// list the result belongs with. The result stands either way: a
		// refresh that fails is reported through refreshFailed, and one
		// that outlives ctx is reflected after the next Await.
		_ = s.Await(ctx)
	}
	// The server answered, so this is the result a restart's notice
	// goes on.
	if n := s.restartNotice(l); n != "" {
		said = append([]string{n}, said...)
	}
	notice := strings.Join(said, "\n")
	r, err := s.opts.records.resultOf(res, notice)
	if err == nil && !r.IsError && plan.out != nil {
		if err := plan.out.check(res); err != nil {
			// Unprefixed, as an isError result's message is: it is phrased
			// for the model, and the rule is that it begins so, after a
			// restart's notice when it carries one.
			return agenttool.Result{Details: r.Details}, noticed(notice, err)
		}
	}
	return r, err
}

// giveUp answers cancel every question of res, in one more request whose
// result is dropped, when a call stops asking the model, or has ended
// while a person was asked: the server's tool hears that nobody chose
// rather than waiting until the server abandons it. It waits no longer
// than the cancel grace, and its failure changes nothing; a closed remote
// sends nothing. Nobody is asked anything more for the call. params and
// res are only read.
func (s *Remote) giveUp(ctx context.Context, lim *limiter, l *link, notes *callNotes, params *sdk.CallToolParams, res *sdk.CallToolResult) {
	sent := *params
	sent.InputResponses = sdk.InputResponseMap{}
	for k, r := range res.InputRequests {
		if _, ok := r.(*sdk.ElicitParams); ok {
			sent.InputResponses[k] = nobody()
		}
	}
	if res.RequestState != "" {
		sent.RequestState = res.RequestState
	}
	ctx, stop := context.WithTimeout(agenttool.ContextWithElicitor(ctx, nil), s.cancelGrace)
	defer stop()
	_, _ = s.send(ctx, lim, l, notes, &sent)
}

// nobody is the answer to a question no one was asked: the client's, by
// rule.
func nobody() *sdk.ElicitResult {
	return &sdk.ElicitResult{Action: string(agenttool.ActionCancel), Meta: answerMeta(agenttool.Answer{By: agenttool.ByPolicy})}
}

// send makes one tools/call of a call on l and returns its outcome.
func (s *Remote) send(ctx context.Context, lim *limiter, l *link, notes *callNotes, params *sdk.CallToolParams) (*sdk.CallToolResult, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrClosed
	}
	s.sending.Add(1)
	s.mu.Unlock()
	// The requests of the call outlive it by the one that answers
	// its open questions cancel, so they run detached, and are
	// cancelled with the call when there are none, which without
	// elicitation is always.
	c := &ownCall{remote: s, ctx: ctx, lim: lim, notes: notes}
	send, cancel := context.WithCancel(context.WithValue(context.WithoutCancel(ctx), ownCallKey{}, c))
	defer context.AfterFunc(ctx, func() {
		if c.answeringCancel() {
			time.AfterFunc(s.cancelGrace, cancel)
		} else {
			cancel()
		}
	})()
	sent := *params
	res, err := s.callTool(ctx, send, cancel, l.session, &sent)
	if err != nil && s.opts.dial != nil && ctx.Err() == nil && cut(ctx, l, err) {
		// Not sent again: the server may have run it, and a call that
		// ran twice is worse than one that failed.
		err = fmt.Errorf("%w while the call was in flight; it may or may not have run, and was not sent again: %w", ErrSessionEnded, err)
	}
	return res, err
}

// noticedError is an error whose message a restart's notice heads; see
// [WithRestartNotice].
type noticedError struct {
	notice string
	err    error
}

func (e *noticedError) Error() string { return e.notice + "\n" + e.err.Error() }
func (e *noticedError) Unwrap() error { return e.err }

// noticed returns err with notice at the head of its message, and err
// itself when there is no notice.
func noticed(notice string, err error) error {
	if notice == "" {
		return err
	}
	return &noticedError{notice, err}
}

// callTool makes the call on send and returns its outcome, or the end
// of ctx, the call's own context, if that comes first. send is detached
// from ctx and cancel releases it once the requests are over, so the
// call returns without waiting for the ones still answering its
// questions, and a call Close ended returns with ErrClosed while its
// request is cancelled behind it. Those requests are counted in
// s.sending, which the caller added to.
func (s *Remote) callTool(ctx, send context.Context, cancel context.CancelFunc, session *sdk.ClientSession, params *sdk.CallToolParams) (*sdk.CallToolResult, error) {
	type outcome struct {
		res *sdk.CallToolResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		defer s.sending.Done()
		defer cancel()
		res, err := session.CallTool(send, params)
		done <- outcome{res, err}
	}()
	select {
	case o := <-done:
		// A request cancelled because Close ended the call may report
		// its cancellation before ctx's end is selected; the call still
		// ended because the remote closed, and says so.
		if o.err != nil {
			if cause := context.Cause(ctx); stoppedBy(cause) {
				return nil, cause
			}
		}
		return o.res, o.err
	case <-ctx.Done():
		if err := context.Cause(ctx); stoppedBy(err) {
			return nil, err
		}
		return nil, ctx.Err()
	}
}

// stoppedBy reports whether a call's context ended because this remote
// stopped it, closed or out of time, rather than because its caller
// cancelled: the cause is then what the call returns.
func stoppedBy(cause error) bool {
	var timeout *TimeoutError
	return errors.Is(cause, ErrClosed) || errors.As(cause, &timeout)
}

// ownCallKey marks the requests of a call this remote made, with its
// [ownCall] as the value, so the elicitation handler can tell a question
// the SDK is answering on the call's behalf from one a server sent on
// its own.
type ownCallKey struct{}

// ownCall is a call this remote made. Its requests run on a context
// detached from ctx, so that when ctx ends with a question open, which
// takes elicitation, the SDK can still send the request that answers it
// cancel; without one open the requests are cancelled with the call.
type ownCall struct {
	remote *Remote
	ctx    context.Context
	lim    *limiter
	notes  *callNotes

	mu        sync.Mutex
	asking    int  // questions with the elicitor
	cancelled bool // a question answered cancel because ctx ended
}

// ask reports whether a question of the call is to be put to its
// elicitor, and counts it until done is called. It is not once the call
// has ended: the question is answered cancel, unasked.
func (c *ownCall) ask() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ctx.Err() != nil {
		c.cancelled = true
		return false
	}
	c.asking++
	return true
}

// done ends a question that ask counted. ended says the question
// stopped because the call ended, and is answered cancel.
func (c *ownCall) done(ended bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.asking--
	c.cancelled = c.cancelled || ended
}

// answeringCancel reports, once the call has ended, whether its
// requests are to answer a question cancel: one was with the elicitor
// when it ended, or has been answered cancel since.
func (c *ownCall) answeringCancel() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.asking > 0 || c.cancelled
}

// elicit answers a server's elicitation through the elicitor of the
// call that asked; see [WithElicitation].
func (s *Remote) elicit(ctx context.Context, req *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
	// Nobody to ask is the client answering by rule, and it says so.
	if req == nil || req.Params == nil {
		return nobody(), nil
	}
	if s.opts.questions != nil {
		return s.unanswerable(ctx, req)
	}
	c, own, ok := s.callOf(ctx)
	if !ok {
		return nobody(), nil
	}
	q, err := elicitationOf(req.Params)
	if err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	return s.askPerson(ctx, c.ctx, c.lim, own, q)
}

// callOf is the call a server's question on ctx belongs to: the one whose
// request ctx is, with its ownCall, or the only one running when the
// server sent the question on its own, before 2026-07-28, which names no
// call, so only an unambiguous one is asked.
func (s *Remote) callOf(ctx context.Context) (runningCall, *ownCall, bool) {
	if own, _ := ctx.Value(ownCallKey{}).(*ownCall); own != nil && own.remote == s {
		return runningCall{ctx: own.ctx, lim: own.lim, notes: own.notes}, own, true
	}
	c, ok := s.soleCall()
	return c, nil, ok
}

// askPerson puts q, which a server asked on ctx, to the elicitor of the
// call whose context is callCtx, and gives the result to send the server.
// own is nil when the question is on no request of the call's.
func (s *Remote) askPerson(ctx, callCtx context.Context, lim *limiter, own *ownCall, q agenttool.Elicitation) (*sdk.ElicitResult, error) {
	ask, ok := agenttool.ElicitorFrom(callCtx)
	if !ok {
		return nobody(), nil
	}
	askCtx, stop := context.WithCancel(callCtx)
	defer stop()
	defer context.AfterFunc(ctx, stop)()
	if own != nil && !own.ask() {
		return nobody(), nil
	}
	// The wait for the user's answer is not the server's, so the call's
	// time limits do not run while it lasts.
	answered := lim.ask()
	ans, err := ask(askCtx, q)
	answered()
	if own != nil {
		// Ended by the call rather than by the server's question: nobody
		// chose, and the server is told so on the call's next request.
		// The cancel names policy: whoever stopped the call, the person
		// pressing Esc among them, never answered the question.
		ended := callCtx.Err() != nil && ctx.Err() == nil
		own.done(ended)
		if ended {
			return nobody(), nil
		}
	}
	if err != nil {
		return nil, fmt.Errorf("mcp: elicitation: %w", err)
	}
	// An answer the question did not ask for is refused, not sent: a
	// server that read it would take content it never asked for as the
	// user's consent. The server is told the elicitation failed, and the
	// call returns the reason.
	if err := q.Check(ans); err != nil {
		return nil, fmt.Errorf("mcp: elicitation answer refused: %w", err)
	}
	res := &sdk.ElicitResult{Action: string(ans.Action), Meta: answerMeta(ans)}
	switch ans.Action {
	case agenttool.ActionAccept:
		if len(ans.Content) > 0 {
			if err := json.Unmarshal(ans.Content, &res.Content); err != nil {
				return nil, fmt.Errorf("mcp: elicitation answer: content is not an object: %w", err)
			}
		}
	case agenttool.ActionDecline, agenttool.ActionCancel:
	default:
		return nil, fmt.Errorf("mcp: elicitation answer: unknown action %q", ans.Action)
	}
	return res, nil
}

// unanswerable answers a question a server sent in the middle of a call,
// under [WithQuestionsAsResults], where no call of the model's can answer
// it: cancel, and a note on the call's result when the call can be told.
// A URL under [WithURLQuestions] is the person's, and is asked: one of a
// round's requests comes here too.
func (s *Remote) unanswerable(ctx context.Context, req *sdk.ElicitRequest) (*sdk.ElicitResult, error) {
	c, own, ok := s.callOf(ctx)
	if !ok {
		return nobody(), nil
	}
	q, err := elicitationOf(req.Params)
	if err != nil {
		return nil, fmt.Errorf("mcp: %w", err)
	}
	if s.opts.urlQuestions && (req.Params.Mode == "url" || q.URL != "") {
		res := nobody()
		if webPage(q) {
			if res, err = s.askPerson(ctx, c.ctx, c.lim, own, q); err != nil {
				return nil, err
			}
		}
		c.notes.add(pageNote(res.Action))
		return res, nil
	}
	if refuse := s.opts.questions.refuse; refuse != nil && q.URL == "" && refuse(c.ctx, q) {
		c.notes.add(note("The server's request was refused by this harness:", q.Message))
		return &sdk.ElicitResult{Action: string(agenttool.ActionDecline), Meta: nobody().Meta}, nil
	}
	c.notes.add(note("The server asked a question during the call, which could not be answered in it; it was answered cancel:", q.Message))
	return nobody(), nil
}

// answerMeta is the _meta of an elicitation result for ans: who gave
// it and its note, under [AnswerMetaKey], each only when present; nil
// when the answer names nobody and says nothing.
func answerMeta(ans agenttool.Answer) sdk.Meta {
	entry := map[string]any{}
	if ans.By != "" {
		entry["by"] = ans.By
	}
	if ans.Note != "" {
		entry["note"] = ans.Note
	}
	if len(entry) == 0 {
		return nil
	}
	return sdk.Meta{AnswerMetaKey: entry}
}

// soleCall returns the call in flight when there is exactly one.
func (s *Remote) soleCall() (runningCall, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.running) != 1 {
		return runningCall{}, false
	}
	for _, c := range s.running {
		return c, true
	}
	return runningCall{}, false
}

// awaitNotification waits up to the grace for a tool-list-changed
// notification past target, and returns at once when the grace is off,
// when the server advertises no tool-list-changed notification, or when
// one has already arrived. It never fails a call: a notification that
// does not come in time is reflected at the next [Remote.Await]. l is the
// session the call was sent on.
func (s *Remote) awaitNotification(ctx context.Context, l *link, target int64) {
	if s.grace <= 0 || !l.listChanged {
		return
	}
	// The channel is taken before the counter is read, so a notification
	// that lands between the two closes the channel this waits on.
	s.mu.RLock()
	notified := s.notified
	s.mu.RUnlock()
	if s.seen.Load() > target {
		return
	}
	timer := time.NewTimer(s.grace)
	defer timer.Stop()
	select {
	case <-notified:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// onProgress routes a progress notification to the call that asked for
// it.
func (s *Remote) onProgress(p *sdk.ProgressNotificationParams) {
	if p == nil {
		return
	}
	token, ok := p.ProgressToken.(string)
	if !ok {
		return
	}
	s.mu.RLock()
	fn, ok := s.progress[token]
	s.mu.RUnlock()
	if !ok {
		return
	}
	r := agenttool.Text(p.Message)
	r.Details = agenttool.ProgressInfo{Progress: p.Progress, Total: p.Total, Message: p.Message}
	fn(r)
}

// ResultOf maps an MCP call result to a tool result, as RFC 0001's MCP
// content mapping states. Text-only content becomes Output.Text; image,
// audio and blob content becomes Output.Parts with the matching
// openresponses content types, and the text beside it input_text parts,
// the one text part a function call output takes. Structured content is
// appended as JSON text unless a text block already holds it, a value
// equal to it under RFC 8785, as MCP asks a server to send it. Audio is an input_file whose data is a data URL
// of its media type, which is what mcpserver serves back as audio; its
// name, "audio.wav" for audio/wav, is for a reader that goes by names.
//
// A blob with a media type is sent as a data URL of that type, an
// input_image when the type is a PNG, JPEG, GIF or WebP and an
// input_file named by its URI otherwise, so an adapter can type it whatever the URI looks like;
// a blob without one keeps its URI as the name and its bytes as bare
// base64, which a reader types by the name's extension. An embedded
// text resource is its text after a line naming it,
// "resource <uri> (<mimeType>)", and a resource link is the line
// "resource_link <uri>: <name>, <description>, <mimeType>, <size> bytes",
// each without the members the server left out, so the model can tell
// what it was given and where from. A content block whose audience is
// stated and leaves out the assistant is for the user alone and is not
// in the output; the SDK result in Details still holds it. Image
// content takes the same rule as a blob: a PNG, JPEG, GIF or WebP is an
// input_image, and any other type, or none, an input_file named "image".
//
// An isError result becomes an error whose message is the text content,
// so the loop produces the error output the model sees, unless it carries
// [ErrorResultMetaKey] true: that is an error result the tool returned as
// one, and it comes back as a result, content mapped as a successful
// result's is and [agenttool.Result.IsError] set, with no error, so its
// output is shown as the tool wrote it. Details carries
// the SDK result verbatim, and no record: a [Remote]'s own results hold,
// for a namespace its host asked for ([WithRecords]), a [RemoteRecord] with
// the record and the SDK result both, a failed call's too, since it is the
// one a reader most wants to trace.
func ResultOf(res *sdk.CallToolResult) (agenttool.Result, error) {
	return records{}.resultOf(res, "")
}

// resultOf is [ResultOf], with notice, when it is not "", heading what
// the model reads: an input_text part before the content, or the head
// of an error's message. Details are the result as the server sent it.
func (r records) resultOf(res *sdk.CallToolResult, notice string) (agenttool.Result, error) {
	if res == nil {
		return agenttool.Result{}, errors.New("mcp: empty result")
	}
	details := r.details(res)
	var parts openresponses.Contents
	var texts, blocks []string
	textOnly := true
	addText := func(text string) {
		texts = append(texts, text)
		parts = append(parts, &openresponses.InputText{Text: text})
	}
	for _, c := range res.Content {
		if !forModel(c) {
			continue
		}
		switch v := c.(type) {
		case *sdk.TextContent:
			addText(v.Text)
			blocks = append(blocks, v.Text)
		case *sdk.ImageContent:
			textOnly = false
			if modelImage(v.MIMEType) {
				parts = append(parts, &openresponses.InputImage{ImageURL: dataURL(v.MIMEType, v.Data)})
			} else {
				// An image a model request cannot take, an SVG or one of no
				// stated type, goes as a file of its type.
				parts = append(parts, &openresponses.InputFile{Filename: "image", FileData: dataURL(v.MIMEType, v.Data)})
			}
		case *sdk.AudioContent:
			textOnly = false
			parts = append(parts, &openresponses.InputFile{Filename: audioName(v.MIMEType), FileData: dataURL(v.MIMEType, v.Data)})
		case *sdk.EmbeddedResource:
			if v.Resource == nil {
				continue
			}
			if len(v.Resource.Blob) > 0 {
				textOnly = false
				parts = append(parts, blobPart(v.Resource))
				continue
			}
			addText(resourceText(v.Resource))
		case *sdk.ResourceLink:
			addText(linkText(v))
		default:
			data, err := json.Marshal(c)
			if err != nil {
				continue
			}
			addText(string(data))
		}
	}
	if res.StructuredContent != nil {
		data, err := json.Marshal(res.StructuredContent)
		if err == nil && !carries(blocks, data) {
			addText(string(data))
		}
	}
	text := strings.Join(texts, "\n")
	marked := res.IsError && res.Meta[ErrorResultMetaKey] == true
	if res.IsError && !marked {
		if text == "" {
			text = "tool call failed"
		}
		return agenttool.Result{Details: details, IsError: true}, noticed(notice, errors.New(text))
	}
	if notice != "" {
		// The notice is one more text part, before the content, so text
		// alone reads it joined as any other text is.
		texts = append([]string{notice}, texts...)
		parts = append(openresponses.Contents{&openresponses.InputText{Text: notice}}, parts...)
		text = strings.Join(texts, "\n")
	}
	out := agenttool.Result{Details: details, IsError: marked}
	if textOnly {
		out.Output.Text = text
	} else {
		out.Output.Parts = parts
	}
	return out, nil
}

// forModel reports whether a content block may reach the model: it
// states no audience, or one that includes the assistant. A block for
// the user alone, a notice that a page was opened in their browser, is
// left out, since a model that read it would repeat it as its own.
func forModel(c sdk.Content) bool {
	var a *sdk.Annotations
	switch v := c.(type) {
	case *sdk.TextContent:
		a = v.Annotations
	case *sdk.ImageContent:
		a = v.Annotations
	case *sdk.AudioContent:
		a = v.Annotations
	case *sdk.EmbeddedResource:
		a = v.Annotations
	case *sdk.ResourceLink:
		a = v.Annotations
	}
	return forAssistant(a)
}

// forAssistant reports whether annotations state no audience, or one
// that includes the assistant.
func forAssistant(a *sdk.Annotations) bool {
	if a == nil || len(a.Audience) == 0 {
		return true
	}
	for _, r := range a.Audience {
		if r == "assistant" {
			return true
		}
	}
	return false
}

// blobPart maps an embedded blob: an input_image when its media type is
// one of [modelImages], an input_file otherwise, named by the resource's
// URI. The data is a data URL of the media type when the server gave
// one, and bare base64 when it did not, which a reader types by the
// name.
func blobPart(r *sdk.ResourceContents) openresponses.Content {
	if r.MIMEType == "" {
		return &openresponses.InputFile{Filename: r.URI, FileData: base64.StdEncoding.EncodeToString(r.Blob)}
	}
	if modelImage(r.MIMEType) {
		return &openresponses.InputImage{ImageURL: dataURL(r.MIMEType, r.Blob)}
	}
	return &openresponses.InputFile{Filename: r.URI, FileData: dataURL(r.MIMEType, r.Blob)}
}

// modelImages are the image types a model request takes in an
// input_image. Another image type, an SVG, a TIFF, a HEIC, is sent as a
// file, since a provider refuses the whole request over an image it
// cannot decode.
var modelImages = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// modelImage reports whether mediaType, without its parameters and
// compared without case, is one of [modelImages].
func modelImage(mediaType string) bool {
	base, _, _ := strings.Cut(mediaType, ";")
	return modelImages[strings.ToLower(strings.TrimSpace(base))]
}

// resourceText renders an embedded text resource: the line
// "resource <uri> (<mimeType>)", without the parenthesis when the
// server gave no type, then the text.
func resourceText(r *sdk.ResourceContents) string {
	head := "resource " + r.URI
	if r.MIMEType != "" {
		head += " (" + r.MIMEType + ")"
	}
	return head + "\n" + r.Text
}

// linkText renders a resource link as the line
// "resource_link <uri>: <name>, <description>, <mimeType>, <size> bytes".
func linkText(l *sdk.ResourceLink) string {
	return linkLine("resource_link", l.URI, l.Name, l.Description, l.MIMEType, l.Size)
}

// linkLine renders "<kind> <uri>: <name>, <description>, <mimeType>,
// <size> bytes", leaving out each member the server did not give, and
// the colon with them when it gave none.
func linkLine(kind, uri, name, description, mediaType string, size *int64) string {
	var members []string
	for _, m := range []string{name, description, mediaType} {
		if m != "" {
			members = append(members, m)
		}
	}
	if size != nil {
		members = append(members, strconv.FormatInt(*size, 10)+" bytes")
	}
	if len(members) == 0 {
		return kind + " " + uri
	}
	return kind + " " + uri + ": " + strings.Join(members, ", ")
}

// audioExt maps the audio media types MCP servers commonly send to a
// file extension. It is fixed rather than read from the host's MIME
// table so a part is named the same everywhere.
var audioExt = map[string]string{
	"audio/wav":   ".wav",
	"audio/x-wav": ".wav",
	"audio/wave":  ".wav",
	"audio/mpeg":  ".mp3",
	"audio/mp3":   ".mp3",
	"audio/mp4":   ".m4a",
	"audio/aac":   ".aac",
	"audio/ogg":   ".ogg",
	"audio/opus":  ".opus",
	"audio/flac":  ".flac",
	"audio/webm":  ".webm",
}

// audioName names an audio part after its media type, "audio.wav" for
// audio/wav, for a reader that types a file by its name. The type itself
// is in the part's data URL. An unknown or empty type gives "audio".
func audioName(mediaType string) string {
	base, _, _ := strings.Cut(mediaType, ";")
	return "audio" + audioExt[strings.ToLower(strings.TrimSpace(base))]
}

func dataURL(mediaType string, data []byte) string {
	if mediaType == "" {
		mediaType = octetStream
	}
	return "data:" + mediaType + ";base64," + base64.StdEncoding.EncodeToString(data)
}
