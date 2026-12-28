package mcpserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpclient"
	"github.com/ChristopherDavenport/openresponses"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

type textArgs struct {
	Text string `json:"text" desc:"Text to transform"`
}

type stats struct {
	Length int  `json:"length"`
	Upper  bool `json:"upper"`
}

var fixtures = []agenttool.Tool{
	agenttool.New("upper", "uppercase text", func(_ context.Context, a textArgs) (string, error) { return strings.ToUpper(a.Text), nil }),
	agenttool.New("stats", "describe text", func(_ context.Context, a textArgs) (stats, error) {
		return stats{Length: len(a.Text), Upper: strings.ToUpper(a.Text) == a.Text}, nil
	}, agenttool.WithStrict()),
	agenttool.New("picture", "an image", func(context.Context, agenttool.NoArgs) (openresponses.Contents, error) {
		return openresponses.Contents{
			&openresponses.Text{Text: "caption"},
			&openresponses.InputImage{ImageURL: "data:image/png;base64,AQID"},
			&openresponses.InputFile{Filename: "notes.bin", FileData: "CQ=="},
		}, nil
	}),
	agenttool.New("fails", "always fails", func(context.Context, textArgs) (string, error) { return "", errors.New("disk on fire") }),
	agenttool.New("progress", "reports progress", func(ctx context.Context, _ agenttool.NoArgs) (string, error) {
		r := agenttool.Text("half way")
		r.Details = agenttool.ProgressInfo{Progress: 1, Total: 2}
		agenttool.Progress(ctx, r)
		agenttool.Progress(ctx, agenttool.Text("nearly"))
		return "done", nil
	}),
	agenttool.NewFunc("bare", "no schema", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("bare"), nil }),
}

