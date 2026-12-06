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
