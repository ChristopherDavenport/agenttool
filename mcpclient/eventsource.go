package mcpclient

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
)

// EventSource is one subscription of the remote, l's Name and Arguments,
// as an [agenttool.EventSource] (RFC 0002, Part IV, MCP): a harness runs
// it as any other watched source, through the same inbox, records and
// consent as a tool's events. Watch polls from the cursor the harness
// gives it, with l's Floor, MaxAge, MaxEvents, Seen and Sleep; l's
// Cursors and OnGap are not used, since the harness keeps the cursor and
// the sink is told of a gap.
//
// Each event of a poll goes to the sink in order, the last carrying the
// poll's cursor and the others none, since the server says no position
// between them: a watch resumed from the last cursor taken polls the
// batch again, and the ids deduplicate it. An error from the sink stops
// the watch, which Watch returns, without advancing past the event.
//
// Experimental: agenttool RFC 0002.
func (s *Remote) EventSource(l EventLoop) agenttool.EventSource {
	return &remoteSource{r: s, l: l}
}

// SourceID is the id of the watched source that is server's
// subscription to the event type name with args, stable across restarts
// and however the arguments are spelt: the id its records carry (RFC
// 0002, A source's records).
//
// Experimental: agenttool RFC 0002.
func SourceID(server, name string, args json.RawMessage) string {
	_, canon, _ := strings.Cut(EventKey(name, args), "\x00")
	return "mcp:" + server + "/" + name + " " + canon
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
		for i, ev := range evs {
			occ := agenttool.EventOccurrence{ID: ev.EventID, Name: ev.Name, Time: ev.Timestamp, Data: ev.Data}
			if i == len(evs)-1 && after != nil {
				occ.Cursor = *after
			}
			if err := sink.Emit(ctx, occ); err != nil {
				return err
			}
		}
		return nil
	}, func(ctx context.Context, cursor string) error { return sink.Gap(ctx, cursor) })
}
