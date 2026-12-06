package harness

import (
	"context"
	"fmt"
	"unicode/utf8"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/openresponses"
)

// Cap returns t with each result cut to limit bytes before the model
// sees it: what a tool returns stays in every later request, so a
// result over its limit is sent as its first and last halves with a
// note between them saying how much was left out. The whole is kept in
// the [agenttool.Outputs] on the call's context, and the note names the
// id [ReadOutput] reads it back by; with no store on the context, or
// one that fails, the note says the whole is not kept.
//
// The text of the result is cut, and each text part over the limit on
// its own. An error from t is passed on uncut. A limit of zero or less
// returns t itself.
//
// Where the limit is set is the harness's choice, per tool: it is the
// harness that pays for the context, so a tool returns what it has and
// the harness decides how much of it the model is sent.
func Cap(t agenttool.Tool, limit int) agenttool.Tool {
	if t == nil || limit <= 0 {
		return t
	}
	return agenttool.Wrap(t, func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
		res, err := t.Execute(ctx, c)
		if err != nil {
			return res, err
		}
		res.Output.Text = cut(ctx, res.Output.Text, limit)
		if len(res.Output.Parts) > 0 {
			parts := make([]openresponses.Content, len(res.Output.Parts))
			copy(parts, res.Output.Parts)
			for i, p := range parts {
				if tp, ok := p.(*openresponses.InputText); ok && len(tp.Text) > limit {
					cp := *tp
					cp.Text = cut(ctx, tp.Text, limit)
					parts[i] = &cp
				}
			}
			res.Output.Parts = parts
		}
		return res, nil
	})
}

// cut is text as the model is sent it under limit: whole when it fits,
// else its first and last halves, on whole runes, with a note between
// them naming the id the whole is kept under.
func cut(ctx context.Context, text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	head, tail := runeCut(text[:limit/2], true), runeCut(text[len(text)-limit/2:], false)
	left := len(text) - len(head) - len(tail)
	note := fmt.Sprintf("\n... [%d of %d bytes left out here", left, len(text))
	switch id, err := keep(ctx, text); {
	case err != nil:
		note += "; the whole output is not kept (" + err.Error() + ")"
	default:
		note += fmt.Sprintf("; the whole output is kept as output %s, which %s reads (by lines, or the lines matching a pattern)", id, ReadOutputTool)
	}
	return head + note + "] ...\n" + tail
}

// keep stores text in the context's store of outputs.
func keep(ctx context.Context, text string) (string, error) {
	o, ok := agenttool.OutputsFrom(ctx)
	if !ok {
		return "", errNoOutputs
	}
	return o.Keep(ctx, text)
}

// runeCut trims s to whole runes: a head loses a partial last rune, a
// tail a partial first one.
func runeCut(s string, head bool) string {
	if head {
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
		return s
	}
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}
