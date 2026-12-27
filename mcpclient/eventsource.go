package mcpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"github.com/ChristopherDavenport/agenttool"
)

// EventSource is one subscription of the remote, l's Name and Arguments,
// as an [agenttool.EventSource] (RFC 0002, Part IV, MCP): a harness runs
// it as any other watched source, through the same inbox, records and
// consent as a tool's events. Watch polls from the cursor the harness
// gives it, with l's Floor, MaxAge, MaxEvents, Seen and Sleep; l's
// Cursors and OnGap are not used, since the harness keeps the cursor and
// the sink is told of a gap, with no cursor: the poll's cursor comes
// with its last event, or as a position, so it is never kept past an
// event the sink has not been handed. A record a server put under
// [RecordMetaKey] in an event's _meta is the occurrence's Record.
//
// Each event of a poll goes to the sink in order, the last carrying the
// poll's cursor and the others none, since the server says no position
// between them: a watch resumed from the last cursor taken polls the
// batch again, and the ids deduplicate it. A poll that found nothing
// tells a sink that is an [agenttool.EventPositioner] its cursor, when
// it moved. An error from the sink stops the watch, which Watch
// returns, without advancing past the event.
//
// Experimental: agenttool RFC 0002.
func (s *Remote) EventSource(l EventLoop) agenttool.EventSource {
	return &remoteSource{r: s, l: l}
}

// SourceID is the id of the watched source that is server's
// subscription to the event type name with args: the records' id (RFC
// 0002, A source's records), stable across restarts and however the
// arguments are spelt. It carries no argument verbatim, since it reaches
// every event's trigger and what the model reads: it is "mcp:" and a
// hash of the server, the type and the canonical arguments. A host says
// what the source is, for the user, in the record's Source.
//
// Experimental: agenttool RFC 0002.
func SourceID(server, name string, args json.RawMessage) string {
	key, _ := json.Marshal([]string{server, EventKey(name, args)})
	sum := sha256.Sum256(key)
	return "mcp:" + hex.EncodeToString(sum[:12])
}

type remoteSource struct {
	r *Remote
	l EventLoop
}

// Watch implements [agenttool.EventSource].
func (rs *remoteSource) Watch(ctx context.Context, from string, sink agenttool.EventSink) error {
	var cursor *string
	if from != "" {
		cursor = &from
	}
	l := rs.l
	l.OnGap = nil
	return rs.r.runEvents(ctx, l, cursor, func(ctx context.Context, evs []EventOccurrence, after *string) error {
		if len(evs) == 0 {
			// A poll that found nothing still moves the position, which
			// a sink that keeps it is told.
			if pos, ok := sink.(agenttool.EventPositioner); ok && after != nil && *after != "" && (cursor == nil || *after != *cursor) {
				if err := pos.Position(ctx, *after); err != nil {
					return err
				}
			}
			cursor = after
			return nil
		}
		cursor = after
		for i, ev := range evs {
			occ := agenttool.EventOccurrence{ID: ev.EventID, Name: ev.Name, Time: ev.Timestamp, Data: ev.Data, Record: ev.Record()}
			if i == len(evs)-1 && after != nil {
				occ.Cursor = *after
			}
			if err := sink.Emit(ctx, occ); err != nil {
				return err
			}
		}
		return nil
	}, func(ctx context.Context, _ string) error {
		// The gap is told before the poll's events are handed over, so
		// it carries no cursor: one saved now would pass them. The
		// poll's cursor reaches the sink with its last event, or as a
		// position when it had none.
		return sink.Gap(ctx, "")
	})
}
