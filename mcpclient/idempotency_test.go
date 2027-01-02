package mcpclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// keyLog holds what each tool call that reached a keyServer carried:
// the tool's name and the key, "none" without one.
type keyLog struct {
	mu   sync.Mutex
	seen []string
}

func (l *keyLog) got() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.seen)
}

// keyServer is an SDK server with two tools, deploy, which it marks and
// answers keyed, and plain, which it does not mark. Without facts it does
// not advertise the capability, and lists the tools as it does with it.
func keyServer(t *testing.T, facts bool, log *keyLog) *sdk.Server {
	t.Helper()
	var opts *sdk.ServerOptions
	if facts {
		opts = &sdk.ServerOptions{Capabilities: &sdk.ServerCapabilities{Experimental: map[string]any{FactsCapability: map[string]any{}}}}
	}
	s := sdk.NewServer(&sdk.Implementation{Name: "keys", Version: "1"}, opts)
	for name, meta := range map[string]sdk.Meta{"deploy": {ToolMetaKey: map[string]any{"replay": true}}, "plain": nil} {
		s.AddTool(&sdk.Tool{Name: name, InputSchema: json.RawMessage(`{"type":"object"}`), Meta: meta},
			func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				key := "none"
				if v, ok := req.Params.Meta[idempotencyKeyMetaKey]; ok {
					key = fmt.Sprint(v)
				}
				log.mu.Lock()
				log.seen = append(log.seen, name+" "+key)
				log.mu.Unlock()
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: name}}}, nil
			})
	}
	err := sdk.AddReceivingCustomMethod(s, FactsMethod, func(_ context.Context, _ *sdk.ServerSession, p *wireParams) (*wireResult, error) {
		res := &wireResult{}
		for range p.Calls {
			res.Results = append(res.Results, json.RawMessage(`{"replay":"keyed"}`))
		}
		return res, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func runKeyed(tl agenttool.Tool, key string) error {
	_, err := tl.Execute(context.Background(), agenttool.Call{ID: "c", Args: json.RawMessage(`{}`), IdempotencyKey: key})
	return err
}

// A key of up to 256 bytes goes as it is, and a longer one as its digest,
// the same each time and another for another key.
func TestIdempotencyKeyOnTheWire(t *testing.T) {
	digest := func(key string) string {
		sum := sha256.Sum256([]byte(key))
		return "sha256:" + hex.EncodeToString(sum[:])
	}
	whole := strings.Repeat("k", 256)
	one, other := whole+"1", whole+"2"
	var log keyLog
	deploy := lookup(t, connect(t, keyServer(t, true, &log), WithClaims()), "deploy")
	for _, key := range []string{whole, whole + "k", one, one, other, digest(one)} {
		if err := runKeyed(deploy, key); err != nil {
			t.Fatal(err)
		}
	}
	want := []string{
		"deploy " + whole,
		"deploy " + digest(whole+"k"),
		"deploy " + digest(one),
		"deploy " + digest(one),
		"deploy " + digest(other),
		// A relay is given the digest as its call's key, and sends it on.
		"deploy " + digest(one),
	}
	if got := log.got(); !slices.Equal(got, want) {
		t.Errorf("sent %q\nwant %q", got, want)
	}
	if digest(one) == digest(other) || len(digest(one)) > 256 {
		t.Errorf("digests %q, %q", digest(one), digest(other))
	}
}

// A restarted server that takes claims is sent the key as the first one
// was. One restarted without the capability, its tools listed as before,
// would be sent the call without it, and a keyed call could run twice: the
// call is refused unsent.
func TestIdempotencyKeyAcrossARestart(t *testing.T) {
	for _, tc := range []struct {
		name  string
		facts bool
		err   error
		sent  []string
	}{
		{name: "with the capability", facts: true, sent: []string{"deploy k1", "deploy k1", "plain k2"}},
		{name: "without the capability", err: ErrToolChanged, sent: []string{"deploy k1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var log keyLog
			r := &restarter{t: t, serve: func(n int) *sdk.Server { return keyServer(t, n == 0 || tc.facts, &log) }}
			s := r.connect(false, WithClaims())
			deploy, plain := lookup(t, s, "deploy"), lookup(t, s, "plain")
			if got := agenttool.ReplayOf(context.Background(), deploy, json.RawMessage(`{}`)); got != agenttool.ReplayKeyed {
				t.Fatalf("replay %v, want keyed", got)
			}
			if err := runKeyed(deploy, "k1"); err != nil {
				t.Fatal(err)
			}
			r.drop(s)
			for _, c := range []struct {
				tool agenttool.Tool
				key  string
			}{{deploy, "k1"}, {plain, "k2"}} {
				if err := runKeyed(c.tool, c.key); !errors.Is(err, tc.err) {
					t.Errorf("%s: err %v, want %v", c.tool.Name(), err, tc.err)
				}
			}
			if got := log.got(); !slices.Equal(got, tc.sent) {
				t.Errorf("sent %q, want %q", got, tc.sent)
			}
		})
	}
}
