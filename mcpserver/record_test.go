package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

// recordsOverMCP is the namespaces of the records a client connected with
// opts takes of a server whose every way to send one is used: a result, a
// failed one, one that hands back a task, that task's end, a cancelled
// task's, and an event, polled and through a source.
func recordsOverMCP(t *testing.T, opts ...mcpclient.Option) map[string]string {
	t.Helper()
	details := partialRecord{Done: 2}
	ended, cancelled := newFakeTask(t, "ended"), newFakeTask(t, "cancelled")
	tool := func(name string, res agenttool.Result, err error) agenttool.Tool {
		res.Details = details
		return agenttool.NewFunc(name, "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) { return res, err })
	}
	srv, err := NewServer("records", "0", tool("result", agenttool.Text("ran"), nil), tool("failure", agenttool.Result{}, errors.New("boom")),
		tool("ends", agenttool.Result{Task: ended}, nil), tool("cancels", agenttool.Result{Task: cancelled}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AddTasks(srv, TasksOptions{PollInterval: 50 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	events, err := AddEvents(srv, EventsOptions{})
	if err != nil {
		t.Fatal(err)
	}
	said, err := events.Register(EventDef{Name: "said", Description: "said", PayloadSchema: json.RawMessage(`{"type":"object"}`), EmitOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	r := (&tasksFixture{srv: srv}).connect(t, append([]mcpclient.Option{mcpclient.WithTasks(), mcpclient.WithEvents()}, opts...)...)

	got := map[string]string{}
	take := func(way string, rec *agenttool.Record) {
		got[way] = ""
		if rec != nil {
			got[way] = rec.NS + " " + string(rec.Data)
		}
	}
	taken := func(way string, res agenttool.Result) agenttool.Result {
		rec, err := agenttool.RecordOf(res.Details)
		if err != nil {
			t.Fatal(err)
		}
		take(way, rec)
		return res
	}
	call := func(name string) agenttool.Result {
		res, _ := remoteTool(t, r, name).Execute(harnessCtx(), agenttool.Call{Args: json.RawMessage(`{}`)})
		return res
	}
	end := func(way string, task agenttool.Task) {
		st := taskEnd(t, task)
		if st.Result == nil {
			st.Result = &agenttool.Result{}
		}
		taken(way, *st.Result)
	}
	taken("a result", call("result"))
	taken("a failure", call("failure"))
	ends, cancels := taken("a task handed back", call("ends")), call("cancels")
	ended.end(agenttool.TaskCompleted, &agenttool.Result{Details: details})
	end("a task's end", ends.Task)
	cancelled.end(agenttool.TaskCancelled, &agenttool.Result{Details: details})
	end("a cancelled task", cancels.Task)

	first, err := r.PollEvents(context.Background(), mcpclient.PollParams{Name: "said"})
	if err != nil {
		t.Fatal(err)
	}
	if err := said.Emit(Event{ID: "e1", Data: json.RawMessage(`{"text":"hi"}`), Meta: recordMeta(details)}); err != nil {
		t.Fatal(err)
	}
	polled, err := r.PollEvents(context.Background(), mcpclient.PollParams{Name: "said", Cursor: first.Cursor})
	if err != nil || len(polled.Events) != 1 {
		t.Fatalf("polled %+v, %v", polled, err)
	}
	take("an event polled", polled.Events[0].Record)
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	sink := eventSink{got: make(chan agenttool.EventOccurrence, 1), stop: stop}
	_ = r.EventSource(mcpclient.EventLoop{Name: "said"}).Watch(ctx, *first.Cursor, sink)
	ev := <-sink.got
	take("an event watched", ev.Record)
	if item, err := json.Marshal(agenttool.EventItem(ev)); err != nil || strings.Contains(string(item), "partial") || strings.Contains(string(item), "done") {
		t.Errorf("the event's item holds the record: %s %v", item, err)
	}
	return got
}

// TestARecordIsTakenOnlyWhenAskedFor: a server may put a record of any
// namespace beside whatever it sends, and the client takes the ones the host
// asked for of that server, by their exact names, on every way in.
func TestARecordIsTakenOnlyWhenAskedFor(t *testing.T) {
	for name, tc := range map[string]struct {
		opts []mcpclient.Option
		want string
	}{
		"none asked for":   {},
		"others asked for": {opts: []mcpclient.Option{mcpclient.WithRecords("test", "test:", "test:partial2", "")}},
		"asked for":        {opts: []mcpclient.Option{mcpclient.WithRecords("x"), mcpclient.WithRecords("y", "test:partial")}, want: `test:partial {"done":2}`},
	} {
		t.Run(name, func(t *testing.T) {
			got := recordsOverMCP(t, tc.opts...)
			if len(got) != 7 {
				t.Errorf("%d ways", len(got))
			}
			for way, rec := range got {
				if rec != tc.want {
					t.Errorf("%s: record %q, want %q", way, rec, tc.want)
				}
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
