package agenttool_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
)

// collect is a sink that keeps what it is given.
type collect struct {
	mu     sync.Mutex
	events []agenttool.EventOccurrence
	gaps   []string
	got    chan struct{}
}

func newCollect() *collect { return &collect{got: make(chan struct{}, 64)} }

func (c *collect) Emit(_ context.Context, ev agenttool.EventOccurrence) error {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	c.got <- struct{}{}
	return nil
}

func (c *collect) Gap(_ context.Context, cursor string) error {
	c.mu.Lock()
	c.gaps = append(c.gaps, cursor)
	c.mu.Unlock()
	c.got <- struct{}{}
	return nil
}

func (c *collect) wait(t *testing.T, n int) {
	t.Helper()
	for range n {
		select {
		case <-c.got:
		case <-time.After(5 * time.Second):
			t.Fatal("nothing delivered")
		}
	}
}

func (c *collect) ids() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for _, e := range c.events {
		ids = append(ids, e.ID)
	}
	return ids
}

func emit(t *testing.T, s agenttool.EventSink, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := s.Emit(context.Background(), agenttool.EventOccurrence{ID: id, Name: "file.changed"}); err != nil {
			t.Fatal(err)
		}
	}
}

func watch(src agenttool.EventSource, from string, sink agenttool.EventSink) (stop func() error) {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- src.Watch(ctx, from, sink) }()
	return func() error { cancel(); return <-done }
}

func TestAToolEmitsThroughTheHarnessInbox(t *testing.T) {
	if _, ok := agenttool.EventsFrom(context.Background()); ok {
		t.Fatal("an inbox on a bare context")
	}
	inbox := newCollect()
	ctx := agenttool.ContextWithEvents(context.Background(), inbox)
	sink, ok := agenttool.EventsFrom(ctx)
	if !ok {
		t.Fatal("no inbox")
	}
	emit(t, sink, "a")
	inbox.wait(t, 1)
	if _, ok := agenttool.EventsFrom(agenttool.ContextWithEvents(ctx, nil)); ok {
		t.Fatal("a nil inbox did not remove it")
	}
}

func TestLocalEventsWatchesFromNowAndResumesByCursor(t *testing.T) {
	src := &agenttool.LocalEvents{}
	emit(t, src, "before") // from now: not seen

	first := newCollect()
	stop := watch(src, "", first)
	time.Sleep(10 * time.Millisecond)
	emit(t, src, "a", "b")
	first.wait(t, 2)
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Fatalf("watch ended with %v", err)
	}
	if got := first.ids(); len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Fatalf("got %v", got)
	}
	cursor := first.events[0].Cursor // as if the harness stopped after a

	emit(t, src, "c")
	again := newCollect()
	stop = watch(src, cursor, again)
	again.wait(t, 2)
	_ = stop()
	if got := again.ids(); len(got) != 2 || got[0] != "b" || got[1] != "c" {
		t.Fatalf("resumed with %v", got)
	}
}

func TestLocalEventsSaysWhenItNoLongerReachesBack(t *testing.T) {
	src := &agenttool.LocalEvents{Keep: 2}
	emit(t, src, "a")
	c := newCollect()
	stop := watch(src, "", c)
	time.Sleep(10 * time.Millisecond)
	_ = stop()
	emit(t, src, "b", "c", "d") // a's cursor is 1; only c and d are kept

	got := newCollect()
	stop = watch(src, "1", got)
	got.wait(t, 3)
	_ = stop()
	if len(got.gaps) != 1 {
		t.Fatalf("gaps %v", got.gaps)
	}
	if ids := got.ids(); len(ids) != 2 || ids[0] != "c" || ids[1] != "d" {
		t.Fatalf("got %v", ids)
	}
}

func TestLocalEventsRefusesAnEventWithoutAnID(t *testing.T) {
	if err := (&agenttool.LocalEvents{}).Emit(context.Background(), agenttool.EventOccurrence{Name: "x"}); err == nil {
		t.Fatal("took an event with no id")
	}
}

func TestLocalEventsReadsACursorItNeverIssuedAsAGap(t *testing.T) {
	src := &agenttool.LocalEvents{}
	emit(t, src, "before")
	c := newCollect()
	stop := watch(src, "999", c) // kept by a process that is gone
	c.wait(t, 1)
	emit(t, src, "after")
	c.wait(t, 1)
	_ = stop()
	if len(c.gaps) != 1 {
		t.Fatalf("gaps %v", c.gaps)
	}
	if ids := c.ids(); len(ids) != 1 || ids[0] != "after" {
		t.Fatalf("got %v, want only what came after", ids)
	}
}
