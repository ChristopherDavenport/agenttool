// Package mcpserver serves agenttool.Tool values over MCP: the serve
// side of MCP and the inverse of mcpclient.
//
// The native contract is the centre and MCP is an edge: a tool's name,
// description and Parameters become the MCP tool definition, and the
// SDK's handler decodes the call, runs Execute and maps the output back
// to MCP content. The official Go SDK owns transports (stdio, streamable
// HTTP) and protocol negotiation. A host serving streamable HTTP sets
// [sdk.StreamableHTTPOptions.PropagateRequestCancellation], since the
// protocol, from 2026-07-28, has a server cancel a request its client
// disconnects from and the SDK does not unless asked.
//
//	server, err := mcpserver.NewServer("files", "1.0", readFile, writeFile)
//	...
//	err = server.Run(ctx, &sdk.StdioTransport{})
//
// No policy runs here. A loop's hooks around tool calls belong to
// whoever hosts the loop, and this package hosts only tools; a caller
// who wants a policy applies it to the tools before serving them. What
// a policy decides on crosses, though: a tool's facts and replay claims
// are answered by [FactsMethod], and what MCP has no field for, those
// claims' presence, read-only, sequential, barrier, resource and flow, is in each
// definition's _meta under [ToolMetaKey].
//
// One server serves many clients and one Tool value serves them all, so
// the call's context carries the session it arrived on: a tool that
// owns anything per client, a working directory, a container or a
// shell, keys it on [SessionFrom].
package mcpserver

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/openresponses"
	"github.com/google/jsonschema-go/jsonschema"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// RecordMetaKey is the _meta key under which a result's record is
// served; see [Handler]. It is mcpclient.RecordMetaKey byte for byte,
// spelt out here so this module builds against the mcpclient release
// that predates it, and a test holds the two together.
const RecordMetaKey = "io.github.christopherdavenport.agenttool/record"

// ErrorResultMetaKey is the _meta key whose value true marks an isError
// result as an error result: one the tool returned with
// [agenttool.Result.IsError] set and no Go error, whose output is the
// tool's own and is to be shown as it stands. A tool's Go error is served
// as isError without the mark. It is mcpclient.ErrorResultMetaKey byte for
// byte, spelt out here so this module builds against the mcpclient
// release that predates it, and a test holds the two together.
const ErrorResultMetaKey = "io.github.christopherdavenport.agenttool/errorResult"

// idempotencyKeyMetaKey is the _meta key of a tools/call whose value is
// the call's [agenttool.Call.IdempotencyKey]; see [Handler]. It is
// mcpclient's byte for byte, spelt out here so this module builds against
// the mcpclient release that predates it, and a test holds the two
// together.
const idempotencyKeyMetaKey = "io.github.christopherdavenport.agenttool/idempotency-key"

// maxIdempotencyKey is the most bytes of a key a call is taken with.
const maxIdempotencyKey = 256

// emptySchema describes a tool that takes no arguments; MCP requires an
// object schema on every tool. It is agenttool.NoArgsSchema byte for
// byte, spelt out here so this module builds against the root release
// that predates it, and a test holds the two together.
var emptySchema = json.RawMessage(`{"type":"object","properties":{},"required":[]}`)

// octetStream is the media type for bytes of unknown type.
const octetStream = "application/octet-stream"