// newServer builds a server from tools and fails the test on a bad
// schema.
func newServer(t *testing.T, name string, tools ...agenttool.Tool) *sdk.Server {
	t.Helper()
	s, err := NewServer(name, "1", tools...)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// roundTrip serves the fixtures over mcpserver and consumes them with
// mcpclient over in-memory transports.
func roundTrip(t *testing.T, server *sdk.Server, opts ...mcpclient.Option) *mcpclient.Remote {
	t.Helper()
	ct, st := sdk.NewInMemoryTransports()
	ctx := context.Background()
	if _, err := server.Connect(ctx, st, nil); err != nil {
		t.Fatal(err)
	}
	s, err := mcpclient.Connect(ctx, ct, opts...)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func normalise(t *testing.T, raw json.RawMessage) string {
	t.Helper()
	var v any
	if err := json.Unmarshal(raw, &v); err != nil {
		t.Fatalf("bad JSON %s: %v", raw, err)
	}
	out, _ := json.Marshal(v)
	return string(out)
}

func TestRoundTripDefinitions(t *testing.T) {
	s := roundTrip(t, newServer(t, "fixtures", fixtures...))
	got := agenttool.Set(s.Tools())
	if len(got) != len(fixtures) {
		t.Fatalf("got %d tools, want %d", len(got), len(fixtures))
	}
	for _, local := range fixtures {
		t.Run(local.Name(), func(t *testing.T) {
			rt, ok := got.Lookup(local.Name())
			if !ok {
				t.Fatal("missing")
			}
			if rt.Description() != local.Description() {
				t.Errorf("description = %q, want %q", rt.Description(), local.Description())
			}
			want := local.Parameters()
			if len(want) == 0 {
				want = emptySchema
			}
			if normalise(t, rt.Parameters()) != normalise(t, want) {
				t.Errorf("schema = %s, want %s", rt.Parameters(), want)
			}
			if agenttool.IsStrict(rt) {
				t.Error("strict never survives the wire")
			}
		})
	}
}

func TestRoundTripExecute(t *testing.T) {
	s := roundTrip(t, newServer(t, "fixtures", fixtures...))
	set := agenttool.Set(s.Tools())
	ctx := context.Background()
	cases := []struct {
		name     string
		tool     string
		args     string
		wantText string
		wantErr  string
		check    func(*testing.T, agenttool.Result)
	}{
		{name: "string", tool: "upper", args: `{"text":"abc"}`, wantText: "ABC"},
		{name: "struct as JSON", tool: "stats", args: `{"text":"ABC"}`, wantText: `{"length":3,"upper":true}`},
		{name: "no schema", tool: "bare", args: `{}`, wantText: "bare"},
		{name: "error", tool: "fails", args: `{"text":"x"}`, wantErr: "disk on fire"},
		{name: "bad arguments are a tool error", tool: "upper", args: `{"text":5}`, wantErr: "invalid arguments"},
		{name: "image and file", tool: "picture", args: `{}`, check: func(t *testing.T, r agenttool.Result) {
			if len(r.Output.Parts) != 3 {
				t.Fatalf("parts = %+v", r.Output.Parts)
			}
			// The tool built a text part; it comes back as input_text,
			// the text part a function call output takes.
			if p, ok := r.Output.Parts[0].(*openresponses.InputText); !ok || p.Text != "caption" {
				t.Errorf("part 0 = %+v", r.Output.Parts[0])
			}
			if p, ok := r.Output.Parts[1].(*openresponses.InputImage); !ok || p.ImageURL != "data:image/png;base64,AQID" {
				t.Errorf("part 1 = %+v", r.Output.Parts[1])
			}
			if p, ok := r.Output.Parts[2].(*openresponses.InputFile); !ok || p.FileData != "CQ==" || p.Filename != "file:///notes.bin" {
				t.Errorf("part 2 = %+v", r.Output.Parts[2])
			}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rt, ok := set.Lookup(tc.tool)
			if !ok {
				t.Fatal("missing tool")
			}
			res, err := rt.Execute(ctx, agenttool.Call{ID: "c", Args: json.RawMessage(tc.args)})
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if tc.check != nil {
				tc.check(t, res)
				return
			}
			if res.Output.Text != tc.wantText {
				t.Errorf("text = %q, want %q", res.Output.Text, tc.wantText)
			}
		})
	}
}

func TestRoundTripProgress(t *testing.T) {
	s := roundTrip(t, newServer(t, "fixtures", fixtures...))
	rt, _ := agenttool.Set(s.Tools()).Lookup("progress")
	var mu sync.Mutex
	var got []agenttool.ProgressInfo
	res, err := rt.Execute(context.Background(), agenttool.Call{Args: json.RawMessage(`{}`), OnUpdate: func(r agenttool.Result) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.Details.(agenttool.ProgressInfo))
	}})
	if err != nil || res.Output.Text != "done" {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	// Notifications are dispatched asynchronously by the SDK and may land
	// after the result.
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("updates = %+v", got)
		}
		time.Sleep(2 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if got[0] != (agenttool.ProgressInfo{Progress: 1, Total: 2, Message: "half way"}) {
		t.Errorf("first update = %+v", got[0])
	}
	if got[1].Message != "nearly" || got[1].Progress != 2 {
		t.Errorf("second update = %+v", got[1])
	}
}

// TestProxiedProgress takes the second hop the README promises: a
// remote server's tool is consumed by mcpclient, served again by this
// package, and consumed once more. The numbers the origin reported must
// arrive intact rather than being replaced by the serving side's own
// counter.
func TestProxiedProgress(t *testing.T) {
	origin := sdk.NewServer(&sdk.Implementation{Name: "origin", Version: "1"}, nil)
	origin.AddTool(&sdk.Tool{Name: "count", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			if token := req.Params.GetProgressToken(); token != nil {
				for _, p := range []sdk.ProgressNotificationParams{
					{Progress: 10, Total: 40, Message: "a quarter"},
					{Progress: 40, Total: 40, Message: "all"},
				} {
					p.ProgressToken = token
					if err := req.Session.NotifyProgress(ctx, &p); err != nil {
						return nil, err
					}
				}
			}
			return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: "counted"}}}, nil
		})
	first := roundTrip(t, origin, mcpclient.WithPrefix("origin"))
	proxy := newServer(t, "proxy", first.Tools()...)
	second := roundTrip(t, proxy)

	rt, ok := agenttool.Set(second.Tools()).Lookup("origin__count")
	if !ok {
		t.Fatalf("proxied tool missing from %v", second.Tools())
	}
	var mu sync.Mutex
	var got []agenttool.ProgressInfo
	res, err := rt.Execute(context.Background(), agenttool.Call{Args: json.RawMessage(`{}`), OnUpdate: func(r agenttool.Result) {
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.Details.(agenttool.ProgressInfo))
	}})
	if err != nil || res.Output.Text != "counted" {
		t.Fatalf("res = %+v err = %v", res, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("updates = %+v", got)
		}
		time.Sleep(2 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	want := []agenttool.ProgressInfo{
		{Progress: 10, Total: 40, Message: "a quarter"},
		{Progress: 40, Total: 40, Message: "all"},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("update %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestContentOf(t *testing.T) {
	cases := []struct {
		name string
		out  openresponses.FunctionCallOutputData
		want string
	}{
		{"text", openresponses.FunctionCallOutputData{Text: "hi"}, `[{"type":"text","text":"hi"}]`},
		{"empty text", openresponses.FunctionCallOutputData{}, `[{"type":"text","text":""}]`},
		{"textual parts", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputText{Text: "a"}, &openresponses.OutputText{Text: "b"}}},
			`[{"type":"text","text":"a"},{"type":"text","text":"b"}]`},
		{"image url becomes a link", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputImage{ImageURL: "https://x/y.png"}}},
			`[{"type":"resource_link","uri":"https://x/y.png","name":"image"}]`},
		{"data url without mime", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputImage{ImageURL: "data:;base64,AQ=="}}},
			`[{"type":"image","mimeType":"application/octet-stream","data":"AQ=="}]`},
		{"file url", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{Filename: "n", FileURL: "https://x/n"}}},
			`[{"type":"resource_link","uri":"https://x/n","name":"n"}]`},
		{"file name only", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{Filename: "n"}}},
			`[{"type":"text","text":"n"}]`},
		{"bad base64 falls back to text", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{FileData: "!!"}}},
			`[{"type":"text","text":"!!"}]`},
		{"audio data url is audio", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{Filename: "audio.wav", FileData: "data:audio/wav;base64,AQ=="}}},
			`[{"type":"audio","mimeType":"audio/wav","data":"AQ=="}]`},
		{"a file named audio.wav is not audio", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{Filename: "audio.wav", FileData: "AQ=="}}},
			`[{"type":"resource","resource":{"uri":"file:///audio.wav","blob":"AQ=="}}]`},
		{"typed data url keeps its type and URI", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{Filename: "db://report", FileData: "data:application/pdf;base64,AQ=="}}},
			`[{"type":"resource","resource":{"uri":"db://report","mimeType":"application/pdf","blob":"AQ=="}}]`},
		{"bare base64 typed by extension", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{Filename: "/tmp/Report.PDF", FileData: "AQ=="}}},
			`[{"type":"resource","resource":{"uri":"file:///tmp/Report.PDF","mimeType":"application/pdf","blob":"AQ=="}}]`},
		{"file url wins as the URI", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{Filename: "n.bin", FileURL: "https://x/n", FileData: "AQ=="}}},
			`[{"type":"resource","resource":{"uri":"https://x/n","blob":"AQ=="}}]`},
		{"a drive letter is not a scheme", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.InputFile{Filename: "C:notes.bin", FileData: "AQ=="}}},
			`[{"type":"resource","resource":{"uri":"file:///C:notes.bin","blob":"AQ=="}}]`},
		{"unknown part as JSON", openresponses.FunctionCallOutputData{Parts: openresponses.Contents{&openresponses.Refusal{Refusal: "no"}}},
			`[{"type":"text","text":"{\"type\":\"refusal\",\"refusal\":\"no\"}"}]`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := json.Marshal(ContentOf(tc.out))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != tc.want {
				t.Errorf("content = %s\n want %s", got, tc.want)
			}
		})
	}
}

