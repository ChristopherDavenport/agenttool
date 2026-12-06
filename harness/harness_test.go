package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"go/build"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/harness"
	"github.com/ChristopherDavenport/openresponses"
)

// store is an agenttool.Outputs in memory.
type store struct {
	mu   sync.Mutex
	kept map[string]string
	fail error
}

func (s *store) Keep(_ context.Context, text string) (string, error) {
	if s.fail != nil {
		return "", s.fail
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.kept == nil {
		s.kept = map[string]string{}
	}
	id := fmt.Sprintf("out_%016x", len(s.kept)+1)
	s.kept[id] = text
	return id, nil
}

func (s *store) Read(_ context.Context, id string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.kept[id]
	if !ok {
		return nil, fmt.Errorf("no output %s was kept", id)
	}
	return []byte(t), nil
}

// returning is a tool that returns res, or err.
func returning(res agenttool.Result, err error) agenttool.Tool {
	return agenttool.NewFunc("big", "returns what it was given", json.RawMessage(`{"type":"object"}`),
		func(context.Context, agenttool.Call) (agenttool.Result, error) { return res, err })
}

func call(t *testing.T, ctx context.Context, tool agenttool.Tool, args string) (string, error) {
	t.Helper()
	res, err := tool.Execute(ctx, agenttool.Call{ID: "c1", Args: json.RawMessage(args)})
	return res.Output.Text, err
}

var keptID = regexp.MustCompile(`kept as output (out_[0-9a-f]+), which read_output reads`)

// A result over its limit is sent as its first and last halves with the
// note between, and the whole comes back through read_output by the id
// the note names.
func TestCapKeepsTheWholeAndReadOutputReadsIt(t *testing.T) {
	var lines []string
	for i := 1; i <= 500; i++ {
		lines = append(lines, fmt.Sprintf("line %03d", i))
	}
	whole := strings.Join(lines, "\n")
	ctx := agenttool.ContextWithOutputs(context.Background(), &store{})

	got, err := call(t, ctx, harness.Cap(returning(agenttool.Text(whole), nil), 200), `{}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(got, "line 001") || !strings.HasSuffix(got, "line 500") {
		t.Errorf("the cut lost its head or its tail:\n%s", got)
	}
	if !strings.Contains(got, fmt.Sprintf("of %d bytes left out here", len(whole))) {
		t.Errorf("the note does not say how much was left out:\n%s", got)
	}
	m := keptID.FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("the note names no kept output:\n%s", got)
	}

	read := harness.ReadOutput()
	if read.Name() != harness.ReadOutputTool {
		t.Errorf("read_output is named %q", read.Name())
	}
	for _, c := range []struct{ name, args, want string }{
		{"a page", `{"ref":"` + m[1] + `","offset":250,"limit":2}`, "   250\tline 250\n   251\tline 251\n[lines 250-251 of 500]"},
		{"a pattern", `{"ref":" ` + m[1] + ` ","pattern":"line 49[89]"}`, "   498\tline 498\n   499\tline 499"},
		{"no match", `{"ref":"` + m[1] + `","pattern":"nope"}`, "no line of the 500 matches"},
		{"past the end", `{"ref":"` + m[1] + `","offset":501}`, "the output has 500 lines"},
	} {
		got, err := call(t, ctx, read, c.args)
		if err != nil {
			t.Errorf("%s: %v", c.name, err)
			continue
		}
		if got != c.want {
			t.Errorf("%s: got\n%q\nwant\n%q", c.name, got, c.want)
		}
	}
	if _, err := call(t, ctx, read, `{"ref":"out_ffffffffffffffff"}`); err == nil {
		t.Error("read_output read an id the store never kept")
	}
	if _, err := call(t, ctx, read, `{"ref":"  "}`); err == nil {
		t.Error("read_output took an empty ref")
	}
}

// Without a store on the context, or with one that fails, the cut still
// happens and the note says the whole is not kept; read_output says the
// harness keeps none.
func TestCapWithoutAStoreSaysTheWholeIsNotKept(t *testing.T) {
	whole := strings.Repeat("x", 1000)
	for _, c := range []struct {
		name string
		ctx  context.Context
		want string
	}{
		{"no store", context.Background(), "not kept (this harness keeps no outputs)"},
		{"a nil store", agenttool.ContextWithOutputs(agenttool.ContextWithOutputs(context.Background(), &store{}), nil), "not kept (this harness keeps no outputs)"},
		{"a failing store", agenttool.ContextWithOutputs(context.Background(), &store{fail: errors.New("disk full")}), "not kept (disk full)"},
	} {
		got, err := call(t, c.ctx, harness.Cap(returning(agenttool.Text(whole), nil), 100), `{}`)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if !strings.Contains(got, c.want) || len(got) > 300 {
			t.Errorf("%s: got %q", c.name, got)
		}
	}
	if _, err := call(t, context.Background(), harness.ReadOutput(), `{"ref":"out_0000000000000001"}`); err == nil || !strings.Contains(err.Error(), "keeps no outputs") {
		t.Errorf("read_output without a store: %v", err)
	}
}

// What fits is sent as it is; an error is passed on; a limit of zero is
// no cap; text parts over the limit are cut each on its own, without
// changing the tool's own slice; a cut never splits a rune.
func TestCapLeavesWhatItShould(t *testing.T) {
	ctx := agenttool.ContextWithOutputs(context.Background(), &store{})
	small := returning(agenttool.Text("short"), nil)
	if got, _ := call(t, ctx, harness.Cap(small, 100), `{}`); got != "short" {
		t.Errorf("a result that fits was changed: %q", got)
	}
	if harness.Cap(small, 0) != small {
		t.Error("a zero limit wrapped the tool")
	}
	boom := errors.New("boom")
	if _, err := call(t, ctx, harness.Cap(returning(agenttool.Result{}, boom), 10), `{}`); !errors.Is(err, boom) {
		t.Errorf("the tool's error: %v", err)
	}

	big := &openresponses.InputText{Text: strings.Repeat("é", 200)}
	res := agenttool.Parts(&openresponses.InputText{Text: "ok"}, big)
	out, err := harness.Cap(returning(res, nil), 103).Execute(ctx, agenttool.Call{Args: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got := out.Output.Parts[0].(*openresponses.InputText).Text; got != "ok" {
		t.Errorf("a part that fits was changed: %q", got)
	}
	cutText := out.Output.Parts[1].(*openresponses.InputText).Text
	if !strings.Contains(cutText, "left out here") {
		t.Errorf("the big part was not cut: %q", cutText)
	}
	if strings.ContainsRune(cutText, '\uFFFD') || !strings.HasPrefix(cutText, "éé") || !strings.HasSuffix(cutText, "éé") {
		t.Errorf("the cut split a rune: %q", cutText)
	}
	if big.Text != strings.Repeat("é", 200) || res.Output.Parts[1] != big {
		t.Error("the cut changed the tool's own result")
	}
}

// The harness package keeps the contract's boundary: openresponses and
// the standard library only, besides agenttool.
func TestHarnessImportBoundary(t *testing.T) {
	pkg, err := build.Default.ImportDir(".", 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, imp := range pkg.Imports {
		switch imp {
		case "github.com/ChristopherDavenport/agenttool", "github.com/ChristopherDavenport/openresponses":
		default:
			if strings.Contains(imp, ".") {
				t.Errorf("harness imports %q", imp)
			}
		}
	}
}
