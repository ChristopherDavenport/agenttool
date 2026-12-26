package mcpclient

// Questions that are for a person, asked by a server that is not
// mcpserver: several at once, and in the middle of a call.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// questioning asks q, in the call's result of a client that takes that and
// by a request of its own otherwise, and reports the answer.
func questioning(q ...*sdk.ElicitParams) sdk.ToolHandler {
	said := func(res *sdk.ElicitResult) string {
		by, _ := res.Meta[AnswerMetaKey].(map[string]any)
		s := res.Action
		if by != nil {
			s += " " + by["by"].(string)
		}
		return s
	}
	return func(ctx context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
		if v, _ := req.Params.Meta[sdk.MetaKeyProtocolVersion].(string); v < "2026-07-28" {
			var out []string
			for _, p := range q {
				res, err := req.Session.Elicit(ctx, p)
				if err != nil {
					return nil, err
				}
				out = append(out, said(res))
			}
			return textResult("got " + strings.Join(out, "; ")), nil
		}
		if req.Params.RequestState == "" {
			reqs := sdk.InputRequestMap{}
			for i, p := range q {
				reqs[string(rune('a'+i))] = p
			}
			return needs("s", reqs), nil
		}
		var out []string
		for i := range q {
			if res, ok := req.Params.InputResponses[string(rune('a'+i))].(*sdk.ElicitResult); ok {
				out = append(out, said(res))
			}
		}
		return textResult("got " + strings.Join(out, "; ")), nil
	}
}

// A page asked beside a form: the person answers the page at once, and the
// answer goes with the model's to the form.
func TestPageBesideAForm(t *testing.T) {
	page := &sdk.ElicitParams{Mode: "url", Message: "sign in at https://example.test/x", URL: "https://example.test/x", ElicitationID: "e"}
	form := nameQuestion("who?")
	s := connect(t, asking(`{"type":"object"}`, questioning(form, page)), WithQuestionsAsResults(), WithURLQuestions())
	asked := 0
	ctx := agenttool.ContextWithElicitor(context.Background(), func(_ context.Context, q agenttool.Elicitation) (agenttool.Answer, error) {
		asked++
		if q.URL != page.URL {
			t.Errorf("asked %+v", q)
		}
		return agenttool.Answer{Action: agenttool.ActionAccept, By: agenttool.ByHuman}, nil
	})
	call := func(args string) string {
		res, err := lookup(t, s, "ask").Execute(ctx, agenttool.Call{ID: "c", Args: json.RawMessage(args)})
		if err != nil {
			t.Fatal(err)
		}
		return res.Output.Text
	}
	first := call(`{}`)
	if !strings.Contains(first, "who?") || !strings.Contains(first, "answered accept") || strings.Contains(first, "example.test") || strings.Contains(first, `question "b"`) {
		t.Errorf("first = %q", first)
	}
	done := call(reply(`{}`, token(t, first), `{"a":{"action":"decline"}}`))
	if done != "got decline agent; accept human" || asked != 1 {
		t.Errorf("done = %q, asked %d times", done, asked)
	}
}

// A server before 2026-07-28 asks for a page by a request of its own.
func TestPageFromAnOlderServer(t *testing.T) {
	page := &sdk.ElicitParams{Mode: "url", Message: "sign in at https://example.test/x", URL: "https://example.test/x", ElicitationID: "e"}
	s := connect(t, asking(`{"type":"object"}`, questioning(page)), WithQuestionsAsResults(), WithURLQuestions(), older)
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{
		"accepted": {agenttool.ContextWithElicitor(context.Background(), func(context.Context, agenttool.Elicitation) (agenttool.Answer, error) {
			return agenttool.Answer{Action: agenttool.ActionAccept, By: agenttool.ByHuman}, nil
		}), "accept"},
		"nobody there": {context.Background(), "cancel"},
	} {
		res, err := lookup(t, s, "ask").Execute(tc.ctx, agenttool.Call{ID: "c", Args: json.RawMessage(`{}`)})
		if err != nil {
			t.Fatal(err)
		}
		text := res.Output.Text
		if !strings.Contains(text, "got "+tc.want) || !strings.Contains(text, "answered "+tc.want) || strings.Contains(text, "example.test") {
			t.Errorf("%s: result = %q", name, text)
		}
	}
}
