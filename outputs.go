package agenttool

import "context"

// Outputs is a harness's store of tool outputs it kept whole: a result
// cut before the model saw it is kept here, and the model reads it back
// later by the id the cut result names. It is a capability of the
// harness, not of the workspace a tool acts in, and a tool finds it on
// its context ([OutputsFrom]) as it finds the [Elicitor]: a harness
// that keeps outputs puts it there with [ContextWithOutputs].
//
// The harness/ package holds what is built on it: harness.Cap, which
// cuts a tool's results to a limit and keeps the whole, and
// harness.ReadOutput, the read_output tool.
type Outputs interface {
	// Keep stores text and returns the id it is kept under, an opaque
	// string the model is shown. An error is the store failing to keep
	// it: the cut result then says the whole is not kept. Keep is
	// called with the call's context, which may be canceled by the
	// time the output is done; a store that must finish its write
	// detaches from it.
	Keep(ctx context.Context, text string) (id string, err error)
	// Read returns what was kept under id. An id this store did not
	// keep is an error, whatever else it names: a model may give any
	// string, and only the outputs this harness kept are readable.
	Read(ctx context.Context, id string) ([]byte, error)
}

type outputsKey struct{}

// ContextWithOutputs returns ctx carrying o as the store a tool keeps
// its cut outputs in. A nil o removes any store already on the context,
// so a tool under it keeps nothing.
func ContextWithOutputs(ctx context.Context, o Outputs) context.Context {
	return context.WithValue(ctx, outputsKey{}, o)
}

// OutputsFrom returns the store of kept outputs on ctx, if any.
func OutputsFrom(ctx context.Context) (Outputs, bool) {
	o, ok := ctx.Value(outputsKey{}).(Outputs)
	return o, ok && o != nil
}

// outputLimit is the limit [ContextWithOutputLimit] puts on a context,
// bound to the call it is for.
type outputLimit struct {
	callID string
	limit  int
}

type outputLimitKey struct{}

// ContextWithOutputLimit returns ctx carrying limit as the most bytes of
// the result of the call with id callID that the harness sends the
// model. A harness that cuts results (harness.Cap does) puts it on the
// context before it runs the tool, so a tool that can fit its own
// result better than a generic cut, keeping the tail of a log, whole
// matches of a search, or a hint to read on from an offset, finds its
// budget with [OutputLimit] and fits it. A limit of zero or less
// removes any limit already on the context.
func ContextWithOutputLimit(ctx context.Context, callID string, limit int) context.Context {
	if limit <= 0 {
		return context.WithValue(ctx, outputLimitKey{}, outputLimit{})
	}
	return context.WithValue(ctx, outputLimitKey{}, outputLimit{callID: callID, limit: limit})
}

// OutputLimit returns the most bytes of its result the harness sends
// the model for the call running on ctx, and false when the harness
// sets none. A result that fits is sent whole; one over it the harness
// still cuts. A tool that fits its own result and wants the whole
// readable keeps it in the [Outputs] on the context.
//
// The limit is bound to its call: under a call attached to ctx with
// another id ([WithCall]), such as a tool a sub-agent runs inside this
// call, OutputLimit reports none, since that result is not the one the
// limit is for.
func OutputLimit(ctx context.Context) (int, bool) {
	l, ok := ctx.Value(outputLimitKey{}).(outputLimit)
	if !ok || l.limit <= 0 {
		return 0, false
	}
	if c, ok := CallFrom(ctx); ok && c.ID != l.callID {
		return 0, false
	}
	return l.limit, true
}
