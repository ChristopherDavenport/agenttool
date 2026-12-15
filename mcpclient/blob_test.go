package mcpclient

import (
	"context"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// These tests are against a plain go-sdk server, not mcpserver: it would
// cycle back to this module. The server serves one hand-written template,
// whatever the query asks, with exactly the contents each case gives, so
// a case states what the server says. They use only this module and the
// root's TaskOutput, which the released root has too, so they run in the
// extracted build as well.

const handBlobURI = "hand://blob"

// handServer serves handBlobURI{?offset,limit} as contents.
func handServer(contents ...*sdk.ResourceContents) *sdk.Server {
	if contents == nil {
		// The SDK answers a nil Contents as a nil result, not as none.
		contents = []*sdk.ResourceContents{}
	}
	server := sdk.NewServer(&sdk.Implementation{Name: "hand", Version: "1"}, nil)
	server.AddResourceTemplate(&sdk.ResourceTemplate{URITemplate: handBlobURI + "{?offset,limit}", Name: "blob", MIMEType: "text/plain"},
		func(context.Context, *sdk.ReadResourceRequest) (*sdk.ReadResourceResult, error) {
			return &sdk.ReadResourceResult{Contents: contents}, nil
		})
	return server
}

// blob is one content of the hand-written blob, with the _meta given.
func blob(data string, meta sdk.Meta) *sdk.ResourceContents {
	return &sdk.ResourceContents{URI: handBlobURI, MIMEType: "text/plain", Blob: []byte(data), Meta: meta}
}

func offsetMeta(v any) sdk.Meta { return sdk.Meta{blobOffsetMetaKey: v} }

func TestReadBlobRefusesABadOffset(t *testing.T) {
	cases := []struct {
		name     string
		contents []*sdk.ResourceContents
		want     string
	}{
		{"missing offset meta", []*sdk.ResourceContents{blob("abc", nil)}, "states no offset"},
		{"offset -1", []*sdk.ResourceContents{blob("abc", offsetMeta(-1.0))}, "offset -1 "},
		{"offset 2.5", []*sdk.ResourceContents{blob("abc", offsetMeta(2.5))}, "offset 2.5 "},
		{"offset 1e300", []*sdk.ResourceContents{blob("abc", offsetMeta(1e300))}, "offset 1e+300 "},
		{"offset past 2^53", []*sdk.ResourceContents{blob("abc", offsetMeta(float64(1<<53+2)))}, "offset 9.007199254740994e+15 "},
		{"offset not a number", []*sdk.ResourceContents{blob("abc", offsetMeta("3"))}, "offset 3 is not a number"},
		{"zero contents", nil, "got 0 contents"},
		{"two contents", []*sdk.ResourceContents{blob("abc", offsetMeta(0.0)), blob("def", offsetMeta(3.0))}, "got 2 contents"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := connect(t, handServer(tc.contents...))
			_, _, err := readBlob(context.Background(), r.Session(), handBlobURI, 0)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("readBlob: %v; want an error containing %q", err, tc.want)
			}
		})
	}
}

func TestReadBlobTakesAWholeOffset(t *testing.T) {
	for _, off := range []float64{0, 7, 1 << 53} {
		r := connect(t, handServer(blob("abc", offsetMeta(off))))
		data, at, err := readBlob(context.Background(), r.Session(), handBlobURI, 0)
		if err != nil || string(data) != "abc" || at != int64(off) {
			t.Fatalf("offset %v: got %q at %d, %v", off, data, at, err)
		}
	}
}

// A handle on a task whose server keeps output reads the resource: its
// offset is the one the server states, and a bad one is an error that
// names the value.
func TestTaskOutputReadsTheStatedOffset(t *testing.T) {
	r := connect(t, handServer(blob("def", offsetMeta(3.0))))
	task := r.newRemoteTask(wireTask{TaskID: "t1", Status: string(agenttool.TaskWorking)}, sdk.Meta{TaskOutputMetaKey: handBlobURI})
	out, ok := task.(agenttool.TaskOutput)
	if !ok {
		t.Fatalf("handle %T is not a TaskOutput", task)
	}
	text, next, err := out.Output(context.Background(), 0)
	if err != nil || string(text) != "def" || next != 6 {
		t.Fatalf("Output: %q, %d, %v; want \"def\", 6", text, next, err)
	}
}

func TestTaskOutputRefusesABadOffset(t *testing.T) {
	r := connect(t, handServer(blob("abc", offsetMeta(-1.0))))
	task := r.newRemoteTask(wireTask{TaskID: "t1", Status: string(agenttool.TaskWorking)}, sdk.Meta{TaskOutputMetaKey: handBlobURI})
	_, _, err := task.(agenttool.TaskOutput).Output(context.Background(), 0)
	if err == nil || !strings.Contains(err.Error(), "offset -1 ") {
		t.Fatalf("Output: %v; want an error naming offset -1", err)
	}
}

// A task whose result names no output is not a TaskOutput: a server that
// keeps no output says nothing under the key.
func TestTaskWithoutAnOutputKeyIsNotOutput(t *testing.T) {
	r := connect(t, handServer(blob("abc", offsetMeta(0.0))))
	for _, meta := range []sdk.Meta{nil, {ImmediateResponseMetaKey: "under way"}} {
		task := r.newRemoteTask(wireTask{TaskID: "t2", Status: string(agenttool.TaskWorking)}, meta)
		if _, ok := task.(agenttool.TaskOutput); ok {
			t.Fatalf("meta %v: handle %T is a TaskOutput", meta, task)
		}
	}
}
