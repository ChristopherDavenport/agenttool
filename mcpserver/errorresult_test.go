package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

const exitThree = "out\n[exit 3]"

func errorResultTools() []agenttool.Tool {
	immediate := agenttool.Text("under way")
	return []agenttool.Tool{
		agenttool.NewFunc("flagged", "an error result", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
			return agenttool.Result{Output: agenttool.Text(exitThree).Output, IsError: true}, nil
		}),
		agenttool.NewFunc("goerr", "a Go error", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
			return agenttool.Result{}, errors.New("disk on fire")
		}),
		agenttool.NewFunc("flaggedtask", "an error result as a task", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
			return agenttool.RunAsTask(ctx, immediate, func(context.Context) (agenttool.Result, error) {
				return agenttool.Result{Output: agenttool.Text(exitThree).Output, IsError: true}, nil
			})
		}),
	}
}

func execute(t *testing.T, ctx context.Context, r *mcpclient.Remote, name string) (agenttool.Result, error) {
	t.Helper()
	return remoteTool(t, r, name).Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(`{}`)})
}

// TestErrorResultCrossesAsAResult: a result a tool returns flagged
// IsError with no Go error comes back through MCP with the same output,
// IsError and no error.
func TestErrorResultCrossesAsAResult(t *testing.T) {
	srv, err := NewServer("errs", "0", errorResultTools()...)
	if err != nil {
		t.Fatal(err)
	}
	r := roundTrip(t, srv)
	res, err := execute(t, context.Background(), r, "flagged")
	if err != nil {
		t.Fatalf("err = %v, want none", err)
	}
	if !res.IsError || res.Output.Text != exitThree {
		t.Errorf("result = %+v, want %q with IsError", res, exitThree)
	}
	sdkRes, ok := res.Details.(*sdk.CallToolResult)
	if !ok || !sdkRes.IsError || sdkRes.Meta[ErrorResultMetaKey] != true {
		t.Errorf("details = %#v, want the SDK result marked %s", res.Details, ErrorResultMetaKey)
	}
}

// TestGoErrorStillCrossesAsAnError: a tool's Go error is served without
// the mark and comes back as an error with its message, as before.
func TestGoErrorStillCrossesAsAnError(t *testing.T) {
	srv, err := NewServer("errs", "0", errorResultTools()...)
	if err != nil {
		t.Fatal(err)
	}
	r := roundTrip(t, srv)
	res, err := execute(t, context.Background(), r, "goerr")
	if err == nil || err.Error() != "disk on fire" {
		t.Fatalf("err = %v, want disk on fire", err)
	}
	if !res.IsError {
		t.Errorf("result %+v, want IsError", res)
	}
	if sdkRes, ok := res.Details.(*sdk.CallToolResult); !ok || sdkRes.Meta[ErrorResultMetaKey] != nil {
		t.Errorf("details = %#v, want an unmarked SDK result", res.Details)
	}
}

// TestUnmarkedIsErrorFromAForeignServerIsAnError: an isError result
// without the mark is an error whatever else it holds.
func TestUnmarkedIsErrorFromAForeignServerIsAnError(t *testing.T) {
	res := &sdk.CallToolResult{IsError: true, Content: []sdk.Content{&sdk.TextContent{Text: exitThree}}}
	r, err := mcpclient.ResultOf(res)
	if err == nil || err.Error() != exitThree || !r.IsError || r.Output.Text != "" {
		t.Errorf("unmarked = %+v, %v; want an error with the text", r, err)
	}
	// A mark on a result that is not isError, or not true, changes nothing.
	for name, c := range map[string]*sdk.CallToolResult{
		"false":    {IsError: true, Meta: sdk.Meta{ErrorResultMetaKey: false}, Content: res.Content},
		"string":   {IsError: true, Meta: sdk.Meta{ErrorResultMetaKey: "true"}, Content: res.Content},
		"no error": {Meta: sdk.Meta{ErrorResultMetaKey: true}, Content: res.Content},
	} {
		r, err := mcpclient.ResultOf(c)
		if name == "no error" {
			if err != nil || r.IsError || r.Output.Text != exitThree {
				t.Errorf("%s = %+v, %v; want a plain result", name, r, err)
			}
			continue
		}
		if err == nil || err.Error() != exitThree {
			t.Errorf("%s = %+v, %v; want an error", name, r, err)
		}
	}
}

// TestErrorResultOfATaskCrossesAsAResult: a task whose work returns an
// error result completes with that result, IsError set and no error,
// whether the caller holds the task or waits for it.
func TestErrorResultOfATaskCrossesAsAResult(t *testing.T) {
	srv, err := NewServer("errs", "0", errorResultTools()...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := AddTasks(srv, TasksOptions{PollInterval: 50 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	f := &tasksFixture{srv: srv}
	r := f.connect(t, mcpclient.WithTasks())

	held, err := execute(t, harnessCtx(), r, "flaggedtask")
	if err != nil || held.Task == nil {
		t.Fatalf("held = %+v, %v; want a task", held, err)
	}
	st := taskEnd(t, held.Task)
	if st.Status != agenttool.TaskCompleted || st.Err != nil || st.Result == nil || !st.Result.IsError || st.Result.Output.Text != exitThree {
		t.Errorf("task end %+v, want completed with the error result and no error", st)
	}

	waited, err := execute(t, context.Background(), r, "flaggedtask")
	if err != nil || !waited.IsError || waited.Output.Text != exitThree {
		t.Errorf("waited = %+v, %v; want the error result", waited, err)
	}
}
