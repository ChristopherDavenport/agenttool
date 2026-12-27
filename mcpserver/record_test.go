package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

// TestACancelledTaskCarriesItsRecordOverMCP: a cancelled task has no result
// on the wire, and its owner's record reaches the client all the same.
func TestACancelledTaskCarriesItsRecordOverMCP(t *testing.T) {
	for name, details := range map[string]any{"a record": partialRecord{Done: 2}, "none": nil} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeTask(t, "job")
			_, f := handing(t, TasksOptions{}, func() agenttool.Task { return fake })
			res := callTask(t, f.connect(t, mcpclient.WithTasks()), "hand")
			fake.end(agenttool.TaskCancelled, &agenttool.Result{Details: details})
			st := taskEnd(t, res.Task)
			if st.Status != agenttool.TaskCancelled {
				t.Fatalf("end %+v", st)
			}
			if details == nil {
				if st.Result != nil {
					t.Errorf("a result %+v", st.Result)
				}
				return
			}
			if st.Result == nil {
				t.Fatal("no record")
			}
			if rec, err := agenttool.RecordOf(st.Result.Details); err != nil || rec == nil || rec.NS != "test:partial" || string(rec.Data) != `{"done":2}` {
				t.Errorf("record %+v, %v", rec, err)
			}
		})
	}
}

type eventSink struct {
	got  chan agenttool.EventOccurrence
	stop context.CancelFunc
}

func (s eventSink) Emit(_ context.Context, ev agenttool.EventOccurrence) error {
	s.got <- ev
	s.stop()
	return nil
}

func (eventSink) Gap(context.Context, string) error { return nil }

// TestAnEventCarriesItsRecordOverMCP: the record in an event's _meta is the
// occurrence's, and no part of the item a model reads.
func TestAnEventCarriesItsRecordOverMCP(t *testing.T) {
	srv, err := NewServer("events", "0")
	if err != nil {
		t.Fatal(err)
	}
	events, err := AddEvents(srv, EventsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	typ, err := events.Register(EventDef{Name: "said", Description: "said", PayloadSchema: json.RawMessage(`{"type":"object"}`), EmitOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	r := (&tasksFixture{srv: srv}).connect(t, mcpclient.WithEvents())
	first, err := r.PollEvents(context.Background(), mcpclient.PollParams{Name: "said"})
	if err != nil {
		t.Fatal(err)
	}
	if err := typ.Emit(Event{ID: "e1", Data: json.RawMessage(`{"text":"hi"}`), Meta: recordMeta(partialRecord{Done: 1})}); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	sink := eventSink{got: make(chan agenttool.EventOccurrence, 1), stop: stop}
	_ = r.EventSource(mcpclient.EventLoop{Name: "said"}).Watch(ctx, *first.Cursor, sink)
	ev := <-sink.got
	if ev.Record == nil || ev.Record.NS != "test:partial" || string(ev.Record.Data) != `{"done":1}` {
		t.Errorf("record %+v", ev.Record)
	}
	polled, err := r.PollEvents(context.Background(), mcpclient.PollParams{Name: "said", Cursor: first.Cursor})
	if err != nil || len(polled.Events) != 1 {
		t.Fatalf("polled %+v, %v", polled, err)
	}
	if rec := polled.Events[0].Record(); rec == nil || rec.NS != "test:partial" || (mcpclient.EventOccurrence{}).Record() != nil {
		t.Errorf("the polled event's record %+v", rec)
	}
	item, err := json.Marshal(agenttool.EventItem(ev))
	if err != nil || strings.Contains(string(item), "partial") || strings.Contains(string(item), "done") {
		t.Errorf("the item holds the record: %s %v", item, err)
	}
}
