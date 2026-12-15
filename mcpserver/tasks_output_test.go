package mcpserver

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
)

// writtenText is what the output tool's task writes before it waits.
const writtenText = "hello, world"

// outputTool is a tool served as a task that writes writtenText to its
// output, closes written, and ends when release is closed.
func outputTool(written, release chan struct{}) agenttool.Tool {
	return agenttool.NewFunc("writes", "writes its output and waits", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		return agenttool.RunAsTask(ctx, agenttool.Text("under way"), func(ctx context.Context) (agenttool.Result, error) {
			fmt.Fprint(agenttool.TaskWriter(ctx), writtenText)
			close(written)
			select {
			case <-release:
				return agenttool.Text("written"), nil
			case <-ctx.Done():
				return agenttool.Result{}, ctx.Err()
			}
		})
	})
}

// newOutputFixture serves outputTool as a task, keeping its output when
// keep is set.
func newOutputFixture(t *testing.T, keep bool) (*tasksFixture, chan struct{}) {
	t.Helper()
	written, release := make(chan struct{}), make(chan struct{})
	srv, err := NewServer("output", "0", outputTool(written, release))
	if err != nil {
		t.Fatal(err)
	}
	ts, err := AddTasks(srv, TasksOptions{PollInterval: 100 * time.Millisecond, KeepOutput: keep})
	if err != nil {
		t.Fatal(err)
	}
	return &tasksFixture{srv: srv, ts: ts, release: release}, written
}

// outputURIOf is the URI a task's output is read at, without its query.
func outputURIOf(id string) string { return "agenttool://tasks/" + id + "/output" }

// readOutputResource reads the output resource at uri, which carries its
// query, and returns its one content.
func readOutputResource(t *testing.T, r *mcpclient.Remote, uri string) *sdk.ResourceContents {
	t.Helper()
	res, err := r.Session().ReadResource(context.Background(), &sdk.ReadResourceParams{URI: uri})
	if err != nil {
		t.Fatalf("read %s: %v", uri, err)
	}
	if len(res.Contents) != 1 {
		t.Fatalf("read %s: %d contents", uri, len(res.Contents))
	}
	return res.Contents[0]
}

func TestTaskOutputReadsFromAnOffset(t *testing.T) {
	f, written := newOutputFixture(t, true)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "writes")
	<-written
	out, ok := res.Task.(agenttool.TaskOutput)
	if !ok {
		t.Fatalf("handle %T keeps no output", res.Task)
	}
	cases := []struct {
		name   string
		offset int64
		want   string
	}{
		{"from zero", 0, writtenText},
		{"from the middle", 7, "world"},
		{"at the end", int64(len(writtenText)), ""},
		{"past the end", 99, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text, next, err := out.Output(context.Background(), tc.offset)
			if err != nil {
				t.Fatal(err)
			}
			if string(text) != tc.want || next != int64(len(writtenText)) {
				t.Fatalf("Output(%d) = %q, %d; want %q, %d", tc.offset, text, next, tc.want, len(writtenText))
			}
		})
	}
	close(f.release)
	if st := taskEnd(t, res.Task); st.Status != agenttool.TaskCompleted {
		t.Fatalf("status %s", st.Status)
	}
	// The output is still there once the task has ended.
	text, next, err := out.Output(context.Background(), 7)
	if err != nil || string(text) != "world" || next != int64(len(writtenText)) {
		t.Fatalf("after the end: %q, %d, %v", text, next, err)
	}
}

func TestTaskOutputResourceLimitsAndSaysDone(t *testing.T) {
	f, written := newOutputFixture(t, true)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "writes")
	<-written
	uri := outputURIOf(res.Task.ID())
	size := int64(len(writtenText))
	running := []struct {
		name   string
		query  string
		want   string
		offset int64
	}{
		{"limit from an offset", "?offset=2&limit=4", "llo,", 2},
		{"no limit from zero", "?offset=0", writtenText, 0},
		{"no offset is zero", "", writtenText, 0},
	}
	for _, tc := range running {
		t.Run("running/"+tc.name, func(t *testing.T) {
			c := readOutputResource(t, r, uri+tc.query)
			if string(c.Blob) != tc.want {
				t.Fatalf("bytes %q, want %q", c.Blob, tc.want)
			}
			if got := metaNumber(t, c.Meta, BlobOffsetMetaKey); got != tc.offset {
				t.Fatalf("offset %d, want %d", got, tc.offset)
			}
			if got := metaNumber(t, c.Meta, BlobSizeMetaKey); got != size {
				t.Fatalf("size %d, want %d", got, size)
			}
			if done, _ := c.Meta[BlobDoneMetaKey].(bool); done {
				t.Fatal("done while the task still runs")
			}
		})
	}
	close(f.release)
	taskEnd(t, res.Task)
	ended := []struct {
		name   string
		query  string
		want   string
		offset int64
	}{
		{"the rest from the middle", "?offset=7", "world", 7},
		{"a limit once ended", "?offset=0&limit=5", "hello", 0},
	}
	for _, tc := range ended {
		t.Run("ended/"+tc.name, func(t *testing.T) {
			c := readOutputResource(t, r, uri+tc.query)
			if string(c.Blob) != tc.want {
				t.Fatalf("bytes %q, want %q", c.Blob, tc.want)
			}
			if got := metaNumber(t, c.Meta, BlobOffsetMetaKey); got != tc.offset {
				t.Fatalf("offset %d, want %d", got, tc.offset)
			}
			if done, _ := c.Meta[BlobDoneMetaKey].(bool); !done {
				t.Fatal("not done once the task ended")
			}
		})
	}
}

