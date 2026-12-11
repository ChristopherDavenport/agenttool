package agenttool

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"reflect"

	"github.com/ChristopherDavenport/openresponses"
)

// NoArgs is the argument type of a tool that takes no arguments.
type NoArgs struct{}

// Option configures a tool built by [New] or [NewFunc], or a schema
// from [Reflect], [SchemaOf] and [SchemaFor]. Each says which options
// apply to it.
type Option func(*options)

type options struct {
	strict       bool
	sequential   bool
	barrier      bool
	resource     string
	callResource func(args json.RawMessage) string
	annotations  Annotations
	schema       json.RawMessage
	noValidation bool
	closer       func() error
	confined     func(ctx context.Context, args json.RawMessage) (bool, string)
	replay       func(ctx context.Context, args json.RawMessage) Replay
	resume       func(ctx context.Context, started Background) (Task, error)
	facts        func(ctx context.Context, args json.RawMessage) (Facts, error)
	flow         *Flow
}

// WithStrict sets the strict flag on the function tool, and has [New]
// reflect the schema under the strict rules so the flag is true of it.
// On a schema the author supplied, through [NewFunc], [WithParameters]
// or a [Schemer], it is the author's claim and nothing checks it.
func WithStrict() Option { return func(o *options) { o.strict = true } }

// WithSequential marks the tool [Sequential].
func WithSequential() Option { return func(o *options) { o.sequential = true } }

// WithBarrier marks the tool a [Barrier]: each of its calls runs alone
// in its place in the batch, after the calls before it and before the
// calls after it.
func WithBarrier() Option { return func(o *options) { o.barrier = true } }

// WithResource names the shared state a call of the tool touches, so
// [Executor] runs two calls of it in one batch one after the other
// while the rest of the batch runs alongside; see [Resource], including
// what a tool whose state outlives a batch owes itself. An empty name
// is no resource.
func WithResource(name string) Option { return func(o *options) { o.resource = name } }

// WithCallResource names the shared state each call of the tool
// touches, from the call's arguments, so that two calls in one batch
// for the same state run one after the other in the model's order and
// calls for different states run alongside; see [CallResource],
// including what fn must not do. A call fn returns "" for has the
// tool's [WithResource], if any, and a nil fn names nothing.
func WithCallResource(fn func(args json.RawMessage) string) Option {
	return func(o *options) { o.callResource = fn }
}

// WithAnnotations sets the behavioural hints the tool carries; see
// [Annotations], which a policy layer may read and must not trust
// alone.
func WithAnnotations(a Annotations) Option { return func(o *options) { o.annotations = a } }

// WithCloser gives the tool something to release: the tool is then an
// [io.Closer] whose Close calls fn, so [Set.Close] releases what the
// tool owns across calls, a persistent shell or a container. Without it
// the tool is not a closer, and a nil fn is no closer.
//
// It is how a tool built here comes to own something. Embedding the
// tool in a struct that adds Close compiles, and drops every other
// property the tool declares; see [Wrap].
func WithCloser(fn func() error) Option { return func(o *options) { o.closer = fn } }

// WithConfined has the tool report, through fn, whether a call will run
// inside a sandbox and what confines it; see [Confined], which says
// what the answer means and what it does not. A tool built without it,
// or with a nil fn, answers as [ConfinedBy] does for a tool that
// declares nothing: false and "".
func WithConfined(fn func(ctx context.Context, args json.RawMessage) (bool, string)) Option {
	return func(o *options) { o.confined = fn }
}

// WithReplay has the tool report, through fn, whether a call that may
// already have run can run again; see [Replayable]. A tool built
// without it, or with a nil fn, reads as [ReplayUnknown], and so does
// an answer this package does not know.
func WithReplay(fn func(ctx context.Context, args json.RawMessage) Replay) Option {
	return func(o *options) { o.replay = fn }
}

// WithTaskResumer has the tool find a task it handed back before, from
// the task's started record, through fn; see [TaskResumer]. A tool built
// without it, or with a nil fn, finds none: [IsTaskResumer] reports
// false and [ResumeTaskOf] reports [ErrTaskLost].
func WithTaskResumer(fn func(ctx context.Context, started Background) (Task, error)) Option {
	return func(o *options) { o.resume = fn }
}

// WithFacts has the tool claim, through fn, what a call would touch; see
// [Factual], which says what the answer means. A tool built without it,
// or with a nil fn, makes no claim: [IsFactual] reports false and
// [FactsOf] reads the call as itself, as for a tool that declares
// nothing.
func WithFacts(fn func(ctx context.Context, args json.RawMessage) (Facts, error)) Option {
	return func(o *options) { o.facts = fn }
}

// WithParameters replaces the reflected schema of a [New] tool with
// schema. Arguments are then not validated before decoding, because the
// tool cannot know what the schema promises.
func WithParameters(schema json.RawMessage) Option {
	return func(o *options) { o.schema = schema }
}

