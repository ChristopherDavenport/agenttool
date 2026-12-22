package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// askedSession is a client that is not the SDK's: it asks initialize for
// 2026-07-28 with caps, and is agreed an older version.
func askedSession(t *testing.T, srv *sdk.Server, caps string) func(method, params string) *jsonrpc.Response {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	st, ct := sdk.NewInMemoryTransports()
	ss, err := srv.Connect(ctx, st, nil)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := ct.Connect(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close(); _ = ss.Close() })
	send := func(id int, method, params string) {
		r := &jsonrpc.Request{Method: method, Params: json.RawMessage(params)}
		if id != 0 {
			r.ID, _ = jsonrpc.MakeID(float64(id))
		}
		if err := conn.Write(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	next := 0
	call := func(method, params string) *jsonrpc.Response {
		t.Helper()
		next++
		send(next, method, params)
		for {
			m, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			// What the server asks of the client is left unanswered.
			if r, ok := m.(*jsonrpc.Response); ok {
				return r
			}
		}
	}
	init := call("initialize", `{"protocolVersion":"2026-07-28","clientInfo":{"name":"c","version":"0"},"capabilities":`+caps+`}`)
	var agreed sdk.InitializeResult
	if err := json.Unmarshal(init.Result, &agreed); err != nil || agreed.ProtocolVersion >= "2026-07-28" {
		t.Fatalf("initialize: %s %v", init.Result, err)
	}
	send(0, "notifications/initialized", `{}`)
	return call
}

// What a client asked initialize for is not what was agreed: its call is no
// task and its tasks methods are refused.
func TestNoTasksForAClientThatAskedInitializeForTheirProtocol(t *testing.T) {
	f := newTasksFixture(t)
	call := askedSession(t, f.srv, `{"extensions":{"io.modelcontextprotocol/tasks":{}}}`)
	go func() {
		time.Sleep(100 * time.Millisecond)
		close(f.release)
	}()
	if r := call("tools/call", `{"name":"slow","arguments":{}}`); r.Error != nil ||
		strings.Contains(string(r.Result), `"resultType":"task"`) || !strings.Contains(string(r.Result), "slow is done") {
		t.Errorf("tools/call: %s %v", r.Result, r.Error)
	}
	r := call("tasks/get", `{"taskId":"x"}`)
	if we, ok := r.Error.(*jsonrpc.Error); !ok || we.Code != TasksCodeMissingCapability {
		t.Errorf("tasks/get: %s %v", r.Result, r.Error)
	}
}

// Nor is its tool's question the call's result, which the client agreed
// an older version would read as an empty success.
func TestNoRoundTripForAClientThatAskedInitializeForIt(t *testing.T) {
	f := newTasksFixture(t)
	call := askedSession(t, f.srv, `{"elicitation":{}}`)
	r := call("tools/call", `{"name":"asks","arguments":{}}`)
	if r.Error != nil {
		t.Fatal(r.Error)
	}
	var res struct {
		IsError       bool            `json:"isError"`
		InputRequests json.RawMessage `json:"inputRequests"`
	}
	if err := json.Unmarshal(r.Result, &res); err != nil || res.InputRequests != nil || !res.IsError {
		t.Fatalf("tools/call: %s %v", r.Result, err)
	}
}
