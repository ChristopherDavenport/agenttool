package mcpserver

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"sync"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// twoClients serves one emit-only "note" event on one server to two
// clients, "a" and "b", over in-memory transports. A note is kept for the
// principal its Meta names.
func twoClients(t *testing.T, mod func(*EventsOptions, func(*sdk.ServerSession) string)) (et *EventType, poll func(client string) string) {
	t.Helper()
	var mu sync.Mutex
	names := map[*sdk.ServerSession]string{}
	nameOf := func(ss *sdk.ServerSession) string {
		mu.Lock()
		defer mu.Unlock()
		return names[ss]
	}
	opts := EventsOptions{epoch: "abcd1234"}
	if mod != nil {
		mod(&opts, nameOf)
	}
	srv := sdk.NewServer(&sdk.Implementation{Name: "events", Version: "1"}, nil)
	ev, err := AddEvents(srv, opts)
	if err != nil {
		t.Fatal(err)
	}
	et, err = ev.Register(EventDef{
		Name: "note", Description: "notes", PayloadSchema: json.RawMessage(countSchema), EmitOnly: true,
		Match: func(c EventContext, e Event, _ json.RawMessage) bool {
			return c.Principal == "" || e.Meta["for"] == c.Principal
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	clients := map[string]*sdk.ClientSession{}
	for _, name := range []string{"a", "b"} {
		ct, st := sdk.NewInMemoryTransports()
		ss, err := srv.Connect(context.Background(), st, nil)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		names[ss] = name
		mu.Unlock()
		client := sdk.NewClient(&sdk.Implementation{Name: name, Version: "1"}, nil)
		if err := sdk.AddSendingCustomMethod[*eventsParams, *rawResult](client, EventsPollMethod); err != nil {
			t.Fatal(err)
		}
		cs, err := client.Connect(context.Background(), ct, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		clients[name] = cs
	}
	poll = func(client string) string {
		t.Helper()
		var from eventsParams
		_ = json.Unmarshal([]byte(`{"name":"note","cursor":"eabcd1234.0"}`), &from)
		res, err := sdk.CallCustomMethod[*eventsParams, *rawResult](context.Background(), clients[client], EventsPollMethod, &from)
		if err != nil {
			t.Fatalf("poll %s: %v", client, err)
		}
		var out pollOut
		if err := json.Unmarshal(res.raw, &out); err != nil {
			t.Fatal(err)
		}
		got := strings.Split(ids(out), ",")
		sort.Strings(got)
		return strings.Join(got, ",")
	}
	return et, poll
}

func emitFor(t *testing.T, et *EventType, id, who string) {
	t.Helper()
	if err := et.Emit(Event{ID: id, Data: json.RawMessage(`{"n":1}`), Meta: map[string]any{"for": who}}); err != nil {
		t.Fatal(err)
	}
}

// With PrincipalOf naming the session's client, each client polls only
// its own events, and the context carries the session.
func TestEventsPrincipalOfKeepsClientsApart(t *testing.T) {
	sawSession := false
	var mu sync.Mutex
	et, poll := twoClients(t, func(o *EventsOptions, nameOf func(*sdk.ServerSession) string) {
		o.PrincipalOf = func(ctx context.Context, _ *sdk.RequestExtra, ss *sdk.ServerSession) string {
			if s, ok := SessionFrom(ctx); ok && s == ss {
				mu.Lock()
				sawSession = true
				mu.Unlock()
			}
			return nameOf(ss)
		}
		// Ignored when PrincipalOf is set.
		o.Principal = func(*sdk.RequestExtra) string { return "ignored" }
	})
	emitFor(t, et, "to-a", "a")
	emitFor(t, et, "to-b", "b")
	if got := poll("a"); got != "to-a" {
		t.Errorf("a got %q", got)
	}
	if got := poll("b"); got != "to-b" {
		t.Errorf("b got %q", got)
	}
	if !sawSession {
		t.Error("SessionFrom did not work in PrincipalOf's context")
	}
}

// Without it, over a transport with no request, every request is one
// principal and both clients get both events: today's behaviour.
func TestEventsWithoutPrincipalOfSharesEvents(t *testing.T) {
	et, poll := twoClients(t, nil)
	emitFor(t, et, "to-a", "a")
	emitFor(t, et, "to-b", "b")
	for _, c := range []string{"a", "b"} {
		if got := poll(c); got != "to-a,to-b" {
			t.Errorf("%s got %q", c, got)
		}
	}
}
