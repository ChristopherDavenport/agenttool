package mcpclient

// The task rewriting of tasks.go over Streamable HTTP, done on the HTTP
// requests and replies so that the SDK's connection is left as it is.

import (
	"bytes"
	"io"
	"mime"
	"net/http"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
)

// taskReplyHTTP is a copy of st whose HTTP client rewrites, around the
// round tripper st's client has. Neither st nor its client is changed.
func taskReplyHTTP(st *sdk.StreamableClientTransport) *sdk.StreamableClientTransport {
	out := *st
	hc := st.HTTPClient
	if hc == nil {
		hc = http.DefaultClient
	}
	client := *hc
	client.Transport = &tasksRoundTripper{next: hc.Transport, calls: newTaskCalls(), maxEvent: st.MaxEventSize}
	out.HTTPClient = &client
	return &out
}

// tasksRoundTripper rewrites the messages of one connection. A request
// carries one message; a reply is a message as JSON, or a stream of
// server-sent events, each a message.
type tasksRoundTripper struct {
	next  http.RoundTripper // nil is [http.DefaultTransport]
	calls *taskCalls
	// maxEvent is the transport's MaxEventSize, the SDK's bound on one
	// server-sent event: none unless positive.
	maxEvent int
}

func (rt *tasksRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	next := rt.next
	if next == nil {
		next = http.DefaultTransport
	}
	req, isCall, call, err := rt.request(req)
	if err != nil {
		return nil, err
	}
	res, err := next.RoundTrip(req)
	if err != nil || res.StatusCode < 200 || res.StatusCode >= 300 {
		rt.calls.forget(call)
		return res, err
	}
	// Only the reply to a tools/call is read, and a resumed stream, which
	// an older server may send that reply on: every other reply and the
	// standalone stream go on untouched.
	resumed := req.Method == http.MethodGet && req.Header.Get("Last-Event-ID") != ""
	if !isCall && !resumed {
		return res, nil
	}
	switch mediaType(res.Header) {
	case "application/json":
		res.Body = &jsonReply{inner: res.Body, rt: rt, call: call}
	case "text/event-stream":
		res.Body = &sseReply{inner: res.Body, rt: rt, call: call}
	default:
		rt.calls.forget(call)
		return res, nil
	}
	res.ContentLength = -1
	res.Header.Del("Content-Length")
	return res, nil
}

// request is req as it is to be sent, whether it carries a tools/call, and
// the id of one it records, else nil. Only the POST of an initialize
// offering tasks, or of a marked tools/call, is changed, in a clone. What
// it loses is the mark and the extension; the method, the name, the
// arguments and the protocol version, which the Mcp- headers repeat, stay
// as they were. A body that is not one message, such as a batch, is sent
// as it is.
func (rt *tasksRoundTripper) request(req *http.Request) (*http.Request, bool, any, error) {
	if req.Method != http.MethodPost || req.Body == nil || mediaType(req.Header) != "application/json" {
		return req, false, nil, nil
	}
	// GetBody gives a copy to read, which leaves req as it was.
	body := req.Body
	if req.GetBody != nil {
		var err error
		if body, err = req.GetBody(); err != nil {
			_ = req.Body.Close()
			return nil, false, nil, err
		}
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		if req.GetBody != nil {
			_ = req.Body.Close()
		}
		return nil, false, nil, err
	}
	// Without GetBody the body is now read, and has to be given again.
	replace := req.GetBody == nil
	var isCall bool
	var call any
	if m, err := jsonrpc.DecodeMessage(data); err == nil {
		r, ok := m.(*jsonrpc.Request)
		isCall = ok && r.Method == "tools/call" && r.ID.IsValid()
		out, id := rt.calls.outbound(m)
		call = id
		if out != m {
			if b, err := jsonrpc.EncodeMessage(out); err == nil {
				data = b
				if !replace {
					_ = req.Body.Close()
					replace = true
				}
			}
		}
	}
	if !replace {
		return req, isCall, call, nil
	}
	req = req.Clone(req.Context())
	req.ContentLength = int64(len(data))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	req.Body, _ = req.GetBody()
	return req, isCall, call, nil
}

func mediaType(h http.Header) string {
	t, _, err := mime.ParseMediaType(h.Get("Content-Type"))
	if err != nil {
		return ""
	}
	return t
}

// rewrite is the message data as the SDK is to read it, and false when
// that is data itself, as it is for data that is no message, which the SDK
// says what is wrong with.
func (rt *tasksRoundTripper) rewrite(data []byte) ([]byte, bool) {
	m, err := jsonrpc.DecodeMessage(data)
	if err != nil {
		return data, false
	}
	// Neither error below can happen: both encode what was just decoded.
	out, err := rt.calls.inbound(m)
	if err != nil || out == m {
		return data, false
	}
	b, err := jsonrpc.EncodeMessage(out)
	if err != nil {
		return data, false
	}
	return b, true
}