// WithoutValidation skips a [New] tool's argument check against the
// reflected schema, leaving the decoder as the only guard.
func WithoutValidation() Option { return func(o *options) { o.noValidation = true } }

// New builds a Tool from a typed function. The schema is reflected from
// Args at registration time (see [SchemaOf]); a type that cannot be
// expressed panics here rather than at call time, like a bad regexp in
// regexp.MustCompile. Call.Args is validated against that schema, so a
// missing required property, a wrong type or a value outside an enum
// is returned as an error the model can retry on, then decoded into
// Args with the standard decoder. Properties the schema does not name
// are ignored, or rejected under [WithStrict], whose schema says so.
//
// Validation covers reflected schemas only. When Args implements
// [Schemer] or the schema comes from [WithParameters], the tool cannot
// know what the schema promises, so arguments go straight to the
// decoder; [WithoutValidation] asks for the same on a reflected one.
//
// Out maps to the output the model sees: a string passes through as
// text, openresponses.Contents goes out as parts, a [Result] or an
// openresponses.FunctionCallOutputData is used as is, and anything else
// is marshalled to JSON.
//
// The function can reach its [Call] through [CallFrom] on the context,
// for the call ID or to report progress.
func New[Args, Out any](name, description string, fn func(context.Context, Args) (Out, error), opts ...Option) Tool {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	schema := o.schema
	var tree *Schema
	if schema == nil {
		var zero Args
		t := reflect.TypeOf(&zero).Elem()
		if s, ok := schemerFor(t); ok {
			schema = s
		} else {
			var err error
			tree, err = reflectStruct(t, o.strict)
			if err != nil {
				panic(fmt.Sprintf("agenttool.New(%q): %v", name, err))
			}
			schema, err = json.Marshal(tree)
			if err != nil {
				panic(fmt.Sprintf("agenttool.New(%q): %v", name, err))
			}
		}
	}
	if o.noValidation {
		tree = nil
	}
	t := &typed[Args, Out]{
		name:        name,
		description: description,
		schema:      schema,
		tree:        tree,
		strict:      o.strict,
		sequential:  o.sequential,
		barrier:     o.barrier,
		resource:    o.resource,
		callRes:     o.callResource,
		annotations: o.annotations,
		confined:    o.confined,
		replay:      o.replay,
		resume:      o.resume,
		facts:       o.facts,
		flow:        o.flow,
		fn:          fn,
	}
	if o.closer != nil {
		return &typedCloser[Args, Out]{typed: t, close: o.closer}
	}
	return t
}

// typed is the Tool returned by [New].
type typed[Args, Out any] struct {
	name        string
	description string
	schema      json.RawMessage
	tree        *Schema
	strict      bool
	sequential  bool
	barrier     bool
	resource    string
	callRes     func(args json.RawMessage) string
	annotations Annotations
	confined    func(ctx context.Context, args json.RawMessage) (bool, string)
	replay      func(ctx context.Context, args json.RawMessage) Replay
	resume      func(ctx context.Context, started Background) (Task, error)
	facts       func(ctx context.Context, args json.RawMessage) (Facts, error)
	flow        *Flow
	fn          func(context.Context, Args) (Out, error)
}

// typedCloser is the tool [New] returns under [WithCloser], so that a
// tool built without it is not an [io.Closer].
type typedCloser[Args, Out any] struct {
	*typed[Args, Out]
	close func() error
}

// Close releases what the tool owns.
func (t *typedCloser[Args, Out]) Close() error { return t.close() }

// Name returns the tool name.
func (t *typed[Args, Out]) Name() string { return t.name }

// Description returns the tool description.
func (t *typed[Args, Out]) Description() string { return t.description }

// Parameters returns the argument schema.
func (t *typed[Args, Out]) Parameters() json.RawMessage { return t.schema }

// Strict reports whether the schema is strict.
func (t *typed[Args, Out]) Strict() bool { return t.strict }

// Sequential reports whether the tool runs alone.
func (t *typed[Args, Out]) Sequential() bool { return t.sequential }

// Barrier reports whether each call runs alone in its place in the
// batch.
func (t *typed[Args, Out]) Barrier() bool { return t.barrier }

// Resource reports the shared state a call touches.
func (t *typed[Args, Out]) Resource() string { return t.resource }

// CallResource reports the shared state a call with args touches.
func (t *typed[Args, Out]) CallResource(args json.RawMessage) string {
	return callResourceBy(t.callRes, args)
}

// Annotations reports the tool's behavioural hints.
func (t *typed[Args, Out]) Annotations() Annotations { return t.annotations }

// Confined reports whether a call will run confined, and what confines
// it, as [WithConfined] set.
func (t *typed[Args, Out]) Confined(ctx context.Context, args json.RawMessage) (bool, string) {
	return confinedBy(t.confined, ctx, args)
}

// Replay reports whether a call may run again, as [WithReplay] set.
func (t *typed[Args, Out]) Replay(ctx context.Context, args json.RawMessage) Replay {
	return replayBy(t.replay, ctx, args)
}

