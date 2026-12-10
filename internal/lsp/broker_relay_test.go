package lsp

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// The broker relays every publishDiagnostics notification's params unchanged,
// version included: clients check a document's freshness by that version.
func TestDiagnosticsRelay_ReceivesRawParams(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	registered := make(chan struct{})
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		<-registered
		b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": map[string]any{
			"uri": "file:///w/a.py", "version": 7, "diagnostics": []any{map[string]any{
				"range":    map[string]any{"start": map[string]any{"line": 0, "character": 0}, "end": map[string]any{"line": 0, "character": 1}},
				"severity": 1, "message": "bad",
			}},
		}})
		_, _ = conn.Write(EncodeMessage(b))
		time.Sleep(2 * time.Second)
	}()
	c, err := NewPassiveClient(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	got := make(chan json.RawMessage, 1)
	c.SetDiagnosticsRelay(func(p json.RawMessage) { got <- p })
	close(registered)
	select {
	case p := <-got:
		var params struct {
			URI     string `json:"uri"`
			Version int    `json:"version"`
		}
		if err := json.Unmarshal(p, &params); err != nil || params.URI != "file:///w/a.py" || params.Version != 7 {
			t.Fatalf("relayed params = %s", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the relay did not receive the notification")
	}
}

type recordingConn struct {
	net.Conn
	mu      sync.Mutex
	written strings.Builder
	block   chan struct{}
}

func (r *recordingConn) Write(p []byte) (int, error) {
	if r.block != nil {
		<-r.block
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.written.Write(p)
}
func (r *recordingConn) SetWriteDeadline(time.Time) error { return nil }
func (r *recordingConn) Close() error                     { return nil }

// Responses and relayed notifications go out in order through one writer.
func TestBrokerConn_WritesInOrder(t *testing.T) {
	rc := &recordingConn{}
	bc := newBrokerConn(rc)
	defer bc.close()
	bc.send([]byte(`{"id":1}`))
	bc.relay([]byte(`{"method":"x"}`))
	bc.send([]byte(`{"id":2}`))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		rc.mu.Lock()
		s := rc.written.String()
		rc.mu.Unlock()
		if strings.Contains(s, `{"id":2}`) {
			i1, ix, i2 := strings.Index(s, `{"id":1}`), strings.Index(s, `{"method":"x"}`), strings.Index(s, `{"id":2}`)
			if !(i1 < ix && ix < i2) {
				t.Fatalf("out of order: %q", s)
			}
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("messages were not written")
}

// A client that stops reading is disconnected by relay, which never waits:
// the broker's read loop from the language server must not stall on it.
func TestBrokerConn_RelayDropsStalledClient(t *testing.T) {
	rc := &recordingConn{block: make(chan struct{})}
	defer close(rc.block)
	bc := newBrokerConn(rc)
	done := make(chan struct{})
	go func() {
		for i := 0; i < brokerQueueSize+10; i++ {
			bc.relay([]byte(`{"method":"x"}`))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("relay blocked on a client that is not reading")
	}
	select {
	case <-bc.done:
	default:
		t.Fatal("a client whose queue overflowed must be disconnected")
	}
	if bc.send([]byte(`{"id":1}`)) {
		t.Error("send on a closed connection must report false")
	}
}
