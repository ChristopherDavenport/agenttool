package harness

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ChristopherDavenport/agenttool"
)

// ReadOutputTool is the name of the tool [ReadOutput] returns, which the
// note of a result [Cap] cut names.
const ReadOutputTool = "read_output"

// ReadOutputArgs are read_output's arguments.
type ReadOutputArgs struct {
	Ref     string `json:"ref" desc:"The output's id, out_..., as a cut result names it"`
	Offset  int    `json:"offset,omitempty" desc:"The first line to show, from 1 (default 1)"`
	Limit   int    `json:"limit,omitempty" desc:"How many lines to show (default 200, at most 2000)"`
	Pattern string `json:"pattern,omitempty" desc:"A regular expression: show only the lines that match it, numbered"`
}

const (
	defaultOutputLines = 200
	maxOutputLines     = 2000
	// maxLineBytes cuts one line shown, so a minified file or a binary
	// blob kept whole cannot come back as one enormous line.
	maxLineBytes = 64 << 10
)

// errNoOutputs is a call with no store of outputs on its context.
var errNoOutputs = errors.New("this harness keeps no outputs")

// ReadOutput returns read_output: the whole of a tool result the harness
// cut and kept ([Cap]), read from the [agenttool.Outputs] on the call's
// context, as numbered lines from an offset or the lines matching a
// pattern. It reads only what that store kept, by the id a cut result
// names, and runs where the harness does, not in a workspace.
func ReadOutput() agenttool.Tool {
	return agenttool.New(ReadOutputTool,
		"Read the whole output of a tool call whose result was cut, by the output id (out_...) the cut result names: numbered lines from offset, or the lines matching a pattern.",
		readOutput, agenttool.WithAnnotations(agenttool.Annotations{ReadOnly: true}))
}

func readOutput(ctx context.Context, in ReadOutputArgs) (string, error) {
	if strings.TrimSpace(in.Ref) == "" {
		return "", errors.New("ref is required: the output id (out_...) a cut result names")
	}
	o, ok := agenttool.OutputsFrom(ctx)
	if !ok {
		return "", errNoOutputs
	}
	data, err := o.Read(ctx, strings.TrimSpace(in.Ref))
	if err != nil {
		return "", err
	}
	lines := strings.Split(strings.TrimRight(string(data), "\n"), "\n")
	limit := in.Limit
	if limit <= 0 {
		limit = defaultOutputLines
	}
	limit = min(limit, maxOutputLines)
	var b strings.Builder
	if in.Pattern != "" {
		re, err := regexp.Compile(in.Pattern)
		if err != nil {
			return "", fmt.Errorf("pattern: %w", err)
		}
		n := 0
		for i, l := range lines {
			if !re.MatchString(l) {
				continue
			}
			if n == limit {
				b.WriteString("[more matches; narrow the pattern]\n")
				break
			}
			fmt.Fprintf(&b, "%6d\t%s\n", i+1, clip(l))
			n++
		}
		if n == 0 {
			return fmt.Sprintf("no line of the %d matches", len(lines)), nil
		}
		return strings.TrimRight(b.String(), "\n"), nil
	}
	from := max(in.Offset, 1)
	if from > len(lines) {
		return fmt.Sprintf("the output has %d lines", len(lines)), nil
	}
	to := min(from-1+limit, len(lines))
	for i := from - 1; i < to; i++ {
		fmt.Fprintf(&b, "%6d\t%s\n", i+1, clip(lines[i]))
	}
	fmt.Fprintf(&b, "[lines %d-%d of %d]", from, to, len(lines))
	return b.String(), nil
}

// clip cuts one line to maxLineBytes.
func clip(s string) string {
	if len(s) <= maxLineBytes {
		return s
	}
	return s[:maxLineBytes] + fmt.Sprintf("\n... [truncated, %d bytes omitted]", len(s)-maxLineBytes)
}
