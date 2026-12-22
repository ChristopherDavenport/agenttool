package mcpserver

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
)

// Before 2026-07-28 there are no tasks, whatever a client declared at
// initialize: its tools find no agenttool.Tasks, its call is answered when
// the work ends, the tasks methods are refused and the extension is not
// advertised.
func TestNoTasksBeforeTheirProtocol(t *testing.T) {
	connect := func(t *testing.T, c *sdk.Client, tr sdk.Transport, version string) *sdk.ClientSession {
		t.Helper()
		cs, err := c.Connect(context.Background(), tr, &sdk.ClientSessionOptions{ProtocolVersion: version})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = cs.Close() })
		return cs
	}
	overHTTP := func(o *sdk.StreamableHTTPOptions, version string) func(*testing.T, *sdk.Server, *sdk.Client) *sdk.ClientSession {
		return func(t *testing.T, srv *sdk.Server, c *sdk.Client) *sdk.ClientSession {
			hs := httptest.NewServer(sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, o))
			t.Cleanup(hs.Close)
			return connect(t, c, &sdk.StreamableClientTransport{Endpoint: hs.URL}, version)
		}
	}
	for name, open := range map[string]func(*testing.T, *sdk.Server, *sdk.Client) *sdk.ClientSession{
		"in memory": func(t *testing.T, srv *sdk.Server, c *sdk.Client) *sdk.ClientSession {
			st, ct := sdk.NewInMemoryTransports()
			ss, err := srv.Connect(context.Background(), st, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = ss.Close() })
			return connect(t, c, ct, "2025-11-25")
		},
		"HTTP with sessions":    overHTTP(nil, ""),
		"HTTP without sessions": overHTTP(&sdk.StreamableHTTPOptions{Stateless: true}, "2025-11-25"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newTasksFixture(t)
			err := AddTools(f.srv, agenttool.NewFunc("has", "says whether it can run a task", nil, func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
				_, ok := agenttool.TasksFrom(ctx)
				return agenttool.Text(strconv.FormatBool(ok)), nil
			}))
			if err != nil {
				t.Fatal(err)
			}
			caps := &sdk.ClientCapabilities{}
			caps.AddExtension(TasksExtension, nil)
			c := sdk.NewClient(&sdk.Implementation{Name: "declares", Version: "0"}, &sdk.ClientOptions{Capabilities: caps})
			for _, add := range []error{
				sdk.AddSendingCustomMethod[*taskParams, *taskResult](c, TasksGetMethod),
				sdk.AddSendingCustomMethod[*updateTaskParams, *emptyTaskResult](c, TasksUpdateMethod),
				sdk.AddSendingCustomMethod[*taskParams, *emptyTaskResult](c, TasksCancelMethod),
			} {
				if add != nil {
					t.Fatal(add)
				}
			}
			cs := open(t, f.srv, c)
			init := cs.InitializeResult()
			if init.ProtocolVersion >= "2026-07-28" {
				t.Fatalf("protocol %s", init.ProtocolVersion)
			}
			if init.Capabilities.Extensions[TasksExtension] != nil {
				t.Error("the extension is advertised")
			}
			ctx := context.Background()
			text := func(res *sdk.CallToolResult, err error) string {
				if err != nil {
					t.Error(err)
					return ""
				}
				if len(res.Content) != 1 {
					t.Errorf("result %+v", res)
					return ""
				}
				return res.Content[0].(*sdk.TextContent).Text
			}
			if got := text(cs.CallTool(ctx, &sdk.CallToolParams{Name: "has"})); got != "false" {
				t.Errorf("the tool found Tasks: %q", got)
			}
			done := make(chan string)
			go func() { done <- text(cs.CallTool(ctx, &sdk.CallToolParams{Name: "slow"})) }()
			select {
			case got := <-done:
				t.Fatalf("answered before the work ended: %q", got)
			case <-time.After(100 * time.Millisecond):
			}
			close(f.release)
			if got := <-done; got != "slow is done" {
				t.Errorf("result %q", got)
			}

			_, get := sdk.CallCustomMethod[*taskParams, *taskResult](ctx, cs, TasksGetMethod, &taskParams{TaskID: "x"})
			_, update := sdk.CallCustomMethod[*updateTaskParams, *emptyTaskResult](ctx, cs, TasksUpdateMethod, &updateTaskParams{TaskID: "x"})
			_, cancel := sdk.CallCustomMethod[*taskParams, *emptyTaskResult](ctx, cs, TasksCancelMethod, &taskParams{TaskID: "x"})
			for method, err := range map[string]error{TasksGetMethod: get, TasksUpdateMethod: update, TasksCancelMethod: cancel} {
				var we *jsonrpc.Error
				if !errors.As(err, &we) || we.Code != TasksCodeMissingCapability {
					t.Errorf("%s: %v", method, err)
				}
			}
		})
	}
}
