package agenttool

// Events: things that happen that no call is waiting for, as RFC 0002
// (docs/rfcs/0002-tasks-and-events.md) defines them.

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"sync"
	"time"
)

// EventOccurrence is one thing that happened at a source: a CI run
// failed, a file changed, the language server has new diagnostics, an
// email arrived. It answers no call. The fields are MCP Events'
// occurrence (SEP-3415), so the MCP binding copies them across. Data is
// the source's and is untrusted: a harness frames it as data before a
// model reads it.
//
// Experimental: RFC 0002 is a draft; the API may change in a minor
// version.
type EventOccurrence struct {
	// ID is the event's stable id within its source, which a harness
	// deduplicates on: the same event reached twice, by a replay or by
	// two routes, has the same ID.
	ID string
	// Name is the event's type, "ci.failed".
	Name string
	// Time is when it happened; zero is unknown.
	Time time.Time
	// Data is the payload, a JSON value.
	Data json.RawMessage
	// Cursor is the source's position after this event, which a harness
	// keeps and gives back to [EventSource.Watch] to resume after it.
	// Empty for a source that does not replay.
	Cursor string
	// Cause is the ID of the call whose action caused the event, when
	// the producer knows it: a file watcher fed by the workspace knows
	// which call wrote the file. Empty is unknown, not "nobody". The
	// harness's loop guard keys on it (RFC 0002, Part II). Where the
	// event came from, its source and the call or task that emitted it,
	// is the harness's to stamp, and not a field an emitter sets.
	Cause string
	// Record is the emitter's own record of the event, for the harness's
	// recorder, as a result's Details may hold one ([Recordable]). It is no
	// part of the event: [EventItem] leaves it out, so no model reads it.
	// Nil for none.
	Record *Record
}

// EventSink takes events: the harness's inbox, and anything a source
// writes to. Emit's error is the sink not taking the event, which ends
// the source's Watch without advancing past it.
type EventSink interface {
	Emit(ctx context.Context, ev EventOccurrence) error
	// Gap says events were lost before cursor: the source's record no
	// longer reached back to where the watcher asked to start. A reader
	// that needs them reads the state another way.
	Gap(ctx context.Context, cursor string) error
}

// EventPositioner is an optional property of an [EventSink]: a source
// that learns its position with no event to carry it, a poll that found
// nothing, says it with Position, so a watcher that resumes after a
// restart starts there and not from whatever "now" is then. Events
// between the two would otherwise be lost. A harness keeps the cursor
// as it keeps a taken event's, and never past an event it handed over
// and no run has taken (RFC 0002, A source's records). An error is the
// sink not taking it, which ends the watch as Emit's does.
//
// Experimental: agenttool RFC 0002.
type EventPositioner interface {
	Position(ctx context.Context, cursor string) error
}

// EventSource is something a harness watches: an MCP server's event
// type under a subscription, a watcher a tool set up, the language
// server. Watch delivers the events after from ("" is from now) to sink
// until ctx ends or the source does, and returns what ended it; a
// harness that keeps the last Cursor it was given resumes there.
//
// Experimental: RFC 0002 is a draft; the API may change in a minor
// version.
type EventSource interface {
	Watch(ctx context.Context, from string, sink EventSink) error
}

type eventsKey struct{}

// ContextWithEvents returns ctx carrying sink as the inbox a tool emits
// through, as [ContextWithTasks] carries the harness's tasks. A harness
// binds it to the tool, so the event's source is the tool's and not the
// tool's to claim. A nil sink removes any already on the context.
func ContextWithEvents(ctx context.Context, sink EventSink) context.Context {
	return context.WithValue(ctx, eventsKey{}, sink)
}

// EventsFrom returns the harness's inbox on ctx, if any. A tool without
// one has nowhere to say what happened, and says nothing.
func EventsFrom(ctx context.Context) (EventSink, bool) {
	s, ok := ctx.Value(eventsKey{}).(EventSink)
	return s, ok && s != nil
}

// LocalEvents is an in-process source and sink at once: emitters write
// to it, watchers read from it, and a bounded record lets a watcher
// resume by cursor. It is the reference implementation, for a tool that
// emits in process and for a server serving emitted events. Its cursors
// end with the process.
type LocalEvents struct {
	// Keep is how many events are kept for replay; the default is 1024.
	// A watcher that asks from before the oldest kept is told of a gap.
	Keep int

	mu      sync.Mutex
	seq     int
	oldest  int // the seq of log[0]
	log     []localEvent
	changed chan struct{}
}

type localEvent struct {
	seq int
	ev  EventOccurrence
	gap bool
}

var errEventID = errors.New("agenttool: an event needs an id and a name")

func (l *LocalEvents) keep() int {
	if l.Keep > 0 {
		return l.Keep
	}
	return 1024
}

func (l *LocalEvents) add(e localEvent) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.seq++
	e.seq = l.seq
	if !e.gap {
		e.ev.Cursor = strconv.Itoa(e.seq)
	}
	if len(l.log) == 0 {
		l.oldest = e.seq
	}
	l.log = append(l.log, e)
	if over := len(l.log) - l.keep(); over > 0 {
		l.log = append([]localEvent(nil), l.log[over:]...)
		l.oldest = l.log[0].seq
	}
	if l.changed != nil {
		close(l.changed)
		l.changed = nil
	}
}

// Emit implements [EventSink]. The cursor is LocalEvents' own; an
// upstream's is not kept.
func (l *LocalEvents) Emit(_ context.Context, ev EventOccurrence) error {
	if ev.ID == "" || ev.Name == "" {
		return errEventID
	}
	l.add(localEvent{ev: ev})
	return nil
}

// Gap implements [EventSink]: watchers are told of it in order.
func (l *LocalEvents) Gap(context.Context, string) error {
	l.add(localEvent{gap: true})
	return nil
}

// Watch implements [EventSource].
func (l *LocalEvents) Watch(ctx context.Context, from string, sink EventSink) error {
	l.mu.Lock()
	next := l.seq + 1
	if from != "" {
		n, err := strconv.Atoi(from)
		if err != nil || n < 0 || n > l.seq {
			// A cursor this source never issued, kept across a restart
			// of the process that held it: what came before now is
			// unknown, which is a gap, and the watch goes on from now.
			l.mu.Unlock()
			if err := sink.Gap(ctx, strconv.Itoa(next-1)); err != nil {
				return err
			}
			l.mu.Lock()
		} else {
			next = n + 1
		}
	}
	l.mu.Unlock()
	for {
		l.mu.Lock()
		gap := len(l.log) > 0 && next < l.oldest
		var batch []localEvent
		if gap {
			next = l.oldest
		}
		for _, e := range l.log {
			if e.seq >= next {
				batch = append(batch, e)
			}
		}
		if len(batch) == 0 && l.changed == nil {
			l.changed = make(chan struct{})
		}
		wake := l.changed
		l.mu.Unlock()
		if gap {
			if err := sink.Gap(ctx, strconv.Itoa(next-1)); err != nil {
				return err
			}
		}
		for _, e := range batch {
			var err error
			if e.gap {
				err = sink.Gap(ctx, strconv.Itoa(e.seq))
			} else {
				err = sink.Emit(ctx, e.ev)
			}
			if err != nil {
				return err
			}
			next = e.seq + 1
		}
		if len(batch) > 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-wake:
		}
	}
}

var (
	_ EventSink   = (*LocalEvents)(nil)
	_ EventSource = (*LocalEvents)(nil)
)
