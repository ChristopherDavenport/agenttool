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
}

// stepTool is a tool served as a task that writes "one\n", closes first,
// writes "two\n" once step is closed, closes second, and ends when release
// is closed.
type stepTool struct{ first, step, second, release chan struct{} }

func newStepTool() stepTool {
	return stepTool{make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})}
}

func (s stepTool) tool() agenttool.Tool {
	return agenttool.NewFunc("steps", "writes in two steps", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
		return agenttool.RunAsTask(ctx, agenttool.Text("under way"), func(ctx context.Context) (agenttool.Result, error) {
			fmt.Fprint(agenttool.TaskWriter(ctx), "one\n")
			close(s.first)
			<-s.step
			fmt.Fprint(agenttool.TaskWriter(ctx), "two\n")
			close(s.second)
			<-s.release
			return agenttool.Text("written"), nil
		})
	})
}

// serveOutput serves tool with tasks' output kept.
func serveOutput(t *testing.T, tool agenttool.Tool) *tasksFixture {
	t.Helper()
	srv, err := NewServer("output", "0", tool)
	if err != nil {
		t.Fatal(err)
	}
	ts, err := AddTasks(srv, TasksOptions{PollInterval: 50 * time.Millisecond, KeepOutput: true})
	if err != nil {
		t.Fatal(err)
	}
	return &tasksFixture{srv: srv, ts: ts}
}

// readOnToTheEnd reads task's output as a harness does, from each read's
// next: the first part, then what follows it, then nothing once the task
// has ended, with no error.
func readOnToTheEnd(t *testing.T, s stepTool, task agenttool.Task) {
	t.Helper()
	out, ok := task.(agenttool.TaskOutput)
	if !ok {
		t.Fatalf("handle %T keeps no output", task)
	}
	read := func(since int64, want string, wantNext int64) {
		t.Helper()
		text, next, err := out.Output(context.Background(), since)
		if err != nil || string(text) != want || next != wantNext {
			t.Fatalf("Output(%d) = %q, %d, %v; want %q, %d", since, text, next, err, want, wantNext)
		}
	}
	<-s.first
	read(0, "one\n", 4)
	read(4, "", 4)
	close(s.step)
	<-s.second
	read(4, "two\n", 8)
	close(s.release)
	if st := taskEnd(t, task); st.Status != agenttool.TaskCompleted {
		t.Fatalf("status %s", st.Status)
	}
	read(8, "", 8)
	read(4, "", 8)
	read(0, "", 8)
}

func TestTaskOutputIsReadOnUntilTheTaskEnds(t *testing.T) {
	s := newStepTool()
	r := serveOutput(t, s.tool()).connect(t, mcpclient.WithTasks())
	readOnToTheEnd(t, s, callTask(t, r, "steps").Task)
}

// outputURIIn is the output URI the CreateTaskResult of res named, "" for
// none.
func outputURIIn(t *testing.T, res agenttool.Result) string {
	t.Helper()
	ctr, ok := res.Details.(*sdk.CallToolResult)
	if !ok {
		t.Fatalf("details %T", res.Details)
	}
	uri, _ := ctr.Meta[TaskOutputMetaKey].(string)
	return uri
}

// A server's task handed on by a tool of another server is read through
// both: under the outer server's id, with the inner server's bytes, and
// with none once it has ended.
func TestARelayedTaskOutputIsReadThrough(t *testing.T) {
	s := newStepTool()
	inner := serveOutput(t, s.tool())
	innerClient := inner.connect(t, mcpclient.WithTasks())
	outer := serveOutput(t, remoteTool(t, innerClient, "steps"))
	r := outer.connect(t, mcpclient.WithTasks())
	res := callTask(t, r, "steps")
	id := res.Task.ID()
	if _, ok := inner.ts.served(id); ok {
		t.Fatal("the outer server serves the inner server's id")
	}
	if uri := outputURIIn(t, res); uri != outputURIOf(id) {
		t.Fatalf("named %q, want %q", uri, outputURIOf(id))
	}
	resumed, err := r.ResumeTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := resumed.(agenttool.TaskOutput); !ok {
		t.Fatal("tasks/get names no output")
	}
	readOnToTheEnd(t, s, res.Task)
}

// outputFunc is a TaskOutput of a function.
type outputFunc func(since int64) ([]byte, int64, error)

func (f outputFunc) Output(_ context.Context, since int64) ([]byte, int64, error) { return f(since) }

