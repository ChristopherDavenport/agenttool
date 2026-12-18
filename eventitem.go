package agenttool

// Events as items: how a harness holds an occurrence in a request and a
// record, as RFC 0002 (Delivery, the record) defines them.

import (
	"bytes"
	"encoding/json"
	"time"

	"github.com/ChristopherDavenport/openresponses"
)

const (
	// EventItemType is the extension type of an item holding an
	// [EventOccurrence].
	EventItemType = "agenttool:event"
	// EventGapItemType is the extension type of an item holding an
	// [EventGap]: events dropped, or lost before a cursor.
	EventGapItemType = "agenttool:event_gap"
)

// eventWire is an occurrence's JSON: MCP Events' members (id, name,
// timestamp, data, cursor) and the cause. EventOccurrence has no JSON
// tags of its own; the RFC's names are these.
type eventWire struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Timestamp *time.Time      `json:"timestamp,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
	Cause     string          `json:"cause,omitempty"`
	Cursor    string          `json:"cursor,omitempty"`
}

// EventItem returns occ as an item of type [EventItemType], with its
// data whole. The item is an [openresponses.UnknownItem], which is what
// [openresponses.Items] decodes the type as, so it survives JSON in a
// request or a record and [EventOf] reads it back. Where the event came
// from is the harness's to put on the input's trigger, not on the item.
//
// Experimental: RFC 0002 is a draft.
func EventItem(occ EventOccurrence) openresponses.Item {
	w := eventWire{Type: EventItemType, ID: occ.ID, Name: occ.Name,
		Data: occ.Data, Cause: occ.Cause, Cursor: occ.Cursor}
	if !occ.Time.IsZero() {
		t := occ.Time
		w.Timestamp = &t
	}
	if len(bytes.TrimSpace(w.Data)) == 0 {
		w.Data = nil
	}
	raw, err := json.Marshal(w)
	if err != nil {
		// Data that is not valid JSON: keep it as a string rather than
		// lose the event.
		w.Data, _ = json.Marshal(string(occ.Data))
		raw, _ = json.Marshal(w)
	}
	return &openresponses.UnknownItem{Type: EventItemType, ID: occ.ID, Raw: raw}
}

// EventOf reads an event back from an item: one [EventItem] made, or
// one decoded from JSON. It reports false for any other item.
func EventOf(item openresponses.Item) (EventOccurrence, bool) {
	raw, ok := itemOfType(item, EventItemType)
	if !ok {
		return EventOccurrence{}, false
	}
	var w eventWire
	if err := json.Unmarshal(raw, &w); err != nil {
		return EventOccurrence{}, false
	}
	occ := EventOccurrence{ID: w.ID, Name: w.Name, Cause: w.Cause, Cursor: w.Cursor}
	if w.Timestamp != nil {
		occ.Time = *w.Timestamp
	}
	if len(w.Data) > 0 {
		occ.Data = append(json.RawMessage(nil), w.Data...)
	}
	return occ, true
}

// EventGap is events the harness did not get, as an item: a count
// dropped, as when a run's inbox was full, or events lost before a
// cursor because the source no longer held them (RFC 0002, Sources and
// sinks). It tells a reader that what follows is not all there was.
//
// Experimental: RFC 0002 is a draft.
type EventGap struct {
	// Dropped is how many events were dropped; zero is not counted.
	Dropped int `json:"dropped,omitempty"`
	// Lost says events were lost before Cursor: the source's record no
	// longer reached back to where the watcher asked to start.
	Lost bool `json:"lost,omitempty"`
	// Cursor is the position after the last event lost; empty when the
	// source gave none.
	Cursor string `json:"cursor,omitempty"`
}

// EventGapItem returns gap as an item of type [EventGapItemType], an
// [openresponses.UnknownItem] as [EventItem] returns.
func EventGapItem(gap EventGap) openresponses.Item {
	raw, _ := json.Marshal(struct {
		Type string `json:"type"`
		EventGap
	}{EventGapItemType, gap})
	return &openresponses.UnknownItem{Type: EventGapItemType, Raw: raw}
}

// EventGapOf reads a gap back from an item, false for any other item.
func EventGapOf(item openresponses.Item) (EventGap, bool) {
	raw, ok := itemOfType(item, EventGapItemType)
	if !ok {
		return EventGap{}, false
	}
	var g EventGap
	if err := json.Unmarshal(raw, &g); err != nil {
		return EventGap{}, false
	}
	return g, true
}

// itemOfType returns item's JSON when its type is typ.
func itemOfType(item openresponses.Item, typ string) (json.RawMessage, bool) {
	if item == nil || item.ItemType() != typ {
		return nil, false
	}
	if u, ok := item.(*openresponses.UnknownItem); ok && len(u.Raw) > 0 {
		return u.Raw, true
	}
	raw, err := json.Marshal(item)
	if err != nil {
		return nil, false
	}
	return raw, true
}
