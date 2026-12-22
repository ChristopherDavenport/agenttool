package mcpclient

// The task rewriting of tasks.go over Streamable HTTP, done on the HTTP
// requests and replies so that the SDK's connection is left as it is.

import (
	"bytes"
	"encoding/json"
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
	req, call, err := rt.request(req)
	if err != nil {
		return nil, err
	}
	res, err := next.RoundTrip(req)
	if err != nil || res.StatusCode < 200 || res.StatusCode >= 300 {
		rt.calls.forget(call)
		return res, err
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

// request is req as it is to be sent, and the id of the tools/call it
// records, else nil. Only the POST of an initialize offering tasks, or of
// a marked tools/call, is changed, in a clone. What it loses is the mark
// and the extension; the method, the name, the arguments and the protocol
// version, which the Mcp- headers repeat, stay as they were. A body that
// is not one message, such as a batch, is sent as it is.
func (rt *tasksRoundTripper) request(req *http.Request) (*http.Request, any, error) {
	if req.Method != http.MethodPost || req.Body == nil || mediaType(req.Header) != "application/json" {
		return req, nil, nil
	}
	// GetBody gives a copy to read, which leaves req as it was.
	body := req.Body
	if req.GetBody != nil {
		var err error
		if body, err = req.GetBody(); err != nil {
			_ = req.Body.Close()
			return nil, nil, err
		}
	}
	data, err := io.ReadAll(body)
	_ = body.Close()
	if err != nil {
		if req.GetBody != nil {
			_ = req.Body.Close()
		}
		return nil, nil, err
	}
	// Without GetBody the body is now read, and has to be given again.
	replace := req.GetBody == nil
	var call any
	if m, err := jsonrpc.DecodeMessage(data); err == nil {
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
		return req, call, nil
	}
	req = req.Clone(req.Context())
	req.ContentLength = int64(len(data))
	req.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	req.Body, _ = req.GetBody()
	return req, call, nil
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
// reads lines and fields as the SDK does, and ends a line at CR as well.
type sseReply struct {
	inner io.ReadCloser
	rt    *tasksRoundTripper
	call  any // the tools/call the stream answers, else nil

	chunk []byte
	event []byte // the event read so far
	out   []byte // what Read is to give
	line  int    // the length so far of the line being read
	cr    bool   // the last byte ended a line with CR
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

// take adds what was read to the event, and passes on each it completes.
func (s *sseReply) take(b []byte) {
	for len(b) > 0 {
		if s.cr && b[0] == '\n' { // the rest of a CR LF
			s.cr = false
			if len(s.event) == 0 {
				s.out = append(s.out, '\n')
			} else {
				s.event = append(s.event, '\n')
			}
			b = b[1:]
			continue
		}
		s.cr = false
		seg, ends := b, false
		i := bytes.IndexAny(b, "\r\n")
		if i >= 0 {
			seg, ends = b[:i+1], true
		}
		b = b[len(seg):]
		blank := ends && i == 0 && s.line == 0
		if ends {
			s.cr, s.line = seg[i] == '\r', 0
		} else {
			s.line += len(seg)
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

// flush passes on the event, rewritten if it answers a call with a task.
func (s *sseReply) flush() {
	event := s.event
	s.event = nil
	var name string
	var data []byte
	hasData := false
	for rest := event; len(rest) > 0; {
		var line []byte
		line, _, rest = cutLine(rest)
		field, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		switch string(field) {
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
	if len(data) == 0 || (name != "" && name != "message") || !json.Valid(data) {
		s.out = append(s.out, event...)
		return
	}
	msg, changed := s.rt.rewrite(data)
	if !changed {
		s.out = append(s.out, event...)
		return
	}
	// The message goes as one data line where the first was, ended as that
	// one was; the other lines stay.
	written := false
	for rest := event; len(rest) > 0; {
		var line, full []byte
		line, full, rest = cutLine(rest)
		if field, _, ok := bytes.Cut(line, []byte(":")); !ok || string(field) != "data" {
			s.out = append(s.out, full...)
		} else if !written {
			s.out = append(append(append(s.out, "data: "...), msg...), full[len(line):]...)
			written = true
		}
	}
}

// cutLine splits the first line off b: the line, the line with its ending,
// and what follows.
func cutLine(b []byte) (line, full, rest []byte) {
	i := bytes.IndexAny(b, "\r\n")
	if i < 0 {
		return b, b, nil
	}
	end := i + 1
	if b[i] == '\r' && end < len(b) && b[end] == '\n' {
		end++
	}
	return b[:i], b[:end], b[end:]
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