// jsonReply is a reply body holding one message, read and rewritten when
// it is first read, so that the response is handed on at once.
type jsonReply struct {
	inner io.ReadCloser
	rt    *tasksRoundTripper
	call  any
	out   *bytes.Reader
	err   error // what follows out
}

func (j *jsonReply) Read(p []byte) (int, error) {
	if j.out == nil {
		data, err := io.ReadAll(j.inner)
		if err == nil {
			data, _ = j.rt.rewrite(data)
		}
		j.rt.calls.forget(j.call)
		if err == nil {
			err = io.EOF
		}
		j.out, j.err = bytes.NewReader(data), err
	}
	if j.out.Len() == 0 {
		return 0, j.err
	}
	return j.out.Read(p)
}

func (j *jsonReply) Close() error {
	j.rt.calls.forget(j.call)
	return j.inner.Close()
}

// sseReply is a reply body of server-sent events, passed on an event at a
// time as each is complete, with the message of one that answers a call
// with a task rewritten. Every other byte is passed on as it came. It
// reads lines and fields as the SDK does.
type sseReply struct {
	inner io.ReadCloser
	rt    *tasksRoundTripper
	call  any // the call of the request, when it declared tasks, else nil

	chunk []byte
	event []byte // the event read so far
	out   []byte // what Read is to give
	text  bool   // the line being read is more than its ending
	over  bool   // the event passed the bound, and goes on as it comes
	ended bool
	err   error
}

func (s *sseReply) Read(p []byte) (int, error) {
	for len(s.out) == 0 {
		if s.err != nil {
			return 0, s.err
		}
		if s.chunk == nil {
			s.chunk = make([]byte, 4096)
		}
		n, err := s.inner.Read(s.chunk)
		s.take(s.chunk[:n])
		if err != nil {
			s.err = err
			s.end(err)
		}
	}
	n := copy(p, s.out)
	s.out = s.out[n:]
	return n, nil
}

func (s *sseReply) Close() error {
	s.end(io.ErrClosedPipe)
	return s.inner.Close()
}

// take adds what was read to the event, and passes on each it completes. A
// line ends at LF, and one of nothing but CR before it ends the event.
func (s *sseReply) take(b []byte) {
	for len(b) > 0 {
		seg := b
		i := bytes.IndexByte(b, '\n')
		if i >= 0 {
			seg = b[:i+1]
		}
		b = b[len(seg):]
		s.text = s.text || len(bytes.TrimRight(seg, "\r\n")) > 0
		blank := i >= 0 && !s.text
		if i >= 0 {
			s.text = false
		}
		if s.over {
			s.out = append(s.out, seg...)
			s.over = !blank
			continue
		}
		s.event = append(s.event, seg...)
		if limit := s.rt.maxEvent; limit > 0 && len(s.event) > limit {
			// Passed on as it came, for the SDK to refuse as it would.
			s.out = append(s.out, s.event...)
			s.event, s.over = nil, !blank
			continue
		}
		if blank {
			s.flush()
		}
	}
}

// flush passes on the event, rewritten if its message calls for it.
func (s *sseReply) flush() {
	event := s.event
	s.event = nil
	lines := bytes.SplitAfter(event, []byte("\n"))
	// field is the name and value of a line, and ok false for a line that
	// has none.
	field := func(line []byte) (string, []byte, bool) {
		name, value, ok := bytes.Cut(bytes.TrimRight(line, "\r\n"), []byte(":"))
		return string(name), value, ok
	}
	var name string
	var data []byte
	hasData := false
	for _, line := range lines {
		switch f, value, _ := field(line); f {
		case "event":
			name = string(bytes.TrimSpace(value))
		case "data":
			if hasData {
				data = append(data, '\n')
			}
			data = append(data, bytes.TrimSpace(value)...)
			hasData = true
		}
	}
	// The SDK takes a message from these events only.
	msg, changed := data, false
	if name == "" || name == "message" {
		msg, changed = s.rt.rewrite(data)
	}
	if !changed {
		s.out = append(s.out, event...)
		return
	}
	// The message goes as one data line where the first was, ended as that
	// one was; the other lines stay.
	written := false
	for _, line := range lines {
		if f, _, ok := field(line); !ok || f != "data" {
			s.out = append(s.out, line...)
		} else if !written {
			s.out = append(append(append(s.out, "data: "...), msg...), line[len(bytes.TrimRight(line, "\r\n")):]...)
			written = true
		}
	}
}

// end is the stream's: what is left of an event goes on, and a call with
// no reply will have none.
func (s *sseReply) end(err error) {
	if s.ended {
		return
	}
	s.ended = true
	if len(s.event) > 0 {
		// The SDK reads an event the stream ends in, and drops one an
		// error cuts.
		if err == io.EOF {
			s.flush()
		} else {
			s.out = append(s.out, s.event...)
			s.event = nil
		}
	}
	s.rt.calls.forget(s.call)
}
