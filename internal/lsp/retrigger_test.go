package lsp

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// retriggerServer answers each request method with errCode for the first
// failures attempts, then with result. It counts the attempts per method.
func retriggerServer(t *testing.T, errCode, failures int) (*LSPClient, *sync32) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	counts := &sync32{}
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		r := NewFrameReader(conn)
		for {
			raw, err := r.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
			}
			if json.Unmarshal(raw, &msg) != nil || len(msg.ID) == 0 {
				continue
			}
			n := counts.inc(msg.Method)
			var reply map[string]any
			if int(n) <= failures {
				reply = map[string]any{"jsonrpc": "2.0", "id": msg.ID, "error": map[string]any{"code": errCode, "message": "content modified"}}
			} else {
				reply = map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": map[string]any{"contents": "pub struct Person"}}
			}
			b, _ := json.Marshal(reply)
			if _, err := conn.Write(EncodeMessage(b)); err != nil {
				return
			}
		}
	}()
	c, err := NewPassiveClient(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Shutdown(context.Background()) })
	return c, counts
}

type sync32 struct {
	hover, command atomic.Int32
}

func (s *sync32) inc(method string) int32 {
	if method == "workspace/executeCommand" {
		return s.command.Add(1)
	}
	return s.hover.Add(1)
}

func TestSendRequest_RetriesContentModified(t *testing.T) {
	for _, code := range []int{-32801, -32802} {
		c, counts := retriggerServer(t, code, 2)
		res, err := c.sendRequest(context.Background(), "textDocument/hover", map[string]any{})
		if err != nil {
			t.Fatalf("code %d: %v", code, err)
		}
		if !strings.Contains(string(res), "Person") {
			t.Fatalf("code %d: result %s", code, res)
		}
		if got := counts.hover.Load(); got != 3 {
			t.Errorf("code %d: %d attempts, want 3", code, got)
		}
	}
}

func TestSendRequest_GivesUpAfterBoundedRetries(t *testing.T) {
	saved := retriggerDelays
	retriggerDelays = []time.Duration{time.Millisecond, time.Millisecond}
	defer func() { retriggerDelays = saved }()
	c, counts := retriggerServer(t, -32801, 100)
	if _, err := c.sendRequest(context.Background(), "textDocument/hover", map[string]any{}); !isRetriggerable(err) {
		t.Fatalf("err = %v, want the last content-modified error", err)
	}
	if got := counts.hover.Load(); got != 3 {
		t.Errorf("%d attempts, want 3 (one plus two retries)", got)
	}
}

func TestSendRequest_DoesNotRetryCommandsOrOtherErrors(t *testing.T) {
	c, counts := retriggerServer(t, -32801, 1)
	if _, err := c.sendRequest(context.Background(), "workspace/executeCommand", map[string]any{}); !isRetriggerable(err) {
		t.Fatalf("executeCommand: err = %v, want it returned unretried", err)
	}
	if got := counts.command.Load(); got != 1 {
		t.Errorf("executeCommand sent %d times, want 1", got)
	}
	c2, counts2 := retriggerServer(t, -32603, 1)
	if _, err := c2.sendRequest(context.Background(), "textDocument/hover", map[string]any{}); err == nil {
		t.Fatal("an internal error must be returned, not retried")
	}
	if got := counts2.hover.Load(); got != 1 {
		t.Errorf("internal error retried: %d attempts", got)
	}
}

// FsAutoComplete's "No check results found" (a file not type-checked yet) is
// retried like ContentModified.
func TestIsRetriggerable_FsAutoCompleteNoCheckResults(t *testing.T) {
	if !isRetriggerable(&RPCError{Code: -32603, Message: "No check results found for /x/a.fs"}) {
		t.Error("FsAutoComplete not-yet-checked answer is not retried")
	}
	if isRetriggerable(&RPCError{Code: -32603, Message: "boom"}) {
		t.Error("a plain internal error is retried")
	}
}
