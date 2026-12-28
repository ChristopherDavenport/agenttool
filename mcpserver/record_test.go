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
// task's, each of the two found again, and an event, polled and through a
// source.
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
	end("a task found again", resume(t, r, ends.Task.ID()))
	end("a cancelled task found again", resume(t, r, cancels.Task.ID()))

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
			if len(got) != 9 {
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

// TestARecordPassesAProxyWhichAskedForIt: tools consumed and served again send
// on the records the proxy asked its server for, and no other, and the proxy's
// client asks the proxy in its turn.
func TestARecordPassesAProxyWhichAskedForIt(t *testing.T) {
	asks := mcpclient.WithRecords("test:partial")
	for name, tc := range map[string]struct {
		proxy, client []mcpclient.Option
		want          bool
	}{
		"both asked":       {proxy: []mcpclient.Option{asks}, client: []mcpclient.Option{asks}, want: true},
		"the proxy alone":  {proxy: []mcpclient.Option{asks}},
		"the client alone": {client: []mcpclient.Option{asks}},
	} {
		t.Run(name, func(t *testing.T) {
			details := partialRecord{Done: 2}
			ended, cancelled := newFakeTask(t, "ended"), newFakeTask(t, "cancelled")
			serve := func(tools ...agenttool.Tool) *tasksFixture {
				srv, err := NewServer("records", "0", tools...)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := AddTasks(srv, TasksOptions{PollInterval: 50 * time.Millisecond}); err != nil {
					t.Fatal(err)
				}
				return &tasksFixture{srv: srv}
			}
			tool := func(name string, res agenttool.Result) agenttool.Tool {
				res.Details = details
				return agenttool.NewFunc(name, "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) { return res, nil })
			}
			origin := serve(tool("result", agenttool.Text("ran")), tool("ends", agenttool.Result{Task: ended}), tool("cancels", agenttool.Result{Task: cancelled}))
			first := origin.connect(t, append(tc.proxy, mcpclient.WithTasks())...)
			r := serve(first.Tools()...).connect(t, append(tc.client, mcpclient.WithTasks())...)
			check := func(way string, res agenttool.Result) {
				t.Helper()
				if rec, err := agenttool.RecordOf(res.Details); err != nil || (rec != nil) != tc.want || rec != nil && (rec.NS != "test:partial" || string(rec.Data) != `{"done":2}`) {
					t.Errorf("%s: record %+v, %v", way, rec, err)
				}
			}
			res, err := remoteTool(t, r, "result").Execute(harnessCtx(), agenttool.Call{Args: json.RawMessage(`{}`)})
			if err != nil {
				t.Fatal(err)
			}
			check("a result", res)
			ends, cancels := callTask(t, r, "ends"), callTask(t, r, "cancels")
			check("a task handed back", ends)
			ended.end(agenttool.TaskCompleted, &agenttool.Result{Details: details})
			cancelled.end(agenttool.TaskCancelled, &agenttool.Result{Details: details})
			for way, task := range map[string]agenttool.Task{"a task's end": ends.Task, "a cancelled task": cancels.Task} {
				st := taskEnd(t, task)
				if st.Result == nil {
					st.Result = &agenttool.Result{}
				}
				check(way, *st.Result)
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