// ResumeTask finds a task again, as [WithTaskResumer] set.
func (t *typed[Args, Out]) ResumeTask(ctx context.Context, started Background) (Task, error) {
	return resumeBy(t.resume, ctx, started)
}

func (t *typed[Args, Out]) taskResumerDeclared() bool { return t.resume != nil }

// Facts reports what a call would touch, as [WithFacts] set.
func (t *typed[Args, Out]) Facts(ctx context.Context, args json.RawMessage) (Facts, error) {
	return factsBy(t.facts, ctx, args)
}

func (t *typed[Args, Out]) factsDeclared() bool { return t.facts != nil }

// Flow reports the tool's flow, as [WithFlow] set.
func (t *typed[Args, Out]) Flow() (Flow, bool) { return flowBy(t.flow) }

// confinedBy, replayBy and factsBy answer for a tool built with an
// optional function: the function's answer, or the reader's default
// without one. Without one a tool's factsDeclared is false, so a reader
// never asks it.
func confinedBy(fn func(context.Context, json.RawMessage) (bool, string), ctx context.Context, args json.RawMessage) (bool, string) {
	if fn == nil {
		return false, ""
	}
	return fn(ctx, args)
}

func resumeBy(fn func(context.Context, Background) (Task, error), ctx context.Context, started Background) (Task, error) {
	if fn == nil {
		return nil, ErrTaskLost
	}
	return fn(ctx, started)
}

func replayBy(fn func(context.Context, json.RawMessage) Replay, ctx context.Context, args json.RawMessage) Replay {
	if fn == nil {
		return ReplayUnknown
	}
	return fn(ctx, args)
}

func factsBy(fn func(context.Context, json.RawMessage) (Facts, error), ctx context.Context, args json.RawMessage) (Facts, error) {
	if fn == nil {
		return Facts{}, nil
	}
	return fn(ctx, args)
}

// Execute validates and decodes the arguments, calls the function and
// converts the output.
func (t *typed[Args, Out]) Execute(ctx context.Context, call Call) (Result, error) {
	if t.tree != nil {
		if err := t.tree.ValidateJSON(call.Args); err != nil {
			return Result{}, err
		}
	}
	args, err := Decode[Args](call.Args)
	if err != nil {
		return Result{}, err
	}
	out, err := t.fn(WithCall(ctx, call), args)
	if err != nil {
		return Result{}, err
	}
	return Output(out)
}

// Decode unmarshals the raw arguments into T. Empty arguments decode as
// an empty object. Errors are phrased for the model.
func Decode[T any](raw json.RawMessage) (T, error) {
	var v T
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if err := json.Unmarshal(raw, &v); err != nil {
		return v, fmt.Errorf("invalid arguments: %w", err)
	}
	return v, nil
}

// Output converts a Go value into a Result following the rules of [New].
func Output(v any) (Result, error) {
	switch out := v.(type) {
	case Result:
		return out, nil
	case *Result:
		if out == nil {
			return Result{}, nil
		}
		return *out, nil
	case string:
		return Text(out), nil
	case openresponses.Contents:
		return Parts(out...), nil
	case openresponses.FunctionCallOutputData:
		return Result{Output: out}, nil
	case nil:
		return Result{}, nil
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer && rv.IsNil() {
		return Result{}, nil
	}
	data, err := json.Marshal(v)
	if err != nil {
		return Result{}, fmt.Errorf("encode result: %w", err)
	}
	return Text(string(data)), nil
}

type callKey struct{}

// WithCall attaches the call to ctx so the tool function can find it
// with [CallFrom]. A [New] tool does this before calling its function.
func WithCall(ctx context.Context, call Call) context.Context {
	return context.WithValue(ctx, callKey{}, call)
}

// CallFrom returns the call attached to ctx, if any.
func CallFrom(ctx context.Context) (Call, bool) {
	c, ok := ctx.Value(callKey{}).(Call)
	return c, ok
}

// Progress reports progress on the call attached to ctx. It is a no-op
// when there is no call or the caller did not ask for updates.
func Progress(ctx context.Context, r Result) {
	if c, ok := CallFrom(ctx); ok {
		c.Update(r)
	}
}

var (
	_ Tool         = (*typed[NoArgs, string])(nil)
	_ Strict       = (*typed[NoArgs, string])(nil)
	_ Sequential   = (*typed[NoArgs, string])(nil)
	_ Barrier      = (*typed[NoArgs, string])(nil)
	_ Resource     = (*typed[NoArgs, string])(nil)
	_ CallResource = (*typed[NoArgs, string])(nil)
	_ Annotated    = (*typed[NoArgs, string])(nil)
	_ Confined     = (*typed[NoArgs, string])(nil)
	_ Replayable   = (*typed[NoArgs, string])(nil)
	_ TaskResumer  = (*typed[NoArgs, string])(nil)
	_ Factual      = (*typed[NoArgs, string])(nil)
	_ io.Closer    = (*typedCloser[NoArgs, string])(nil)
)
