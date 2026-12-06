package agenttool_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
)

// A background record is written through the recorder on the context,
// under its namespace, started then ended, with the call the context
// carries; with no recorder it is a no-op.
func TestBackgroundRecordsAreWrittenBesideTheCall(t *testing.T) {
	var got []agenttool.Background
	var calls []string
	ctx := agenttool.ContextWithRecorder(context.Background(), func(ctx context.Context, rec *agenttool.Record) error {
		if rec.NS != agenttool.BackgroundNS {
			t.Errorf("namespace %q, want %q", rec.NS, agenttool.BackgroundNS)
		}
		var b agenttool.Background
		if err := json.Unmarshal(rec.Data, &b); err != nil {
			t.Fatal(err)
		}
		got = append(got, b)
		c, _ := agenttool.CallFrom(ctx)
		calls = append(calls, c.ID)
		return nil
	})
	ctx = agenttool.WithCall(ctx, agenttool.Call{ID: "call_1"})
	if err := agenttool.BackgroundStart(ctx, "process", "3"); err != nil {
		t.Fatal(err)
	}
	// The work ends after the call returned: its context is detached
	// from the call's cancellation and still names the call.
	ended, cancel := context.WithCancel(ctx)
	cancel()
	if err := agenttool.BackgroundEnd(context.WithoutCancel(ended), "process", "3", "exited 0"); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Phase != agenttool.BackgroundStarted || got[1].Phase != agenttool.BackgroundEnded ||
		got[0].ID != "3" || got[0].Kind != "process" || got[1].Reason != "exited 0" || got[0].Reason != "" ||
		got[0].At.IsZero() || got[1].At.Before(got[0].At) {
		t.Fatalf("records %+v", got)
	}
	if calls[0] != "call_1" || calls[1] != "call_1" {
		t.Errorf("calls %q, want both call_1", calls)
	}
	if err := agenttool.BackgroundStart(context.Background(), "process", "4"); err != nil {
		t.Errorf("with no recorder: %v", err)
	}
}