// Options tunes how tools are served. The zero value is the default,
// and the package's functions of the same names use it.
type Options struct {
	// AbandonAfter is how long a call whose question is with the client
	// waits for the answer before its tool is stopped, zero meaning
	// [DefaultAbandonAfter]. A call whose session ends is stopped then,
	// and one whose client answers its questions cancel when it gives
	// up, as mcpclient does, hears that at once. Over stateless HTTP,
	// where each request is a session of its own, this is the only
	// thing that stops a call whose client gave up without doing so.
	AbandonAfter time.Duration

	// MaxRequests is how many requests the client makes of one call at
	// most, zero meaning [DefaultMaxRequests], and negative no limit. A
	// question the tool asks on the last is answered with an error at
	// once rather than sent to a client that would give up on the call
	// instead of answering.
	MaxRequests int

	// Instructions is the server's guidance for whoever uses it, given
	// to the client at initialize: what the server is for and how its
	// tools go together. The contract has no field for it, since a tool
	// set has no description, so it is the host's to give when it builds
	// the server; the client's host decides whether the model reads it.
	// [Options.NewServer] serves it; a host that builds its own
	// [sdk.Server] sets it in the server's options instead.
	Instructions string

	// Logger is told of a tool whose arguments go unvalidated, because
	// its schema names a dialect the validator does not handle, and is
	// the SDK server's logger under [Options.NewServer]. Nil is
	// [slog.Default].
	Logger *slog.Logger
}

// NewServer builds an SDK server named name that serves tools. It fails
// as [AddTools] does.
func NewServer(name, version string, tools ...agenttool.Tool) (*sdk.Server, error) {
	return Options{}.NewServer(name, version, tools...)
}

// NewServer is [NewServer] with o.
func (o Options) NewServer(name, version string, tools ...agenttool.Tool) (*sdk.Server, error) {
	var opts *sdk.ServerOptions
	if o.Instructions != "" || o.Logger != nil {
		opts = &sdk.ServerOptions{Instructions: o.Instructions, Logger: o.Logger}
	}
	s := sdk.NewServer(&sdk.Implementation{Name: name, Version: version}, opts)
	if err := o.AddTools(s, tools...); err != nil {
		return nil, err
	}
	return s, nil
}