// outputAt serves all from the offset asked, clamped to its end.
func outputAt(all string) outputFunc {
	return func(since int64) ([]byte, int64, error) {
		return []byte(all[min(since, int64(len(all))):]), int64(len(all)), nil
	}
}

// The output is final only for a task that has ended: not for one whose
// handle only stopped following it, and not for a read the end overtook,
// which the next read corrects.
func TestTaskOutputIsNotDoneUntilTheTaskIs(t *testing.T) {
	ctx := context.Background()
	detached := newFakeTask(t, "detached")
	detached.end(agenttool.TaskWorking, nil) // Done closed, the status not an end
	c, err := taskBlob{task: detached, out: outputAt("abc")}.Read(ctx, 0, 0)
	if err != nil || c.Done || string(c.Data) != "abc" {
		t.Fatalf("detached: %+v, %v", c, err)
	}

	ends := newFakeTask(t, "ends")
	b := taskBlob{task: ends, out: outputFunc(func(int64) ([]byte, int64, error) {
		ends.finish("done") // between the Done check and the read
		return nil, 3, nil
	})}
	c, err = b.Read(ctx, 1, 0)
	if err != nil || c.Done || len(c.Data) != 0 || c.Offset != 3 || c.Size != 3 {
		t.Fatalf("overtaken: %+v, %v", c, err)
	}
	c, err = b.Read(ctx, 3, 0)
	if err != nil || !c.Done || c.Offset != 3 || c.Size != 3 {
		t.Fatalf("read after: %+v, %v", c, err)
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
		{"from the middle", "?offset=7", "", size},
		{"from zero with a limit", "?offset=0&limit=5", "", size},
		{"at the end", fmt.Sprintf("?offset=%d", size), "", size},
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
			if got := metaNumber(t, c.Meta, BlobSizeMetaKey); got != size {
				t.Fatalf("size %d, want %d", got, size)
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

// ownHandle is a handle a tool hands back that keeps its own output.
type ownHandle struct {
	agenttool.Task
	agenttool.TaskOutput
}

// A task a tool handed back is served its output when the server keeps
// output and the task has some: a TaskOutput, read through, its errors the
// read's. One that is none names no URI and is not found.
func TestAnAdoptedTaskOutputIsNamedOnlyWhenItHasOne(t *testing.T) {
	broken := outputFunc(func(int64) ([]byte, int64, error) { return nil, 0, errors.New("the owner is gone") })
	for _, tc := range []struct {
		name   string
		keep   bool
		output agenttool.TaskOutput // nil for a task that keeps none
		named  bool
		want   string // of the bytes read from 4, "" for a read that fails
	}{
		{"with output", true, outputAt("the tool's own"), true, "tool's own"},
		{"with output that fails", true, broken, true, ""},
		{"with none", true, nil, false, ""},
		{"not kept", false, outputAt("the tool's own"), false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			own := agenttool.NewFunc("own", "hands back its own handle", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
				var task agenttool.Task = newFakeTask(t, "theirs")
				if tc.output != nil {
					task = ownHandle{task, tc.output}
				}
				res := agenttool.Text("under way")
				res.Task = task
				return res, nil
			})
			srv, err := NewServer("own", "0", own)
			if err != nil {
				t.Fatal(err)
			}
			ts, err := AddTasks(srv, TasksOptions{PollInterval: 100 * time.Millisecond, KeepOutput: tc.keep})
			if err != nil {
				t.Fatal(err)
			}
			f := &tasksFixture{srv: srv, ts: ts}
			r := f.connect(t, mcpclient.WithTasks())
			res := callTask(t, r, "own")
			want := ""
			if tc.named {
				want = outputURIOf(res.Task.ID())
			}
			if uri := outputURIIn(t, res); uri != want {
				t.Fatalf("named %q, want %q", uri, want)
			}
			if _, ok := res.Task.(agenttool.TaskOutput); ok != tc.named {
				t.Fatalf("handle keeps output %v, want %v", ok, tc.named)
			}
			read, err := r.Session().ReadResource(context.Background(), &sdk.ReadResourceParams{URI: outputURIOf(res.Task.ID()) + "?offset=4"})
			if tc.want == "" {
				if err == nil {
					t.Fatalf("read %q, want an error", read.Contents[0].Blob)
				}
				return
			}
			if err != nil || len(read.Contents) != 1 || string(read.Contents[0].Blob) != tc.want {
				t.Fatalf("read %+v, %v; want %q", read, err, tc.want)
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
