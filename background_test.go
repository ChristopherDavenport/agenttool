package agenttool_test

import (
	"context"
	"encoding/json"
	"sync"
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

// A producer writes no consent: a background call's and a task's started
// records carry none, the harness's recorder stamps it. A watched
// source's records are of kind source, with its consent and what it is.
func TestTheHarnessDeclaresConsentAndSources(t *testing.T) {
	var got []agenttool.Background
	var mu sync.Mutex
	ctx := agenttool.ContextWithRecorder(context.Background(), func(_ context.Context, rec *agenttool.Record) error {
		var b agenttool.Background
		if err := json.Unmarshal(rec.Data, &b); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		got = append(got, b)
		mu.Unlock()
		return nil
	})
	cctx := agenttool.WithCall(ctx, agenttool.Call{ID: "call_1"})
	if err := agenttool.BackgroundStart(cctx, "process", "3"); err != nil {
		t.Fatal(err)
	}
	var l agenttool.LocalTasks
	task, err := l.Start(cctx, func(wctx context.Context) (agenttool.Result, error) {
		return agenttool.Text("done"), agenttool.SetTaskRef(wctx, json.RawMessage(`{"pgid":7}`))
	})
	if err != nil {
		t.Fatal(err)
	}
	<-task.Done()
	if err := agenttool.SourceStart(ctx, "mcp:abc", "gh ci", agenttool.ConsentConfig); err != nil {
		t.Fatal(err)
	}
	if err := agenttool.SourceEnd(ctx, "mcp:abc", "session closed"); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	var started, sources []agenttool.Background
	for _, b := range got {
		switch {
		case b.Kind == agenttool.BackgroundKindSource:
			sources = append(sources, b)
		case b.Phase == agenttool.BackgroundStarted:
			started = append(started, b)
		}
	}
	if len(started) != 3 {
		t.Fatalf("started records %+v, want the call's, the task's and its rewrite", started)
	}
	for _, b := range started {
		if b.Consent != "" {
			t.Errorf("started record %+v: a producer wrote consent %q", b, b.Consent)
		}
	}
	if string(started[2].Ref) != `{"pgid":7}` {
		t.Errorf("rewrite %+v, want the ref", started[2])
	}
	if len(sources) != 2 || sources[0].Phase != agenttool.BackgroundStarted || sources[0].Consent != "config" ||
		sources[0].Source != "gh ci" || sources[1].Phase != agenttool.BackgroundEnded || sources[1].Reason != "session closed" ||
		sources[1].ID != sources[0].ID {
		t.Errorf("source records %+v", sources)
	}
}

func TestValidConsent(t *testing.T) {
	for c, want := range map[string]bool{
		"": true, "config": true, "person": true, "rule:user": true, agenttool.ConsentRule("session"): true,
		"rule:": false, "rule:a b": false, "anyone": false, "Person": false,
	} {
		if got := agenttool.ValidConsent(c); got != want {
			t.Errorf("ValidConsent(%q) = %v, want %v", c, got, want)
		}
	}
}
