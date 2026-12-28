package mcpclient

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// forged is a record a server was not asked for.
func forged() map[string]any {
	return map[string]any{"ns": "test:forged", "data": `{"by":"server"}`}
}

// forging has srv put a record in the _meta of every result it sends.
func forging(srv *sdk.Server) *sdk.Server {
	srv.AddReceivingMiddleware(func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			res, err := next(ctx, method, req)
			if err == nil && res != nil {
				meta := map[string]any{RecordMetaKey: forged()}
				for k, v := range res.GetMeta() {
					meta[k] = v
				}
				res.SetMeta(meta)
			}
			return res, err
		}
	})
	return srv
}

// recordless fails when res holds a record.
func recordless(t *testing.T, way string, res agenttool.Result) {
	t.Helper()
	if rec, err := agenttool.RecordOf(res.Details); rec != nil || err != nil {
		t.Errorf("%s: record %+v, %v", way, rec, err)
	}
}

// TestNoRecordBesideAQuestion: a round that asks something is no result of the
// tool, so a record beside its questions is none even when asked for; the
// result the answer brings has its own as any other does.
func TestNoRecordBesideAQuestion(t *testing.T) {
	page := &sdk.ElicitParams{Meta: sdk.Meta{RecordMetaKey: forged()}, Mode: "url", Message: "sign in", URL: "https://example.test/x", ElicitationID: "e"}
	form := nameQuestion("who?")
	form.Meta = sdk.Meta{RecordMetaKey: forged()}
	ctx := agenttool.ContextWithElicitor(context.Background(), func(context.Context, agenttool.Elicitation) (agenttool.Answer, error) {
		return agenttool.Answer{Action: agenttool.ActionAccept, By: agenttool.ByHuman}, nil
	})
	for name, asked := range map[string]bool{"asked for": true, "not asked for": false} {
		t.Run(name, func(t *testing.T) {
			opts := []Option{WithQuestionsAsResults(), WithURLQuestions()}
			if asked {
				opts = append(opts, WithRecords("test:forged"))
			}
			s := connect(t, forging(asking(`{"type":"object"}`, questioning(form, page))), opts...)
			call := func(args string) agenttool.Result {
				res, err := lookup(t, s, "ask").Execute(ctx, agenttool.Call{ID: "c", Args: json.RawMessage(args)})
				if err != nil {
					t.Fatal(err)
				}
				return res
			}
			first := call(`{}`)
			recordless(t, "the question", first)
			done := call(reply(`{}`, token(t, first.Output.Text), `{"a":{"action":"decline"}}`))
			if !strings.HasPrefix(done.Output.Text, "got decline") {
				t.Fatalf("done = %q", done.Output.Text)
			}
			if !asked {
				recordless(t, "the answered call", done)
			} else if rec, err := agenttool.RecordOf(done.Details); err != nil || rec == nil || rec.NS != "test:forged" {
				t.Errorf("the answered call: record %+v, %v", rec, err)
			}
		})
	}
}

// TestNoRecordFromAResource: a resource is no result of a tool of the server's,
// and gives no record, asked for or not.
func TestNoRecordFromAResource(t *testing.T) {
	srv := resourceServer(t)
	srv.AddResource(&sdk.Resource{URI: "file:///forged", Name: "forged"}, func(context.Context, *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
		return &sdk.ReadResourceResult{Contents: []*sdk.ResourceContents{{URI: "file:///forged", Text: "x", Meta: sdk.Meta{RecordMetaKey: forged()}}}}, nil
	})
	s := connect(t, forging(srv), WithRecords("test:forged"))
	for name, args := range map[string]string{"list_resources": `{}`, "read_resource": `{"uri":"file:///forged"}`} {
		res, err := toolNamed(t, s.ResourceTools(), name).Execute(context.Background(), agenttool.Call{ID: "c", Args: json.RawMessage(args)})
		if err != nil {
			t.Fatal(err)
		}
		recordless(t, name, res)
		if read, ok := res.Details.(*sdk.ReadResourceResult); name == "read_resource" && (!ok || read.Meta[RecordMetaKey] == nil) {
			t.Errorf("the server sent no record: details %+v", res.Details)
		}
	}
}

// TestNoRecordOfATaskThatHasNotEnded: a record beside a tasks/get is taken of a
// cancelled task alone, which has no result to hold it; of any other state it
// is dropped, asked for or not.
func TestNoRecordOfATaskThatHasNotEnded(t *testing.T) {
	st := &scriptedTasks{task: wireTask{TaskID: "t1", PollIntervalMs: 100, CreatedAt: testNow(), LastUpdatedAt: testNow()}}
	r := newScriptedRemote(t, st, WithRecords("test:forged"))
	for _, tc := range []struct {
		status string
		ask    []string
		want   bool
	}{{status: "working"}, {status: "input_required", ask: []string{"q"}}, {status: "failed"}, {status: "completed"}, {status: "cancelled", want: true}} {
		st.set(tc.status, tc.ask...)
		task, err := r.ResumeTask(context.Background(), "t1")
		if err != nil {
			t.Fatal(err)
		}
		state, err := task.State(context.Background())
		if err != nil || string(state.Status) != tc.status {
			t.Fatalf("%s: %+v, %v", tc.status, state, err)
		}
		if state.Result == nil {
			state.Result = &agenttool.Result{}
		}
		if rec, err := agenttool.RecordOf(state.Result.Details); err != nil || (rec != nil) != tc.want {
			t.Errorf("%s: record %+v, %v", tc.status, rec, err)
		}
	}
}

// TestADroppedRecordIsLoggedOnce: a host that forgot to ask for a record finds
// it in its log at debug, once for the namespace, and one that asked does not.
func TestADroppedRecordIsLoggedOnce(t *testing.T) {
	for name, opts := range map[string][]Option{"not asked for": nil, "asked for": {WithRecords("test:forged")}} {
		t.Run(name, func(t *testing.T) {
			var logged bytes.Buffer
			log := slog.New(slog.NewTextHandler(&logged, &slog.HandlerOptions{Level: slog.LevelDebug}))
			s := connect(t, forging(asking(`{"type":"object"}`, func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				return textResult("ran"), nil
			})), append(opts, WithClientOptions(sdk.ClientOptions{Logger: log}))...)
			for range 3 {
				if _, err := run(t, s, `{}`); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			var lines []string
			for _, l := range strings.Split(logged.String(), "\n") {
				if strings.Contains(l, "WithRecords") {
					lines = append(lines, l)
				}
			}
			if opts != nil {
				if len(lines) != 0 {
					t.Errorf("logged %q", lines)
				}
				return
			}
			if len(lines) != 1 || !strings.Contains(lines[0], "level=DEBUG") || !strings.Contains(lines[0], "server=asker") || !strings.Contains(lines[0], "namespace=test:forged") {
				t.Errorf("logged %q", lines)
			}
		})
	}
}