// AddTools registers tools on an SDK server. Each tool's Parameters is
// the MCP input schema verbatim, so no reflection happens in the SDK; a
// nil Parameters becomes an empty object schema. The handler validates
// the arguments against that schema, as MCP servers are expected to, so
// a missing required property or a wrong type is refused before the
// tool runs. A schema the validator cannot parse or resolve is a
// registration error, "mcpserver: tool NAME: schema: ...", reported
// before any tool is added, as [agenttool.New] panics for the same
// mistake; the validator handles JSON Schema draft-07 and 2020-12,
// however the $schema URI is spelt. A schema of another dialect is not
// refused, since it may be sound: the tool is served without the check,
// and [Options.Logger] is told. The
// handler then runs Execute with the raw arguments and maps the result
// with [ContentOf]; a returned error, a validation failure included,
// sets isError with the message as text so the calling model can see it
// and retry.
//
// The call's context carries the MCP session it arrived on, which
// [SessionFrom] returns, so one Tool value can serve two clients
// without sharing what belongs to each. It carries the [agenttool.Call]
// too, as the executor's does, so a tool finds its call with
// [agenttool.CallFrom] on either side of the boundary.
//
// The call's idempotency key is the string the request's _meta has
// under "io.github.christopherdavenport.agenttool/idempotency-key",
// which mcpclient sends to a server whose claims its host takes, and ""
// without one. mcpclient sends a key over 256 bytes as "sha256:" and the
// hex of its SHA-256, so a tool treats the key as opaque. A value that is
// not a string, or is longer than 256 bytes, fails the call before the
// tool runs, since a key dropped would let work run twice. A retry that
// answers the server's questions is the first request's call going on:
// that request's key stands, and the retry's is not read.
//
// A tool that answers [agenttool.ReplayKeyed] is served as keyed, so it
// has to tell a repeat by the key alone: a served call's ID is new each
// time, and its context has nothing of the client's run or record. One
// that needs more than the key to do so must answer
// [agenttool.ReplayUnknown] when served. The key is the client's word: a
// server for several clients that are not to read each other's outcomes
// keeps its keys apart by who calls, and not by session, since a call run
// again may come on a new one.
//
// A record crosses. A result whose Details implements
// [agenttool.Recordable] is served with its [agenttool.Record] under
// [RecordMetaKey] in the result's _meta, the data as a JSON string so
// it arrives byte for byte, and mcpclient makes it the Details on its
// side for a host that asked for its namespace, so the container that served a call or the directory it
// spilled to reaches a session recorder through a server as it would
// in process. A Details that says it is recordable and cannot be
// recorded, an empty namespace or a value that does not marshal, does
// not fail the call, since the side effect has happened and a failure
// would invite the model to retry it: the output is served and the
// error text takes the record's place under the same key, where a
// subscriber reading the SDK result finds it.
//
// A record a tool writes while it runs, with [agenttool.WriteRecord],
// reaches whatever [agenttool.ContextWithRecorder] installed on the
// context the call runs under, which the handler leaves in place. The
// go-sdk derives each call's context from the one the session was
// opened with: over stdio and in memory that is the context the host
// passed to Run or Connect, and over streamable HTTP it is the
// initialize request's context in stateful mode and each request's
// own in stateless mode, both of which the SDK says middleware may add
// values to, so an HTTP host installs the recorder in middleware on
// the handler. That is how the SDK behaves at v1.8.0 and not a
// documented guarantee; a test here pins it for the in-memory
// transport, and the HTTP routes are described from the SDK's source
// rather than pinned. A host that wants no dependence on any of it
// wraps its tools with [agenttool.Wrap] and installs the recorder on
// the context there.
//
// A tool asks the user a question through the [agenttool.Elicitor] the
// handler puts on the call's context when the client offers
// elicitation, so a tool that asks in process asks the same way served.
// From protocol 2026-07-28 a server may not send elicitation/create
// while it serves a call: the question goes back as the call's input
// request, under a request state that names the waiting call, and the
// answer arrives with the client's next request, which resumes it. The
// tool runs on its own goroutine meanwhile, on a context detached from
// the first request and carrying its values, and is cancelled when the
// client cancels the request it is waiting on, when the session it
// came on ends, or when the client does not come back within
// [Options.AbandonAfter]; over stateless HTTP a session lasts one
// request, so only the first and the last apply. A client that gives
// up and answers the open questions cancel, as mcpclient does, ends the
// wait at once, and the tool hears that nobody chose. The state is random
// and names a call only this process holds, so a server behind a load
// balancer routes a client's requests to one process. The Go SDK's
// client makes ten requests of a call at most, [Options.MaxRequests],
// so a tool asks in nine rounds at most, and a tenth question is
// answered with an error at once; questions it asks together go in
// one. A client before 2026-07-28 is asked with
// elicitation/create while the call runs. A form's answer is checked
// against its schema, a question of a mode the client does not offer is
// answered [agenttool.ActionCancel] by [agenttool.ByPolicy], and a
// client that offers no elicitation leaves the context as the host set
// it. Who gave an answer and its note come from the result's _meta
// under [AnswerMetaKey], into [agenttool.Answer.By] and
// [agenttool.Answer.Note].
//
// When the request carries a progress token, Call.OnUpdate forwards each
// update as a progress notification whose message is the update's text.
// An update whose Details is an agenttool.ProgressInfo supplies the
// notification's progress, total and message, so a tool that mcpclient
// consumed and this package serves again keeps its numbers; otherwise
// updates are numbered in order with no total.
//
// The tools' claims are served too. The server answers [FactsMethod],
// a model response's calls together, with each call's facts claim
// ([agenttool.Factual]) and replay claim ([agenttool.Replayable]), and
// advertises [FactsCapability] so that a client knows to ask. Answering
// asks the claims and never runs a tool. The facts are asked under a
// context that carries the session, as a call's does, so a tool that
// keys its state on [SessionFrom] answers for the client that asked. A
// server that has tools added by several calls answers for all of
// them, the one added last for a name that was added twice.
//
// A tool's definition and properties are listed as they are when a
// client lists, not as they were when the tool was added, so a tool
// that stands in for whichever tool is in force, [agenttool.Follow], is
// listed with that tool's facts mark, sequential, barrier, resource,
// flow and annotations. A call of a tool whose definition changed since
// it was last added adds it again, which has the server tell every
// client that the list changed, so a client that lists on the
// notification asks for the new tool's claim on its next call. A client
// session that listed the tool before it changed decided its call on
// that listing, so the call is refused, as an error result telling it
// to list again, and is not run; one that listed since runs, and one
// that never listed, as over stateless HTTP, has nothing to be stale
// against and runs too.
func AddTools(s *sdk.Server, tools ...agenttool.Tool) error {
	return Options{}.AddTools(s, tools...)
}