// TestProxiedContent: content mcpclient consumed and this package
// serves again is the content the origin sent, audio as audio and a
// resource under its own URI and type, which is what a proxy such as an
// executor relies on (#97).
func TestProxiedContent(t *testing.T) {
	sent := []sdk.Content{
		&sdk.AudioContent{MIMEType: "audio/wav", Data: []byte{1, 2}},
		&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "db://report", MIMEType: "application/pdf", Blob: []byte{3}}},
		&sdk.EmbeddedResource{Resource: &sdk.ResourceContents{URI: "file:///notes.bin", Blob: []byte{4}}},
		&sdk.ImageContent{MIMEType: "image/png", Data: []byte{5}},
	}
	res, err := mcpclient.ResultOf(&sdk.CallToolResult{Content: sent})
	if err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(ContentOf(res.Output))
	if err != nil {
		t.Fatal(err)
	}
	want, err := json.Marshal(sent)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != string(want) {
		t.Errorf("served back = %s\n       sent = %s", got, want)
	}
}

func TestParseDataURL(t *testing.T) {
	cases := []struct {
		url  string
		mime string
		ok   bool
	}{
		{"data:image/png;base64,AQID", "image/png", true},
		{"data:;base64,AQID", "application/octet-stream", true},
		{"data:text/plain,hello", "", false},
		{"data:image/png;base64,***", "", false},
		{"https://example.com/a.png", "", false},
		{"data:nocomma", "", false},
	}
	for _, tc := range cases {
		mime, _, ok := parseDataURL(tc.url)
		if ok != tc.ok || mime != tc.mime {
			t.Errorf("parseDataURL(%q) = %q, %v; want %q, %v", tc.url, mime, ok, tc.mime, tc.ok)
		}
	}
}