func TestTaskOutputOnlyWhenKept(t *testing.T) {
	for _, keep := range []bool{true, false} {
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			f, written := newOutputFixture(t, keep)
			r := f.connect(t, mcpclient.WithTasks())
			res := callTask(t, r, "writes")
			<-written
			_, isOutput := res.Task.(agenttool.TaskOutput)
			if isOutput != keep {
				t.Fatalf("handle keeps output %v, want %v", isOutput, keep)
			}
			resumed, err := r.ResumeTask(context.Background(), res.Task.ID())
			if err != nil {
				t.Fatal(err)
			}
			if _, ok := resumed.(agenttool.TaskOutput); ok != keep {
				t.Fatalf("resumed handle keeps output %v, want %v", ok, keep)
			}
			templates, err := r.Session().ListResourceTemplates(context.Background(), &sdk.ListResourceTemplatesParams{})
			if err != nil {
				t.Fatal(err)
			}
			listed := false
			for _, tmpl := range templates.ResourceTemplates {
				listed = listed || tmpl.URITemplate == TaskOutputURITemplate
			}
			if listed != keep {
				t.Fatalf("output template listed %v, want %v", listed, keep)
			}
			_, err = r.Session().ReadResource(context.Background(), &sdk.ReadResourceParams{URI: outputURIOf(res.Task.ID()) + "?offset=0"})
			if keep != (err == nil) {
				t.Fatalf("read of output: err %v, keep %v", err, keep)
			}
			close(f.release)
			taskEnd(t, res.Task)
		})
	}
}

func TestTaskOutputUnknownTaskErrors(t *testing.T) {
	f, _ := newOutputFixture(t, true)
	r := f.connect(t, mcpclient.WithTasks())
	for _, uri := range []string{
		"agenttool://tasks/0123456789abcdef/output?offset=0",
		"agenttool://tasks/a/b/output?offset=0",
	} {
		_, err := r.Session().ReadResource(context.Background(), &sdk.ReadResourceParams{URI: uri})
		var je *jsonrpc.Error
		if !errors.As(err, &je) || je.Code != codeResourceNotFound {
			t.Fatalf("read %s: %v, want resource not found", uri, err)
		}
	}
}

// ownHandle is a handle a tool hands back as its own task: a TaskOutput
// the server did not start, so it serves no output.
type ownHandle struct{ agenttool.Task }

func (ownHandle) Output(context.Context, int64) ([]byte, int64, error) {
	return []byte("the tool's own"), 14, nil
}

// A tool's own TaskOutput is not named as served output, under either
// KeepOutput: the client takes the handle for a plain task, as the server
// serves none of it.
func TestAnOwnHandleIsNotNamedAsServedOutput(t *testing.T) {
	for _, keep := range []bool{true, false} {
		t.Run(fmt.Sprintf("keep=%v", keep), func(t *testing.T) {
			own := agenttool.NewFunc("own", "hands back its own handle", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
				task, err := (&agenttool.LocalTasks{}).Start(context.Background(), func(context.Context) (agenttool.Result, error) {
					return agenttool.Text("done"), nil
				})
				if err != nil {
					return agenttool.Result{}, err
				}
				res := agenttool.Text("under way")
				res.Task = ownHandle{task}
				return res, nil
			})
			srv, err := NewServer("own", "0", own)
			if err != nil {
				t.Fatal(err)
			}
			ts, err := AddTasks(srv, TasksOptions{PollInterval: 100 * time.Millisecond, KeepOutput: keep})
			if err != nil {
				t.Fatal(err)
			}
			f := &tasksFixture{srv: srv, ts: ts}
			r := f.connect(t, mcpclient.WithTasks())
			res := callTask(t, r, "own")
			if _, ok := res.Task.(agenttool.TaskOutput); ok {
				t.Fatal("the client takes the tool's own handle for served output")
			}
		})
	}
}

func TestTaskOutputOnAResumedHandle(t *testing.T) {
	f, written := newOutputFixture(t, true)
	r := f.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "writes")
	<-written
	resumed, err := r.ResumeTask(context.Background(), res.Task.ID())
	if err != nil {
		t.Fatal(err)
	}
	out, ok := resumed.(agenttool.TaskOutput)
	if !ok {
		t.Fatalf("resumed handle %T keeps no output", resumed)
	}
	text, next, err := out.Output(context.Background(), 0)
	if err != nil || string(text) != writtenText || next != int64(len(writtenText)) {
		t.Fatalf("resumed output %q, %d, %v", text, next, err)
	}
	close(f.release)
	taskEnd(t, res.Task)
}