// AddTools is [AddTools] with o.
func (o Options) AddTools(s *sdk.Server, tools ...agenttool.Tool) error {
	handlers := make([]sdk.ToolHandler, 0, len(tools))
	for _, tl := range tools {
		h, err := o.Handler(tl)
		if err != nil {
			return err
		}
		handlers = append(handlers, h)
	}
	l := newListing(s, tools)
	if err := serveFacts(s, tools, l); err != nil {
		return err
	}
	for i, tl := range tools {
		l.add(tl, handlers[i])
	}
	return nil
}

// Definition builds the MCP tool definition for tl. A tool that carries
// [agenttool.Annotations] serves them as MCP tool annotations, each
// hint stated rather than left to MCP's defaults, so a tool consumed by
// mcpclient and served again here keeps the hints it arrived with. A
// tool that carries none serves none, which MCP reads as open-world. A
// tool whose [agenttool.Flow] reads untrusted content or sends is served
// open-world whatever its annotations say, so a client that reads only
// MCP's hints is never looser than one that reads the flow.
//
// The tool's properties MCP has no field for, whether it makes the
// facts and replay claims, read-only, sequential, barrier, resource and flow, go in
// the definition's _meta under [ToolMetaKey], so that a client reads
// them as the server's statement about the tool rather than as hints,
// and asks [FactsMethod] only about the tools that claim. A tool with
// none of them carries no entry. What an [agenttool.CallResource] names
// depends on the call, so it is no member of a definition and is not
// served: the tool crosses with its resource alone. A server that adds a tool with
// Definition and [Handler] rather than [AddTools] marks it but neither
// answers [FactsMethod] nor advertises it, so a client asks nothing.
func Definition(tl agenttool.Tool) *sdk.Tool {
	schema := tl.Parameters()
	if len(schema) == 0 {
		schema = emptySchema
	}
	def := &sdk.Tool{Name: tl.Name(), Description: tl.Description(), InputSchema: schema}
	if a := agenttool.AnnotationsOf(tl); a != (agenttool.Annotations{}) {
		destructive, openWorld := a.Destructive, a.OpenWorld
		if f, ok := agenttool.FlowOf(tl); ok && (f.Sends || f.ReadsLabel(agenttool.LabelUntrusted)) {
			// A client that reads only MCP takes a closed world as safe;
			// a tool that reads untrusted content or sends is not.
			openWorld = true
		}
		def.Title = a.Title
		def.Annotations = &sdk.ToolAnnotations{
			Title:           a.Title,
			ReadOnlyHint:    a.ReadOnly,
			DestructiveHint: &destructive,
			IdempotentHint:  a.Idempotent,
			OpenWorldHint:   &openWorld,
		}
	}
	if m := toolMeta(tl); m != nil {
		def.Meta = sdk.Meta{ToolMetaKey: m}
	}
	return def
}

type sessionKey struct{}

// ContextWithSession returns ctx carrying the MCP session a call
// arrived on. [Handler] does this for every call, so a tool reaches it
// with [SessionFrom]; a host that runs a tool outside a server, in a
// test or a direct call, can install one the same way.
func ContextWithSession(ctx context.Context, session *sdk.ServerSession) context.Context {
	return context.WithValue(ctx, sessionKey{}, session)
}

