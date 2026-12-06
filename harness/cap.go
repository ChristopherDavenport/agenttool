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
// harness that pays for the context. How a result is fitted to it can
// be the tool's: Cap puts the limit on the call's context
// ([agenttool.OutputLimit]), so a tool that knows a better cut than
// first and last halves (the tail of a log, whole matches, a hint to
// read on from an offset instead of keeping a file it can read again)
// fits its result itself, keeping the whole with [Keep] when it wants
// it readable, and Cap passes a result that fits unchanged. A result
// still over the limit is cut as above: the harness has the last word.
func Cap(t agenttool.Tool, limit int) agenttool.Tool {
	if t == nil || limit <= 0 {
		return t
	}
	return agenttool.Wrap(t, func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
		res, err := t.Execute(agenttool.ContextWithOutputLimit(ctx, c.ID, limit), c)
		if err != nil {
			return res, err
		}
		res.Output.Text = Cut(ctx, res.Output.Text, limit)
		if len(res.Output.Parts) > 0 {
			parts := make([]openresponses.Content, len(res.Output.Parts))
			copy(parts, res.Output.Parts)
			for i, p := range parts {
				if tp, ok := p.(*openresponses.InputText); ok && len(tp.Text) > limit {
					cp := *tp
					cp.Text = Cut(ctx, tp.Text, limit)
					parts[i] = &cp
				}
			}
			res.Output.Parts = parts
		}
		return res, nil
	})
}

// Cut is text as the model is sent it under limit, the cut [Cap]
// makes: whole when it fits, else its first and last halves, on whole
// runes, with a note between them saying how much was left out and,
// from [Keep], where the whole is. A tool that fits its own result can
// apply it to the one part of the result that runs long.
func Cut(ctx context.Context, text string, limit int) string {
	if limit <= 0 || len(text) <= limit {
		return text
	}
	head, tail := runeCut(text[:limit/2], true), runeCut(text[len(text)-limit/2:], false)
	left := len(text) - len(head) - len(tail)
	return head + fmt.Sprintf("\n... [%d of %d bytes left out here; %s] ...\n", left, len(text), Keep(ctx, text)) + tail
}

// Keep stores whole in the [agenttool.Outputs] on ctx and returns the
// note that tells the model where it is: "the whole output is kept as
// output <id>, which read_output reads (...)", or, with no store or one
// that fails, "the whole output is not kept (<why>)". A tool that cuts
// its own result puts the note in it, so the model reads one wording
// whoever made the cut. A tool that wants the id itself calls the
// store from [agenttool.OutputsFrom].
func Keep(ctx context.Context, whole string) string {
	o, ok := agenttool.OutputsFrom(ctx)
	if !ok {
		return "the whole output is not kept (" + errNoOutputs.Error() + ")"
	}
	id, err := o.Keep(ctx, whole)
	if err != nil {
		return "the whole output is not kept (" + err.Error() + ")"
	}
	return fmt.Sprintf("the whole output is kept as output %s, which %s reads (by lines, or the lines matching a pattern)", id, ReadOutputTool)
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
