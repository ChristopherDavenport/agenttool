// Command tasks-conformance serves MCP Tasks (SEP-2663,
// io.modelcontextprotocol/tasks) over stateless Streamable HTTP with
// [mcpserver.AddTasks], for the tasks-* server scenarios of the
// conformance suite (modelcontextprotocol/conformance) to run against.
// A DRAFT, beside RFC 0002 of agenttool.
//
// It serves the fixtures the scenarios name, each an agenttool tool that
// decides to be a task with [agenttool.RunAsTask]:
//
//   - greet: synchronous, "Hello, {name}!".
//   - slow_compute: sleeps seconds, then answers; seconds 0 answers in
//     the call, the shortcut the suite allows.
//   - failing_job: a task whose work returns a tool error after a second.
//     The suite registers it as task-required, which agenttool cannot
//     say: a middleware here refuses it with -32021 to a client that did
//     not declare the extension.
//   - protocol_error_job: a task whose work panics, so it fails.
//   - confirm_delete: a task whose work asks one question.
//   - multi_input: a task whose work asks two questions at once.
//   - test_tool_with_task: asks for a name in the call (MRTR), then goes
//     on as a task whose result names it.
//
// # Running the suite
//
// Build the referee (a checkout of modelcontextprotocol/conformance)
// without running its install scripts, then run each scenario:
//
//	(cd $REFEREE && npm ci --ignore-scripts && npm run build)
//	go run ./examples/tasks-conformance -addr 127.0.0.1:3001 &
//	for s in tasks-capability-negotiation tasks-dispatch-and-envelope tasks-lifecycle \
//	  tasks-mrtr-composition tasks-mrtr-input tasks-request-headers \
//	  tasks-request-state-removal tasks-required-task-error \
//	  tasks-status-notifications tasks-wire-fields; do
//	  node $REFEREE/dist/index.js server --url http://127.0.0.1:3001/mcp \
//	    --scenario $s --spec-version 2026-07-28 --force --timeout 60000
//	done
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/ChristopherDavenport/agenttool"
	"github.com/ChristopherDavenport/agenttool/mcpserver"
)

type nameArgs struct {
	Name string `json:"name"`
}

type computeArgs struct {
	Seconds float64 `json:"seconds"`
	Label   string  `json:"label,omitempty"`
}

type deleteArgs struct {
	Filename string `json:"filename"`
}

var confirmSchema = json.RawMessage(`{"type":"object","properties":{"confirm":{"type":"boolean"}}}`)

// confirmed reads a confirm form's answer.
func confirmed(a agenttool.Answer) bool {
	if a.Action != agenttool.ActionAccept {
		return false
	}
	var v struct{ Confirm bool }
	_ = json.Unmarshal(a.Content, &v)
	return v.Confirm
}

func ask(ctx context.Context, q agenttool.Elicitation) (agenttool.Answer, error) {
	fn, ok := agenttool.ElicitorFrom(ctx)
	if !ok {
		return agenttool.Answer{}, errors.New("nobody to ask")
	}
	return fn(ctx, q)
}