// SessionFrom returns the MCP session of the call on ctx. One Tool
// value serves every client that connects, so a tool whose behaviour
// belongs to a client, one holding a working directory, a container or
// a shell, keys its state on the session: the pointer is unique to the
// connection and is what a host maps to whatever it owns per client.
// It reports false outside an MCP call, where a tool that needs a
// session must say so rather than share one.
func SessionFrom(ctx context.Context) (*sdk.ServerSession, bool) {
	session, ok := ctx.Value(sessionKey{}).(*sdk.ServerSession)
	return session, ok && session != nil
}

// SessionID returns the MCP session ID of the call on ctx, and "" when
// there is no session or the transport has none. Only a transport that
// negotiates session IDs, streamable HTTP, sets one; over stdio the
// session is the process and the ID is empty, so a host that keys state
// on a client uses [SessionFrom] and reads the ID for logs and records.
func SessionID(ctx context.Context) string {
	session, ok := SessionFrom(ctx)
	if !ok {
		return ""
	}
	return session.ID()
}

var callSeq atomic.Int64

// schemaCache is a tool's schema resolved for validation, resolved again
// when the schema the tool gives changes.
type schemaCache struct {
	tool   agenttool.Tool
	logger *slog.Logger

	mu     sync.Mutex
	raw    json.RawMessage
	schema *jsonschema.Resolved
	done   bool
}

// resolved returns the tool's schema as it is now, resolved, or nil
// for one the validator cannot read, which is served unvalidated, as
// one whose schema is its author's and guards itself, and the host is
// told.
func (c *schemaCache) resolved() (*jsonschema.Resolved, error) {
	raw := c.tool.Parameters()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done && bytes.Equal(raw, c.raw) {
		return c.schema, nil
	}
	resolved, err := resolveSchema(raw)
	switch {
	case errors.Is(err, errDialect):
		log := c.logger
		if log == nil {
			log = slog.Default()
		}
		log.Warn("mcpserver: tool arguments not validated", "tool", c.tool.Name(), "err", err)
	case err != nil:
		return nil, fmt.Errorf("mcpserver: tool %q: schema: %w", c.tool.Name(), err)
	}
	c.raw, c.schema, c.done = append(json.RawMessage(nil), raw...), resolved, true
	return resolved, nil
}

// Handler builds the SDK handler that runs tl. It fails when the tool's
// schema cannot be resolved for validation.
func Handler(tl agenttool.Tool) (sdk.ToolHandler, error) {
	return Options{}.Handler(tl)
}