// TestRoundTripAnnotations: a tool's hints survive being served and
// consumed again, and a tool that carries none serves none, so nothing
// downstream reads a default the tool never claimed.
func TestRoundTripAnnotations(t *testing.T) {
	cases := []struct {
		name string
		want agenttool.Annotations
	}{
		{name: "none"},
		{name: "read-only", want: agenttool.Annotations{Title: "Search issues", ReadOnly: true}},
		{name: "destructive", want: agenttool.Annotations{Destructive: true, OpenWorld: true}},
		{name: "idempotent write", want: agenttool.Annotations{Idempotent: true}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := []agenttool.Option{}
			if tc.want != (agenttool.Annotations{}) {
				opts = append(opts, agenttool.WithAnnotations(tc.want))
			}
			local := agenttool.New("hinted", "a tool with hints",
				func(context.Context, agenttool.NoArgs) (string, error) { return "ok", nil }, opts...)
			if def := Definition(local); (def.Annotations != nil) != (tc.want != agenttool.Annotations{}) {
				t.Errorf("definition annotations = %+v", def.Annotations)
			}
			s := roundTrip(t, newServer(t, "hints", local))
			back, ok := agenttool.Set(s.Tools()).Lookup("hinted")
			if !ok {
				t.Fatal("tool missing")
			}
			if got := agenttool.AnnotationsOf(back); got != tc.want {
				t.Errorf("annotations = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// TestSessionPerClient is the two-editor-windows case: one server, one
// Tool value, two clients, and a tool that keeps a working directory
// per client rather than one for the process.
func TestSessionPerClient(t *testing.T) {
	var mu sync.Mutex
	cwd := map[*sdk.ServerSession]string{}
	chdir := agenttool.New("cd", "change directory", func(ctx context.Context, a textArgs) (string, error) {
		session, ok := SessionFrom(ctx)
		if !ok {
			return "", errors.New("no session on the call")
		}
		mu.Lock()
		defer mu.Unlock()
		if a.Text != "" {
			cwd[session] = a.Text
		}
		return cwd[session] + " id=" + SessionID(ctx), nil
	})
	server := newServer(t, "shells", chdir)
	first, second := roundTrip(t, server), roundTrip(t, server)

	call := func(s *mcpclient.Remote, dir string) string {
		t.Helper()
		tl, ok := agenttool.Set(s.Tools()).Lookup("cd")
		if !ok {
			t.Fatal("cd missing")
		}
		args, _ := json.Marshal(textArgs{Text: dir})
		res, err := tl.Execute(context.Background(), agenttool.Call{ID: "c", Args: args})
		if err != nil {
			t.Fatal(err)
		}
		return res.Output.Text
	}
	if got := call(first, "/work/a"); got != "/work/a id=" {
		t.Errorf("first window = %q", got)
	}
	if got := call(second, "/work/b"); got != "/work/b id=" {
		t.Errorf("second window = %q", got)
	}
	// The second window's cd did not move the first window's shell.
	if got := call(first, ""); got != "/work/a id=" {
		t.Errorf("first window after the second moved = %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(cwd) != 2 {
		t.Errorf("sessions = %d, want one per client", len(cwd))
	}
}

// TestSessionOutsideACall: a tool run directly sees no session, rather
// than one it would have to guess at.
func TestSessionOutsideACall(t *testing.T) {
	if _, ok := SessionFrom(context.Background()); ok {
		t.Error("a session outside an MCP call")
	}
	if id := SessionID(context.Background()); id != "" {
		t.Errorf("session id = %q", id)
	}
	if _, ok := SessionFrom(ContextWithSession(context.Background(), nil)); ok {
		t.Error("a nil session reported as present")
	}
}

// TestEmptySchemaIsTheNoArgsSchema holds the schema served for a nil
// Parameters to the one the tool package reflects from NoArgs, so a
// tool with no arguments has one definition on both sides.
func TestEmptySchemaIsTheNoArgsSchema(t *testing.T) {
	want, err := agenttool.SchemaFor[agenttool.NoArgs]()
	if err != nil {
		t.Fatal(err)
	}
	if string(emptySchema) != string(want) {
		t.Errorf("emptySchema = %s, NoArgs reflects %s", emptySchema, want)
	}
}

// workspace is the record a sandboxed shell leaves: which container
// served the call. It is the whole value of such a tool's Details. The
// field order and the integer past 2^53 are there so a round trip
// that re-encoded the JSON through a map would be caught.
type workspace struct {
	Zone string `json:"zone"`
	Kind string `json:"kind"`
	Ref  string `json:"ref"`
	Big  uint64 `json:"big"`
}

func (workspace) RecordNS() string { return "workspace:shell" }

type badRecord struct{}

func (badRecord) RecordNS() string { return "" }

// TestRoundTripRecord: a record a served tool returns as Details is the
// record the consuming side reads, byte for byte, on a success and on a
// failure; a Details that cannot be recorded is served with its output
// and the record error in its place; a Details that is not a record
// leaves the SDK result. It needs the mcpclient in this tree, so it
// skips itself in the extracted build, where the sibling is the
// previous release.
func TestRoundTripRecord(t *testing.T) {
	if os.Getenv("AGENTTOOL_EXTRACTED") != "" {
		t.Skip("needs the mcpclient of this tree, not the previous release")
	}
	ws := workspace{Zone: "z", Kind: "container", Ref: "sha256:aa", Big: 9007199254740993}
	recorded := agenttool.NewFunc("recorded", "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		r := agenttool.Text("ran")
		r.Details = ws
		return r, nil
	})
	failing := agenttool.NewFunc("failing", "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		r := agenttool.Result{Details: ws}
		return r, errors.New("command not found")
	})
	unrecordable := agenttool.NewFunc("unrecordable", "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		r := agenttool.Text("ran")
		r.Details = badRecord{}
		return r, nil
	})
	plain := agenttool.NewFunc("plain", "", nil, func(context.Context, agenttool.Call) (agenttool.Result, error) {
		r := agenttool.Text("ran")
		r.Details = "a live handle"
		return r, nil
	})
	s := roundTrip(t, newServer(t, "records", recorded, failing, unrecordable, plain), mcpclient.WithRecords(ws.RecordNS()))
	set := agenttool.Set(s.Tools())
	ctx := context.Background()
	inProcess, err := agenttool.RecordOf(ws)
	if err != nil {
		t.Fatal(err)
	}

	call := func(name string) (agenttool.Result, error) {
		t.Helper()
		tl, ok := set.Lookup(name)
		if !ok {
			t.Fatalf("%s missing", name)
		}
		return tl.Execute(ctx, agenttool.Call{ID: "c", Args: json.RawMessage(`{}`)})
	}
	same := func(t *testing.T, res agenttool.Result) {
		t.Helper()
		rec, err := agenttool.RecordOf(res.Details)
		if err != nil || rec == nil {
			t.Fatalf("RecordOf over MCP = %+v, %v; want the record", rec, err)
		}
		if rec.NS != inProcess.NS || string(rec.Data) != string(inProcess.Data) {
			t.Errorf("record over MCP = %s %s, in process %s %s", rec.NS, rec.Data, inProcess.NS, inProcess.Data)
		}
		if _, ok := res.Details.(agenttool.Recordable); !ok {
			t.Errorf("details = %T, want the record itself", res.Details)
		}
	}

	res, err := call("recorded")
	if err != nil || res.Output.Text != "ran" {
		t.Fatalf("recorded: %+v, %v", res, err)
	}
	same(t, res)

	res, err = call("failing")
	if err == nil || !strings.Contains(err.Error(), "command not found") {
		t.Fatalf("failing: err = %v", err)
	}
	same(t, res)

	res, err = call("unrecordable")
	if err != nil || res.Output.Text != "ran" {
		t.Fatalf("unrecordable: the output should be served: %+v, %v", res, err)
	}
	sdkRes, ok := res.Details.(*sdk.CallToolResult)
	if !ok {
		t.Fatalf("unrecordable: details = %T, want the SDK result", res.Details)
	}
	if m, _ := sdkRes.Meta[RecordMetaKey].(map[string]any); m == nil || !strings.Contains(fmt.Sprint(m["error"]), "empty namespace") {
		t.Errorf("unrecordable: _meta = %v, want the record error in the record's place", sdkRes.Meta)
	}

	res, err = call("plain")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res.Details.(*sdk.CallToolResult); !ok {
		t.Errorf("details without a record = %T, want the SDK result", res.Details)
	}
	if rec, err := agenttool.RecordOf(res.Details); rec != nil || err != nil {
		t.Errorf("RecordOf without a record = %+v, %v", rec, err)
	}
}

// TestHandlerInstallsCallAndRecorder: a served tool finds its call on
// the context as it does under the executor, and a recorder a host put
// on the context it gave the server reaches WriteRecord in the tool
// with that call beside it.
func TestHandlerInstallsCallAndRecorder(t *testing.T) {
	type seen struct {
		callID string
		rec    *agenttool.Record
	}
	got := make(chan seen, 1)
	tl := agenttool.NewFunc("forks", "", nil, func(ctx context.Context, call agenttool.Call) (agenttool.Result, error) {
		if c, ok := agenttool.CallFrom(ctx); !ok || c.ID != call.ID || !strings.HasPrefix(c.ID, "mcp_") {
			return agenttool.Result{}, errors.New("the call is not on the context")
		}
		if _, ok := agenttool.RecorderFrom(ctx); !ok {
			return agenttool.Result{}, errors.New("no recorder on the context")
		}
		if err := agenttool.WriteRecord(ctx, workspace{Kind: "pgid", Ref: "4242"}); err != nil {
			return agenttool.Result{}, err
		}
		return agenttool.Text("forked"), nil
	})
	server := newServer(t, "forks", tl)
	ct, st := sdk.NewInMemoryTransports()
	hostCtx := agenttool.ContextWithRecorder(context.Background(), func(ctx context.Context, rec *agenttool.Record) error {
		c, _ := agenttool.CallFrom(ctx)
		got <- seen{callID: c.ID, rec: rec}
		return nil
	})
	if _, err := server.Connect(hostCtx, st, nil); err != nil {
		t.Fatal(err)
	}
	s, err := mcpclient.Connect(context.Background(), ct)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	rt, _ := agenttool.Set(s.Tools()).Lookup("forks")
	res, err := rt.Execute(context.Background(), agenttool.Call{ID: "local", Args: json.RawMessage(`{}`)})
	if err != nil || res.Output.Text != "forked" {
		t.Fatalf("execute = %+v, %v", res, err)
	}
	select {
	case s := <-got:
		if !strings.HasPrefix(s.callID, "mcp_") || s.rec.NS != "workspace:shell" || normalise(t, s.rec.Data) != `{"big":0,"kind":"pgid","ref":"4242","zone":""}` {
			t.Errorf("recorder saw %+v %s", s, s.rec.Data)
		}
	case <-time.After(time.Second):
		t.Fatal("the record never reached the host's recorder")
	}
}

// TestRecordMetaKeyMatchesClient holds this module's key to mcpclient's.
// It reads the constant out of the sibling's source rather than naming
// it, because naming it would not compile against the previous
// mcpclient release the extracted build uses. The extracted build
// copies the sibling's tree beside this one, so the test runs there
// too, against the tree's source; it skips only where no sibling sits
// beside the module at all.
func TestRecordMetaKeyMatchesClient(t *testing.T) {
	src, err := os.ReadFile(filepath.Join("..", "mcpclient", "mcp.go"))
	if err != nil {
		t.Skip("mcpclient is not beside this module here: " + err.Error())
	}
	f, err := parser.ParseFile(token.NewFileSet(), "mcp.go", src, 0)
	if err != nil {
		t.Fatal(err)
	}
	theirs := map[string]string{}
	for _, decl := range f.Decls {
		gd, ok := decl.(*ast.GenDecl)
		if !ok || gd.Tok != token.CONST {
			continue
		}
		for _, spec := range gd.Specs {
			vs := spec.(*ast.ValueSpec)
			for i, name := range vs.Names {
				if i < len(vs.Values) {
					if lit, ok := vs.Values[i].(*ast.BasicLit); ok {
						theirs[name.Name], _ = strconv.Unquote(lit.Value)
					}
				}
			}
		}
	}
	// AnswerMetaKey is held the same way: who gave an answer crosses
	// under it (agentturn#267).
	for name, ours := range map[string]string{"RecordMetaKey": RecordMetaKey, "AnswerMetaKey": AnswerMetaKey, "ErrorResultMetaKey": ErrorResultMetaKey} {
		if theirs[name] == "" {
			t.Errorf("mcpclient declares no %s string constant", name)
		} else if ours != theirs[name] {
			t.Errorf("%s: mcpserver %q != mcpclient %q", name, ours, theirs[name])
		}
	}
}

// TestInstructions: the instructions a host gives NewServer reach the
// client at initialize, and a server given none gives none (#98).
func TestInstructions(t *testing.T) {
	server, err := Options{Instructions: "Read before you write."}.NewServer("files", "1", fixtures[0])
	if err != nil {
		t.Fatal(err)
	}
	if got := roundTrip(t, server).Instructions(); got != "Read before you write." {
		t.Errorf("Instructions = %q", got)
	}
	if got := roundTrip(t, newServer(t, "plain", fixtures[0])).Instructions(); got != "" {
		t.Errorf("Instructions of a server given none = %q", got)
	}
}

// TestServedFlow: a tool's flow crosses in its _meta, and its open-world
// hint is served true whenever the flow reads untrusted content or
// sends, whatever its annotations say, so a client that reads only MCP
// is never looser (#92).
func TestServedFlow(t *testing.T) {
	fn := func(context.Context, agenttool.Call) (agenttool.Result, error) { return agenttool.Text("ok"), nil }
	mail := agenttool.Flow{Reads: []agenttool.Label{agenttool.LabelPrivate}, Sends: true, To: []string{"to"}, Carries: []string{"body"}}
	send := agenttool.NewFunc("send_email", "", nil, fn, agenttool.WithFlow(mail), agenttool.WithAnnotations(agenttool.Annotations{Destructive: true}))
	notes := agenttool.NewFunc("notes", "", nil, fn, agenttool.WithFlow(agenttool.Flow{Reads: []agenttool.Label{agenttool.LabelPrivate}}), agenttool.WithAnnotations(agenttool.Annotations{ReadOnly: true}))
	plain := agenttool.NewFunc("plain", "", nil, fn, agenttool.WithAnnotations(agenttool.Annotations{ReadOnly: true}))

	if a := Definition(send).Annotations; a == nil || a.OpenWorldHint == nil || !*a.OpenWorldHint {
		t.Errorf("send_email openWorldHint = %+v, want true for a tool that sends", a)
	}
	if a := Definition(notes).Annotations; a == nil || a.OpenWorldHint == nil || *a.OpenWorldHint {
		t.Errorf("notes openWorldHint = %+v, want the tool's own false", a)
	}

	server := newServer(t, "mail", send, notes, plain)
	trusted := roundTrip(t, server, mcpclient.WithClaims())
	for name, want := range map[string]agenttool.Flow{"send_email": mail, "notes": {Reads: []agenttool.Label{agenttool.LabelPrivate}}} {
		tl, _ := agenttool.Set(trusted.Tools()).Lookup(name)
		if got, ok := agenttool.FlowOf(tl); !ok || fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s under claims: flow = %+v, %v; want %+v", name, got, ok, want)
		}
	}
	tl, _ := agenttool.Set(trusted.Tools()).Lookup("plain")
	if f, ok := agenttool.FlowOf(tl); ok {
		t.Errorf("plain: flow = %+v, want unstated, as its closed-world hint says nothing", f)
	}
	untrusted := roundTrip(t, server)
	tl, _ = agenttool.Set(untrusted.Tools()).Lookup("send_email")
	if got, ok := agenttool.FlowOf(tl); !ok || !got.Sends || len(got.To) != 0 || !got.ReadsLabel(agenttool.LabelUntrusted) || !got.ReadsLabel(agenttool.LabelPrivate) {
		t.Errorf("send_email untrusted: flow = %+v, %v; want the strict reading", got, ok)
	}
}
