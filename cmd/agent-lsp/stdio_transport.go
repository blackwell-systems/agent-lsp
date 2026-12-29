package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// newStdioTransport is mcp.StdioTransport, except that a message that cannot
// be read is answered with an error instead of ending the session (issue #14).
//
// The SDK decodes stdin as one JSON stream. After a syntax error it cannot find
// the next message, and it gives up on JSON that is not a message as well, so
// one bad line shut the server down with every language server behind it. Here
// each line is checked first and only messages the SDK accepts reach it. The
// fix is proposed upstream in modelcontextprotocol/go-sdk#1210; this can go
// once a release has it.
func newStdioTransport(in io.ReadCloser, out io.Writer) mcp.Transport {
	w := &lineWriter{w: out}
	return &mcp.IOTransport{Reader: &messageFilter{in: in, r: bufio.NewReader(in), replies: w}, Writer: w}
}

// lineWriter serializes the SDK's messages and the filter's replies. Both write
// a whole line per call.
type lineWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lineWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// Close leaves stdout open, as mcp.StdioTransport does.
func (l *lineWriter) Close() error { return nil }

// messageFilter passes on the lines that hold a JSON-RPC message and answers
// the others. It is read by one goroutine.
type messageFilter struct {
	in      io.Closer
	r       *bufio.Reader
	replies io.Writer
	pending []byte
	err     error
	// batches is whether the client asked for a protocol version that has
	// JSON-RPC batches; 2025-06-18 removed them.
	batches bool
}

func (f *messageFilter) Close() error { return f.in.Close() }

func (f *messageFilter) Read(p []byte) (int, error) {
	for len(f.pending) == 0 {
		if f.err != nil {
			return 0, f.err
		}
		line, err := f.r.ReadBytes('\n')
		f.err = err // the last line may lack its newline
		if line = bytes.TrimSpace(line); len(line) == 0 {
			continue
		}
		if code, id, reason := f.check(line); code != 0 {
			f.reply(code, id, reason)
			continue
		}
		f.pending = append(line, '\n')
	}
	n := copy(p, f.pending)
	f.pending = f.pending[n:]
	return n, nil
}

// check returns a zero code for a line the SDK can take. Otherwise it returns
// the JSON-RPC error for it, with the id of the request when that is known.
func (f *messageFilter) check(line []byte) (code int64, id json.RawMessage, reason string) {
	if !json.Valid(line) {
		return jsonrpc.CodeParseError, nil, "parse error: the line is not valid JSON (one message per line)"
	}
	if line[0] == '[' {
		var batch []json.RawMessage
		if !f.batches || json.Unmarshal(line, &batch) != nil || len(batch) == 0 {
			return jsonrpc.CodeInvalidRequest, nil, "invalid request: JSON-RPC batches are not supported in this protocol version, or the batch is empty"
		}
		seen := map[string]bool{}
		for _, raw := range batch {
			msg, err := jsonrpc.DecodeMessage(raw)
			if err != nil {
				return jsonrpc.CodeInvalidRequest, nil, "invalid request in batch: " + err.Error()
			}
			if req, ok := msg.(*jsonrpc.Request); ok && req.IsCall() {
				key, _ := json.Marshal(req.ID.Raw())
				if seen[string(key)] {
					return jsonrpc.CodeInvalidRequest, nil, "invalid request: an id is used twice in the batch"
				}
				seen[string(key)] = true
			}
		}
		return 0, nil, ""
	}
	msg, err := jsonrpc.DecodeMessage(line)
	if err != nil {
		return jsonrpc.CodeInvalidRequest, requestID(line), "invalid request: " + err.Error()
	}
	if req, ok := msg.(*jsonrpc.Request); ok && req.Method == "initialize" {
		var params struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		_ = json.Unmarshal(req.Params, &params)
		f.batches = params.ProtocolVersion == "2025-03-26" || params.ProtocolVersion == "2024-11-05"
	}
	return 0, nil, ""
}

// requestID returns the id of a line that is meant as a request, or nil. A
// broken response is not answered under its id: that id is one of ours.
func requestID(line []byte) json.RawMessage {
	var msg map[string]json.RawMessage
	if json.Unmarshal(line, &msg) != nil || msg["method"] == nil {
		return nil
	}
	if id := msg["id"]; len(id) > 0 && (id[0] == '"' || id[0] == '-' || id[0] >= '0' && id[0] <= '9') {
		return id
	}
	return nil
}

func (f *messageFilter) reply(code int64, id json.RawMessage, reason string) {
	if id == nil {
		id = json.RawMessage("null")
	}
	b, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": reason},
	})
	if err == nil {
		_, _ = f.replies.Write(append(b, '\n'))
	}
}
