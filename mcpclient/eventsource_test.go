package mcpclient

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
)

// sinkRecorder is an agenttool.EventSink that keeps what it is told, and
// refuses the event whose id is refuse.
type sinkRecorder struct {
	mu        sync.Mutex
	events    []agenttool.EventOccurrence
	gaps      []string
	positions []string
	refuse    string
}

func (s *sinkRecorder) Emit(_ context.Context, ev agenttool.EventOccurrence) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ev.ID == s.refuse {
		return errors.New("full")
	}
	s.events = append(s.events, ev)
	return nil
}

func (s *sinkRecorder) Position(_ context.Context, cursor string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.positions = append(s.positions, cursor)
	return nil
}

func (s *sinkRecorder) Gap(_ context.Context, cursor string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gaps = append(s.gaps, cursor)
	return nil
}

// watch runs the remote's source for l from from until the script ends.
func watch(t *testing.T, f *fakeEvents, l EventLoop, from string, sink agenttool.EventSink) error {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := eventsRemote(t, f)
	l.Sleep = func(ctx context.Context, d time.Duration) error {
		f.mu.Lock()
		done := len(f.script) == 0
		f.mu.Unlock()
		if done {
			cancel()
		}
		return ctx.Err()
	}
	return s.EventSource(l).Watch(ctx, from, sink)
}

// TestEventSourceWatch: a subscription as an agenttool.EventSource polls
// from the harness's cursor, hands each new event to the sink in order,
// the last of a poll carrying its cursor, deduplicates by id, and tells
// the sink of a gap before the batch it came with.
func TestEventSourceWatch(t *testing.T) {
	f := &fakeEvents{pages: [][]map[string]any{{desc("n", []string{"poll"}, "")}}}
	f.script = []func(map[string]json.RawMessage) (*fakePollResult, error){
		step("c1", true, 0, "a", "b"),
		step("c2", false, 0, "b", "c"),
		func(map[string]json.RawMessage) (*fakePollResult, error) {
			c := "c3"
			return &fakePollResult{ResultType: "complete", Events: []map[string]any{evt("d")}, Cursor: &c, Truncated: true}, nil
		},
	}
	sink := &sinkRecorder{}
	err := watch(t, f, EventLoop{Name: "n"}, "c0", sink)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Watch = %v, want the context's error", err)
	}
	var got []string
	for _, ev := range sink.events {
		got = append(got, ev.ID+"@"+ev.Cursor)
	}
	if want := "a@,b@c1,c@c2,d@c3"; strings.Join(got, ",") != want {
		t.Errorf("events %v, want %s", got, want)
	}
	if sink.events[0].Name != "n" || string(sink.events[0].Data) != `{"id":"a"}` || sink.events[0].Time.IsZero() {
		t.Errorf("first event %+v", sink.events[0])
	}
	// The gap carries no cursor: c3 comes with d, after it.
	if len(sink.gaps) != 1 || sink.gaps[0] != "" {
		t.Errorf("gaps %q, want one with no cursor", sink.gaps)
	}
	if string(f.polls[0]["cursor"]) != `"c0"` {
		t.Errorf("first poll cursor %s, want the harness's \"c0\"", f.polls[0]["cursor"])
	}
}

// TestEventSourceRefused: an event the sink refuses stops the watch with
// its error, before the poll's cursor is passed on; an empty from polls
// from now.
func TestEventSourceRefused(t *testing.T) {
	f := &fakeEvents{pages: [][]map[string]any{{desc("n", []string{"poll"}, "")}}}
	f.script = []func(map[string]json.RawMessage) (*fakePollResult, error){step("c1", false, 0, "a", "b")}
	sink := &sinkRecorder{refuse: "b"}
	err := watch(t, f, EventLoop{Name: "n"}, "", sink)
	if err == nil || !strings.Contains(err.Error(), "full") {
		t.Fatalf("Watch = %v, want the sink's refusal", err)
	}
	if len(sink.events) != 1 || sink.events[0].ID != "a" || sink.events[0].Cursor != "" {
		t.Errorf("events %+v, want a alone, with no cursor", sink.events)
	}
	if string(f.polls[0]["cursor"]) != "null" {
		t.Errorf("poll cursor %s, want null", f.polls[0]["cursor"])
	}
}

// TestSourceID: a subscription's id is stable however its arguments are
// spelt, and names the server and the type.
func TestSourceID(t *testing.T) {
	a := SourceID("gh", "ci", json.RawMessage(`{"b":1, "a":"secret"}`))
	b := SourceID("gh", "ci", json.RawMessage(`{"a":"secret","b":1}`))
	if a != b || !strings.HasPrefix(a, "mcp:") || len(a) != len("mcp:")+24 {
		t.Errorf("ids %q, %q", a, b)
	}
	if strings.Contains(a, "secret") || strings.Contains(a, "gh") {
		t.Errorf("id %q carries the configuration verbatim", a)
	}
	for _, other := range []string{
		SourceID("gh", "ci", nil),
		SourceID("gh", "ci", json.RawMessage(`{"a":"other","b":1}`)),
		SourceID("gh/ci", "", nil),
		SourceID("g", "h/ci", nil),
	} {
		if other == a {
			t.Errorf("distinct sources share id %q", a)
		}
	}
	if SourceID("gh/ci", "", nil) == SourceID("gh", "/ci", nil) {
		t.Error("a slash in a name makes two sources one")
	}
}

// TestEventSourcePosition: a poll that finds nothing tells a positioner
// sink its cursor, once per move, so a watch resumed after a restart
// does not start from a later now.
func TestEventSourcePosition(t *testing.T) {
	f := &fakeEvents{pages: [][]map[string]any{{desc("n", []string{"poll"}, "")}}}
	f.script = []func(map[string]json.RawMessage) (*fakePollResult, error){
		step("c1", false, 0),
		step("c1", false, 0),
		step("c2", false, 0, "a"),
		step("c3", false, 0),
	}
	sink := &sinkRecorder{}
	_ = watch(t, f, EventLoop{Name: "n"}, "", sink)
	if fmt.Sprint(sink.positions) != "[c1 c3]" {
		t.Errorf("positions %v, want [c1 c3]: the empty polls that moved", sink.positions)
	}
	if len(sink.events) != 1 || sink.events[0].Cursor != "c2" {
		t.Errorf("events %+v", sink.events)
	}
}