// Handler is [Handler] with o.
//
// Arguments are validated against the schema the tool gives at the
// call, so a tool that stands in for whichever tool is in force,
// [agenttool.Follow], is held to that tool's schema; a schema is
// resolved again only when it changes. A schema that changed into one
// that does not resolve fails the call that finds it.
func (o Options) Handler(tl agenttool.Tool) (sdk.ToolHandler, error) {
	schemas := &schemaCache{tool: tl, logger: o.Logger}
	if _, err := schemas.resolved(); err != nil {
		return nil, err
	}
	waiting := parked{abandonAfter: o.AbandonAfter, maxRequests: o.MaxRequests}
	if waiting.abandonAfter <= 0 {
		waiting.abandonAfter = DefaultAbandonAfter
	}
	if waiting.maxRequests == 0 {
		waiting.maxRequests = DefaultMaxRequests
	}
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if req.Params.RequestState != "" {
			return waiting.resume(ctx, tl.Name(), req)
		}
		key, err := idempotencyKey(req.Params.Meta)
		if err != nil {
			return errorResult(err), nil
		}
		call := agenttool.Call{
			ID:             "mcp_" + strconv.FormatInt(callSeq.Add(1), 10),
			Args:           req.Params.Arguments,
			IdempotencyKey: key,
		}
		if len(call.Args) == 0 {
			call.Args = json.RawMessage("{}")
		}
		if req.Session != nil {
			ctx = ContextWithSession(ctx, req.Session)
		}
		resolved, err := schemas.resolved()
		if err != nil {
			return errorResult(err), nil
		}
		if err := validate(resolved, call.Args); err != nil {
			return errorResult(err), nil
		}
		// A client that offered elicitation is asked through it. From
		// 2026-07-28 the question ends the request and the answer starts
		// the next, so the tool runs detached from this one, as a run.
		var r *run
		reqCtx := ctx
		if caps, ok := elicitation(req.Session); ok {
			if roundTrips(req.Params.Meta) {
				r = &run{session: sessionID(req.Session), caps: caps, asks: make(chan *ask), done: make(chan struct{}), over: make(chan struct{})}
				ctx, r.cancel = context.WithCancel(context.WithoutCancel(ctx))
				ctx = agenttool.ContextWithElicitor(ctx, r.elicit)
			} else {
				ctx = agenttool.ContextWithElicitor(ctx, askDirectly(req.Session, caps))
			}
		}
		if token := req.Params.GetProgressToken(); token != nil && req.Session != nil {
			var n atomic.Int64
			session := req.Session
			progressCtx := ctx
			call.OnUpdate = func(r agenttool.Result) {
				params := &sdk.ProgressNotificationParams{ProgressToken: token, Progress: float64(n.Add(1)), Message: r.Output.String()}
				if p, ok := r.Details.(agenttool.ProgressInfo); ok {
					params.Progress, params.Total = p.Progress, p.Total
					if p.Message != "" {
						params.Message = p.Message
					}
				}
				// Progress is best effort: a notification the session
				// could not deliver must not fail the call, and the
				// result carries everything the update did.
				_ = session.NotifyProgress(progressCtx, params)
			}
		}
		ctx = agenttool.WithCall(ctx, call)
		if r == nil {
			res, err := tl.Execute(ctx, call)
			return callResultOf(ctx, res, err), nil
		}
		go func() {
			// A request that took the result has its task from there on; with
			// none left to take it, no one could stop the task later.
			defer func() {
				if t := r.res.Task; t != nil {
					if <-r.over; !r.taken.Load() {
						_ = t.Cancel(context.WithoutCancel(ctx))
					}
				}
			}()
			defer close(r.done)
			defer r.cancel()
			r.res, r.err = tl.Execute(ctx, call)
		}()
		waiting.watch(r, req)
		return waiting.wait(reqCtx, r)
	}, nil
}

// idempotencyKey is the key a call's _meta has, "" for none.
func idempotencyKey(meta sdk.Meta) (string, error) {
	v, ok := meta[idempotencyKeyMetaKey]
	if !ok {
		return "", nil
	}
	key, ok := v.(string)
	switch {
	case !ok:
		return "", fmt.Errorf("the call was not run: its idempotency key, %q in _meta, is not a string", idempotencyKeyMetaKey)
	case len(key) > maxIdempotencyKey:
		return "", fmt.Errorf("the call was not run: its idempotency key is %d bytes, more than %d", len(key), maxIdempotencyKey)
	}
	return key, nil
}

// resultOf maps what a tool returned to the call's result. A Go error is
// served as isError with its message as the text. A result flagged
// IsError with no error is served as isError with its own output and the
// [ErrorResultMetaKey] mark, so a client that reads the mark returns it as
// the result it was.
func resultOf(res agenttool.Result, err error) *sdk.CallToolResult {
	meta := recordMeta(res.Details)
	if err != nil {
		out := errorResult(err)
		out.Meta = meta
		return out
	}
	if res.IsError {
		if meta == nil {
			meta = sdk.Meta{}
		}
		meta[ErrorResultMetaKey] = true
	}
	return &sdk.CallToolResult{Content: ContentOf(res.Output), IsError: res.IsError, Meta: meta}
}

