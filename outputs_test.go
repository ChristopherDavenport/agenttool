package agenttool

import (
	"context"
	"testing"
)

// The output limit is the call's own: a nested call under it, attached
// with another id, sees none, and a limit of zero clears it.
func TestOutputLimitIsBoundToItsCall(t *testing.T) {
	if _, ok := OutputLimit(context.Background()); ok {
		t.Error("a bare context has a limit")
	}
	ctx := ContextWithOutputLimit(context.Background(), "c1", 100)
	if n, ok := OutputLimit(ctx); !ok || n != 100 {
		t.Errorf("no call attached: %d %v", n, ok)
	}
	if n, ok := OutputLimit(WithCall(ctx, Call{ID: "c1"})); !ok || n != 100 {
		t.Errorf("its own call: %d %v", n, ok)
	}
	if n, ok := OutputLimit(WithCall(ctx, Call{ID: "inner"})); ok {
		t.Errorf("a nested call saw the outer limit %d", n)
	}
	if _, ok := OutputLimit(ContextWithOutputLimit(ctx, "c1", 0)); ok {
		t.Error("a zero limit did not clear it")
	}
}
