package agenttool

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/openresponses"
)

func TestEventItemJSON(t *testing.T) {
	when := time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC)
	tests := []struct {
		name string
		occ  EventOccurrence
		want string
	}{
		{"whole", EventOccurrence{ID: "e1", Name: "ci.failed", Time: when,
			Data: json.RawMessage(`{"run":7}`), Cause: "call_1", Cursor: "42"},
			`{"type":"agenttool:event","id":"e1","name":"ci.failed","timestamp":"2026-12-17T10:30:00Z","data":{"run":7},"cause":"call_1","cursor":"42"}`},
		{"zero fields omitted", EventOccurrence{ID: "e2", Name: "tick"},
			`{"type":"agenttool:event","id":"e2","name":"tick"}`},
		{"data not json kept as a string", EventOccurrence{ID: "e3", Name: "x", Data: json.RawMessage(`not json`)},
			`{"type":"agenttool:event","id":"e3","name":"x","data":"not json"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			item := EventItem(tt.occ)
			b, err := json.Marshal(item)
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != tt.want {
				t.Fatalf("json = %s\nwant   %s", b, tt.want)
			}
			if item.ItemType() != EventItemType {
				t.Fatalf("ItemType = %q", item.ItemType())
			}
		})
	}
}

func TestEventItemRoundTrip(t *testing.T) {
	when := time.Date(2026, 12, 17, 10, 30, 0, 123, time.UTC)
	big := `{"log":"` + strings.Repeat("x", 1<<20) + `"}`
	tests := []struct {
		name string
		occ  EventOccurrence
	}{
		{"whole", EventOccurrence{ID: "e1", Name: "ci.failed", Time: when,
			Data: json.RawMessage(`{"run":7}`), Cause: "call_1", Cursor: "42"}},
		{"bare", EventOccurrence{ID: "e2", Name: "tick"}},
		{"large data", EventOccurrence{ID: "e3", Name: "log", Data: json.RawMessage(big)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Items, as a record holds them.
			b, err := json.Marshal(openresponses.Items{openresponses.UserText("hi"), EventItem(tt.occ)})
			if err != nil {
				t.Fatal(err)
			}
			var items openresponses.Items
			if err := json.Unmarshal(b, &items); err != nil {
				t.Fatal(err)
			}
			if len(items) != 2 {
				t.Fatalf("items = %d", len(items))
			}
			check(t, items[1], tt.occ)

			// A whole request, as a harness sends it.
			rb, err := json.Marshal(openresponses.Request{Model: "m", Input: openresponses.Items{EventItem(tt.occ)}})
			if err != nil {
				t.Fatal(err)
			}
			var req openresponses.Request
			if err := json.Unmarshal(rb, &req); err != nil {
				t.Fatal(err)
			}
			if len(req.Input) != 1 {
				t.Fatalf("input = %d", len(req.Input))
			}
			check(t, req.Input[0], tt.occ)
		})
	}
}

func check(t *testing.T, item openresponses.Item, want EventOccurrence) {
	t.Helper()
	got, ok := EventOf(item)
	if !ok {
		t.Fatalf("EventOf false for %T", item)
	}
	if got.ID != want.ID || got.Name != want.Name || !got.Time.Equal(want.Time) ||
		got.Cause != want.Cause || got.Cursor != want.Cursor {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	if string(got.Data) != string(want.Data) {
		t.Fatalf("data len %d, want %d", len(got.Data), len(want.Data))
	}
}

func TestEventOfOtherItems(t *testing.T) {
	for name, item := range map[string]openresponses.Item{
		"nil":     nil,
		"message": openresponses.UserText("hi"),
		"gap":     EventGapItem(EventGap{Dropped: 1}),
		"unknown": &openresponses.UnknownItem{Type: "other:thing", Raw: json.RawMessage(`{"type":"other:thing"}`)},
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := EventOf(item); ok {
				t.Fatal("EventOf true")
			}
		})
	}
	if _, ok := EventGapOf(EventItem(EventOccurrence{ID: "a", Name: "b"})); ok {
		t.Fatal("EventGapOf true for an event")
	}
	if _, ok := EventGapOf(openresponses.UserText("hi")); ok {
		t.Fatal("EventGapOf true for a message")
	}
}

func TestEventGapItem(t *testing.T) {
	tests := []struct {
		name string
		gap  EventGap
		want string
	}{
		{"dropped", EventGap{Dropped: 3}, `{"type":"agenttool:event_gap","dropped":3}`},
		{"lost", EventGap{Lost: true}, `{"type":"agenttool:event_gap","lost":true}`},
		{"lost with cursor", EventGap{Lost: true, Cursor: "9"}, `{"type":"agenttool:event_gap","lost":true,"cursor":"9"}`},
		{"both", EventGap{Dropped: 2, Lost: true}, `{"type":"agenttool:event_gap","dropped":2,"lost":true}`},
		{"zero", EventGap{}, `{"type":"agenttool:event_gap"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			b, err := json.Marshal(EventGapItem(tt.gap))
			if err != nil {
				t.Fatal(err)
			}
			if string(b) != tt.want {
				t.Fatalf("json = %s\nwant   %s", b, tt.want)
			}
			var items openresponses.Items
			if err := json.Unmarshal([]byte("["+string(b)+"]"), &items); err != nil {
				t.Fatal(err)
			}
			got, ok := EventGapOf(items[0])
			if !ok || got != tt.gap {
				t.Fatalf("EventGapOf = %+v, %v; want %+v", got, ok, tt.gap)
			}
			rb, err := json.Marshal(openresponses.Request{Input: items})
			if err != nil {
				t.Fatal(err)
			}
			var req openresponses.Request
			if err := json.Unmarshal(rb, &req); err != nil {
				t.Fatal(err)
			}
			if got, ok := EventGapOf(req.Input[0]); !ok || got != tt.gap {
				t.Fatalf("after a request: %+v, %v", got, ok)
			}
		})
	}
}