// recordMeta builds the _meta that carries a result's record: nil when
// the details are not recordable, the record's namespace and its JSON
// as a string when they are, and the error's text in the record's
// place when they claim to be and cannot be.
func recordMeta(details any) sdk.Meta {
	rec, err := agenttool.RecordOf(details)
	switch {
	case err != nil:
		return sdk.Meta{RecordMetaKey: map[string]any{"error": err.Error()}}
	case rec == nil:
		return nil
	}
	return sdk.Meta{RecordMetaKey: map[string]any{"ns": rec.NS, "data": string(rec.Data)}}
}

// errorResult is the isError result whose text is the message the
// calling model sees.
func errorResult(err error) *sdk.CallToolResult {
	return &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: err.Error()}}}
}

// resolveSchema prepares a tool's schema for validation. An empty schema
// is the empty object schema.
func resolveSchema(raw json.RawMessage) (*jsonschema.Resolved, error) {
	if len(raw) == 0 {
		raw = emptySchema
	}
	var schema jsonschema.Schema
	if err := json.Unmarshal(raw, &schema); err != nil {
		return nil, err
	}
	if schema.Schema != "" {
		d, ok := dialect(schema.Schema)
		if !ok {
			return nil, fmt.Errorf("%w %q: the validator handles draft-07 and 2020-12", errDialect, schema.Schema)
		}
		schema.Schema = d
	}
	return schema.Resolve(nil)
}

// errDialect is a schema whose $schema names a dialect the validator
// does not handle.
var errDialect = errors.New("unsupported $schema")

// dialect returns the spelling of the $schema the validator takes for
// uri, when uri names draft-07 or 2020-12 however it is spelt: over
// http or https, with or without the empty fragment. jsonschema-go
// compares the string itself, so the schema is given its spelling.
func dialect(uri string) (string, bool) {
	uri = strings.TrimSuffix(uri, "#")
	if rest, ok := strings.CutPrefix(uri, "https://"); ok {
		uri = rest
	} else if rest, ok := strings.CutPrefix(uri, "http://"); ok {
		uri = rest
	} else {
		return "", false
	}
	switch uri {
	case "json-schema.org/draft-07/schema":
		return "http://json-schema.org/draft-07/schema#", true
	case "json-schema.org/draft/2020-12/schema":
		return "https://json-schema.org/draft/2020-12/schema", true
	}
	return "", false
}

// validate checks raw arguments against a resolved schema. The error is
// phrased like the tool package's own decode errors.
func validate(resolved *jsonschema.Resolved, raw json.RawMessage) error {
	if resolved == nil {
		return nil
	}
	var instance any
	if err := json.Unmarshal(raw, &instance); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	if err := resolved.Validate(instance); err != nil {
		return fmt.Errorf("invalid arguments: %w", err)
	}
	return nil
}

// ContentOf maps a function call output to MCP content, as RFC 0001's
// MCP content mapping states. Text becomes one text block. Parts map by
// type: textual parts to text blocks, an input_image with a data URL to
// an image block and one with a plain URL to a resource link, an
// input_file with data to audio or an embedded blob resource and one
// with a URL to a resource link. Anything else is emitted as its JSON.
func ContentOf(out openresponses.FunctionCallOutputData) []sdk.Content {
	if out.Parts == nil {
		return []sdk.Content{&sdk.TextContent{Text: out.Text}}
	}
	content := make([]sdk.Content, 0, len(out.Parts))
	for _, part := range out.Parts {
		switch p := part.(type) {
		case *openresponses.Text:
			content = append(content, &sdk.TextContent{Text: p.Text})
		case *openresponses.InputText:
			content = append(content, &sdk.TextContent{Text: p.Text})
		case *openresponses.OutputText:
			content = append(content, &sdk.TextContent{Text: p.Text})
		case *openresponses.InputImage:
			if mime, data, ok := parseDataURL(p.ImageURL); ok {
				content = append(content, &sdk.ImageContent{MIMEType: mime, Data: data})
			} else {
				content = append(content, &sdk.ResourceLink{URI: p.ImageURL, Name: "image"})
			}
		case *openresponses.InputFile:
			content = append(content, fileContent(p))
		default:
			data, err := json.Marshal(part)
			if err != nil {
				continue
			}
			content = append(content, &sdk.TextContent{Text: string(data)})
		}
	}
	return content
}