func tools() []agenttool.Tool {
	under := func(s string) agenttool.Result { return agenttool.Text(s + " is under way") }
	return []agenttool.Tool{
		agenttool.New("greet", "Says hello.", func(_ context.Context, a nameArgs) (string, error) {
			return "Hello, " + a.Name + "!", nil
		}),
		agenttool.NewFunc("slow_compute", "Sleeps seconds, then answers; a task.",
			json.RawMessage(`{"type":"object","properties":{"seconds":{"type":"number"},"label":{"type":"string"}}}`),
			func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
				var a computeArgs
				_ = json.Unmarshal(c.Args, &a)
				done := func() agenttool.Result {
					return agenttool.Text(fmt.Sprintf("computed %s after %gs", a.Label, a.Seconds))
				}
				if a.Seconds <= 0 {
					return done(), nil
				}
				return agenttool.RunAsTask(ctx, under("slow_compute"), func(ctx context.Context) (agenttool.Result, error) {
					agenttool.SetTaskMessage(ctx, "computing "+a.Label)
					select {
					case <-time.After(time.Duration(a.Seconds * float64(time.Second))):
						return done(), nil
					case <-ctx.Done():
						return agenttool.Result{}, ctx.Err()
					}
				})
			}),
		agenttool.NewFunc("failing_job", "A task whose work fails with a tool error.", nil,
			func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
				return agenttool.RunAsTask(ctx, under("failing_job"), func(ctx context.Context) (agenttool.Result, error) {
					time.Sleep(time.Second)
					return agenttool.Result{}, errors.New("the job failed")
				})
			}),
		agenttool.NewFunc("protocol_error_job", "A task whose work panics.", nil,
			func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
				return agenttool.RunAsTask(ctx, under("protocol_error_job"), func(context.Context) (agenttool.Result, error) {
					panic("protocol_error_job panics")
				})
			}),
		agenttool.NewFunc("confirm_delete", "A task that asks before it deletes.",
			json.RawMessage(`{"type":"object","properties":{"filename":{"type":"string"}}}`),
			func(ctx context.Context, c agenttool.Call) (agenttool.Result, error) {
				var a deleteArgs
				_ = json.Unmarshal(c.Args, &a)
				return agenttool.RunAsTask(ctx, under("confirm_delete"), func(ctx context.Context) (agenttool.Result, error) {
					ans, err := ask(ctx, agenttool.Elicitation{Message: "Delete " + a.Filename + "?", Schema: confirmSchema})
					if err != nil {
						return agenttool.Result{}, err
					}
					if confirmed(ans) {
						return agenttool.Text("deleted " + a.Filename), nil
					}
					return agenttool.Text("kept " + a.Filename), nil
				})
			}),
		agenttool.NewFunc("multi_input", "A task that asks two questions at once.", nil,
			func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
				return agenttool.RunAsTask(ctx, under("multi_input"), func(ctx context.Context) (agenttool.Result, error) {
					var wg sync.WaitGroup
					answers := make([]string, 2)
					errs := make([]error, 2)
					for i := range 2 {
						wg.Add(1)
						go func() {
							defer wg.Done()
							a, err := ask(ctx, agenttool.Elicitation{Message: fmt.Sprintf("Confirm step %d?", i+1), Schema: confirmSchema})
							errs[i] = err
							answers[i] = fmt.Sprintf("step %d: %v", i+1, confirmed(a))
						}()
					}
					wg.Wait()
					if err := errors.Join(errs...); err != nil {
						return agenttool.Result{}, err
					}
					return agenttool.Text(strings.Join(answers, ", ")), nil
				})
			}),
		agenttool.NewFunc("test_tool_with_task", "Asks for a name, then greets it as a task.", nil,
			func(ctx context.Context, _ agenttool.Call) (agenttool.Result, error) {
				ans, err := ask(ctx, agenttool.Elicitation{
					Message: "What is your user_name?",
					Schema:  json.RawMessage(`{"type":"object","properties":{"name":{"type":"string"}},"required":["name"]}`),
				})
				if err != nil {
					return agenttool.Result{}, err
				}
				var v nameArgs
				_ = json.Unmarshal(ans.Content, &v)
				return agenttool.RunAsTask(ctx, under("test_tool_with_task"), func(context.Context) (agenttool.Result, error) {
					time.Sleep(200 * time.Millisecond)
					return agenttool.Text("Hello, " + v.Name + "!"), nil
				})
			}),
	}
}

// requiredTasks refuses a call of a tool that needs a task from a
// client that did not declare the extension: SEP-2575's missing
// required capability. agenttool has no way for a tool to say it needs
// one, so the example names the tools.
func requiredTasks(names ...string) sdk.Middleware {
	need := map[string]bool{}
	for _, n := range names {
		need[n] = true
	}
	return func(next sdk.MethodHandler) sdk.MethodHandler {
		return func(ctx context.Context, method string, req sdk.Request) (sdk.Result, error) {
			if r, ok := req.(*sdk.CallToolRequest); ok && method == "tools/call" && need[r.Params.Name] {
				declared := false
				if caps := r.ClientCapabilities(); caps != nil {
					_, declared = caps.Extensions[mcpserver.TasksExtension]
				}
				if !declared {
					return nil, &jsonrpc.Error{Code: mcpserver.TasksCodeMissingCapability, Message: fmt.Sprintf("tool %q needs the %s extension", r.Params.Name, mcpserver.TasksExtension)}
				}
			}
			return next(ctx, method, req)
		}
	}
}

func main() {
	addr := flag.String("addr", "127.0.0.1:3001", "address to serve /mcp on")
	flag.Parse()
	if err := run(*addr); err != nil {
		log.Fatal(err)
	}
}

func run(addr string) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	srv, err := mcpserver.NewServer("tasks-conformance", "0", tools()...)
	if err != nil {
		return err
	}
	if _, err := mcpserver.AddTasks(srv, mcpserver.TasksOptions{TTL: 10 * time.Minute, PollInterval: 200 * time.Millisecond}); err != nil {
		return err
	}
	srv.AddReceivingMiddleware(requiredTasks("failing_job"))
	mux := http.NewServeMux()
	mux.Handle("/mcp", sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return srv }, &sdk.StreamableHTTPOptions{Stateless: true}))
	hs := &http.Server{Addr: addr, Handler: mux}
	go func() {
		<-ctx.Done()
		_ = hs.Close()
	}()
	log.Printf("tasks-conformance on http://%s/mcp", addr)
	if err := hs.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
