package mcpclient

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ChristopherDavenport/agenttool"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// sseServer is a server over the SDK's HTTP+SSE transport, which holds
// its event stream under the context it was connected with.
type sseServer struct {
	srv *sdk.Server
	url string
	// hang is the method whose first request is held, "" for none; held
	// receives a value when it is. Later ones pass, so that the notice the
	// SDK sends of a request given up on does not wait out its own limit.
	hang    string
	holding atomic.Bool
	held    chan struct{}
}

func newSSEServer(t *testing.T, hang string) *sseServer {
	t.Helper()
	s := &sseServer{srv: newServer(t), hang: hang, held: make(chan struct{}, 1)}
	h := sdk.NewSSEHandler(func(*http.Request) *sdk.Server { return s.srv }, nil)
	release := make(chan struct{})
	ts := serve(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == s.hang && s.holding.CompareAndSwap(false, true) {
			s.held <- struct{}{}
			select {
			case <-r.Context().Done():
			case <-release:
			}
			return
		}
		h.ServeHTTP(w, r)
	}))
	// Ahead of the server's own cleanup, which waits for its handlers.
	t.Cleanup(func() {
		close(release)
		ts.CloseClientConnections()
	})
	s.url = ts.URL
	return s
}

func (s *sseServer) transport() sdk.Transport { return &sdk.SSEClientTransport{Endpoint: s.url} }

// ended fails the test unless the server's sessions all end.
func (s *sseServer) ended(t *testing.T) {
	t.Helper()
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(time.Millisecond) {
		n := 0
		for range s.srv.Sessions() {
			n++
		}
		if n == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("%d sessions still open", n)
		}
	}
}

// The context Connect is given bounds the connect, not the connection:
// calls answer after it has ended, and Close ends the server's session.
func TestASessionOutlivesConnectsContext(t *testing.T) {
	for name, opts := range map[string][]Option{"plain": nil, "tasks": {WithTasks()}} {
		t.Run(name, func(t *testing.T) {
			e := newSSEServer(t, "")
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			s, err := Connect(ctx, e.transport(), opts...)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = s.Close() })
			cancel()
			upper := lookup(t, s, "upper")
			for i := range 3 {
				res, err := upper.Execute(context.Background(), agenttool.Call{ID: "c", Args: []byte(`{"text":"you"}`)})
				if err != nil {
					t.Fatalf("call %d: %v", i+1, err)
				}
				if res.Output.Text != "YOU" {
					t.Fatalf("call %d = %q", i+1, res.Output.Text)
				}
			}
			if state, err := s.State(); state != StateLive {
				t.Errorf("state = %v, %v; want live", state, err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			e.ended(t)
		})
	}
}

// A context that ends before Connect returns fails it with its error and
// leaves no session on the server.
func TestAConnectItsContextEnds(t *testing.T) {
	ends := []struct {
		name string
		want error
		// with is a context that ends, and what ends it once the server
		// holds a request, nil where it ends itself.
		with func() (context.Context, context.CancelFunc, bool)
	}{
		{"cancel", context.Canceled, func() (context.Context, context.CancelFunc, bool) {
			ctx, cancel := context.WithCancel(context.Background())
			return ctx, cancel, true
		}},
		{"deadline", context.DeadlineExceeded, func() (context.Context, context.CancelFunc, bool) {
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			return ctx, cancel, false
		}},
	}
	// GET is where HTTP+SSE connects; POST is where it initializes.
	for _, at := range []struct{ name, method string }{{"connecting", http.MethodGet}, {"initializing", http.MethodPost}} {
		for _, end := range ends {
			t.Run(at.name+"/"+end.name, func(t *testing.T) {
				e := newSSEServer(t, at.method)
				ctx, cancel, byHand := end.with()
				defer cancel()
				if byHand {
					go func() {
						<-e.held
						cancel()
					}()
				}
				s, err := Connect(ctx, e.transport())
				if !errors.Is(err, end.want) {
					t.Errorf("Connect = %v, want %v", err, end.want)
				}
				if s != nil {
					t.Error("Connect returned a remote")
					_ = s.Close()
				}
				e.ended(t)
			})
		}
	}

	t.Run("already ended", func(t *testing.T) {
		e := newSSEServer(t, "")
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		if s, err := Connect(ctx, e.transport()); !errors.Is(err, context.Canceled) || s != nil {
			t.Errorf("Connect = a remote %t, %v; want none and Canceled", s != nil, err)
		}
		e.ended(t)
	})

	// The listing has succeeded when the context ends.
	t.Run("as it succeeds", func(t *testing.T) {
		e := newSSEServer(t, "")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var listed error
		s, err := Connect(ctx, e.transport(), afterList(func(_ *link, err error) {
			listed = err
			cancel()
		}))
		if listed != nil {
			t.Fatalf("the listing failed: %v", listed)
		}
		if !errors.Is(err, context.Canceled) || s != nil {
			t.Errorf("Connect = a remote %t, %v; want none and Canceled", s != nil, err)
		}
		e.ended(t)
	})
}