// fileContent maps an input_file part. Its media type decides what its
// data becomes: a data URL of an audio type is audio content of that
// type, which is how mcpclient sends audio it consumed, and any other
// data URL an embedded blob resource of its type. Bare base64 is a blob
// typed by the filename's extension under [extTypes], or untyped. A
// blob's URI is the file URL when there is one, the filename when that
// is already an absolute URI, so a resource mcpclient consumed from
// db://report is served back under it, and a file URI built from the
// filename otherwise. A URL alone becomes a resource link and a bare
// name text. Data that is neither a data URL nor base64 is passed
// through as text rather than dropped.
func fileContent(p *openresponses.InputFile) sdk.Content {
	switch {
	case p.FileData != "":
		mime, data, ok := parseDataURL(p.FileData)
		if !ok {
			var err error
			if data, err = base64.StdEncoding.DecodeString(p.FileData); err != nil {
				return &sdk.TextContent{Text: p.FileData}
			}
			mime = extTypes[strings.ToLower(path.Ext(p.Filename))]
		}
		if t, _, ok := strings.Cut(mime, "/"); ok && strings.EqualFold(t, "audio") {
			return &sdk.AudioContent{MIMEType: mime, Data: data}
		}
		return &sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: fileURI(p), MIMEType: mime, Blob: data}}
	case p.FileURL != "":
		return &sdk.ResourceLink{URI: p.FileURL, Name: p.Filename}
	default:
		return &sdk.TextContent{Text: p.Filename}
	}
}

// fileURI is the URI a file part's blob is served under: its file URL,
// its filename when that is an absolute URI, or a file URI built from
// the filename.
func fileURI(p *openresponses.InputFile) string {
	switch {
	case p.FileURL != "":
		return p.FileURL
	case hasScheme(p.Filename):
		return p.Filename
	}
	return "file:///" + strings.TrimPrefix(p.Filename, "/")
}

// hasScheme reports whether s begins with an RFC 3986 scheme and a
// colon: a letter, then letters, digits, "+", "-" or ".". A scheme of
// one letter is not taken for one, so a Windows path, C:\notes.txt,
// stays a filename.
func hasScheme(s string) bool {
	scheme, _, ok := strings.Cut(s, ":")
	if !ok || len(scheme) < 2 {
		return false
	}
	for i, r := range scheme {
		switch {
		case 'a' <= r && r <= 'z', 'A' <= r && r <= 'Z':
		case i > 0 && ('0' <= r && r <= '9' || r == '+' || r == '-' || r == '.'):
		default:
			return false
		}
	}
	return true
}

// extTypes types a file part sent as bare base64 by its filename's
// extension. It is RFC 0001's fixed table, not the host's MIME table, so
// a part is typed the same everywhere; an extension not in it is
// untyped.
var extTypes = map[string]string{
	".png":  "image/png",
	".jpg":  "image/jpeg",
	".jpeg": "image/jpeg",
	".gif":  "image/gif",
	".webp": "image/webp",
	".pdf":  "application/pdf",
	".json": "application/json",
	".txt":  "text/plain",
	".md":   "text/markdown",
	".csv":  "text/csv",
	".html": "text/html",
}

// parseDataURL splits a base64 data URL into its media type and bytes.
func parseDataURL(url string) (string, []byte, bool) {
	rest, ok := strings.CutPrefix(url, "data:")
	if !ok {
		return "", nil, false
	}
	meta, payload, ok := strings.Cut(rest, ",")
	if !ok {
		return "", nil, false
	}
	mime, b64 := strings.CutSuffix(meta, ";base64")
	if !b64 {
		return "", nil, false
	}
	data, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return "", nil, false
	}
	if mime == "" {
		mime = octetStream
	}
	return mime, data, true
}
