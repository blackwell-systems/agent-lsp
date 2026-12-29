package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// stdioSession runs an initialized server on the stdio transport.
type stdioSession struct {
	in    io.WriteCloser
	lines chan string // closed when the session ends
	n     int
}

func newStdioSession(t testing.TB, version string) *stdioSession {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	server := mcp.NewServer(&mcp.Implementation{Name: "t", Version: "0"}, nil)
	go func() {
		_ = server.Run(ctx, newStdioTransport(inR, outW))
		outW.Close()
	}()
	s := &stdioSession{in: inW, lines: make(chan string, 100)}
	go func() {
		defer close(s.lines)
		sc := bufio.NewScanner(outR)
		sc.Buffer(nil, 1<<24)
		for sc.Scan() {
			s.lines <- sc.Text()
		}
	}()
	t.Cleanup(func() { cancel(); inW.Close(); outR.Close() })
	s.send(t, `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{"protocolVersion":"`+version+`","capabilities":{},"clientInfo":{"name":"c","version":"0"}}}`+"\n")
	if got, _ := s.next(); !strings.Contains(got, `"id":"init"`) {
		t.Fatalf("initialize: %q", got)
	}
	s.send(t, `{"jsonrpc":"2.0","method":"notifications/initialized"}`+"\n")
	// The SDK sets the protocol version while handling that, without a lock,
	// and reads it when a batch arrives.
	s.ping(t)
	return s
}

func (s *stdioSession) send(t testing.TB, data string) {
	t.Helper()
	if _, err := io.WriteString(s.in, data); err != nil {
		t.Fatalf("the session ended: %v", err)
	}
}

func (s *stdioSession) next() (string, bool) {
	select {
	case l, ok := <-s.lines:
		return l, ok
	case <-time.After(10 * time.Second):
		return "", false
	}
}

// ping checks that the server still answers, and returns what it sent before.
func (s *stdioSession) ping(t testing.TB) (before []string) {
	t.Helper()
	s.n++
	id := fmt.Sprintf(`"alive-%d"`, s.n)
	s.send(t, `{"jsonrpc":"2.0","id":`+id+`,"method":"ping"}`+"\n")
	for {
		l, ok := s.next()
		if !ok {
			t.Fatal("the server no longer answers")
		}
		if strings.Contains(l, `"id":`+id) {
			return before
		}
		before = append(before, l)
	}
}

func TestStdioTransport_SurvivesBadMessages(t *testing.T) {
	s := newStdioSession(t, "2025-06-18")
	for _, c := range []struct {
		name, line string
		code       int
		id         string
	}{
		{"not JSON", "this is not json", -32700, "null"},
		{"truncated", `{"jsonrpc":"2.0","id":5,`, -32700, "null"},
		{"NUL bytes", "\x00\x00", -32700, "null"},
		{"not UTF-8", "\xff\xfe", -32700, "null"},
		{"two on a line", `{"jsonrpc":"2.0","id":5,"method":"ping"}{"jsonrpc":"2.0","id":6,"method":"ping"}`, -32700, "null"},
		{"too deep", strings.Repeat("[", 20000), -32700, "null"},
		{"number", "123", -32600, "null"},
		{"null", "null", -32600, "null"},
		{"empty object", "{}", -32600, "null"},
		{"empty batch", "[]", -32600, "null"},
		{"batch", `[{"jsonrpc":"2.0","id":5,"method":"ping"}]`, -32600, "null"},
		{"wrong version", `{"jsonrpc":"1.0","id":5,"method":"ping"}`, -32600, "5"},
		{"object as id", `{"jsonrpc":"2.0","id":{},"method":"ping"}`, -32600, "null"},
		{"blank", " \r", 0, ""},
	} {
		s.send(t, c.line+"\n")
		before := s.ping(t)
		if c.code == 0 {
			if len(before) != 0 {
				t.Errorf("%s: answered %q", c.name, before)
			}
			continue
		}
		if len(before) != 1 {
			t.Errorf("%s: %d replies, want 1: %q", c.name, len(before), before)
			continue
		}
		var got struct {
			ID    json.RawMessage `json:"id"`
			Error struct{ Code int }
		}
		if err := json.Unmarshal([]byte(before[0]), &got); err != nil || got.Error.Code != c.code || string(got.ID) != c.id {
			t.Errorf("%s: %s, want code %d for id %s", c.name, before[0], c.code, c.id)
		}
	}
}

// Batches exist up to protocol version 2025-03-26 and must keep working there.
func TestStdioTransport_BatchInOlderProtocol(t *testing.T) {
	s := newStdioSession(t, "2025-03-26")
	s.send(t, `[{"jsonrpc":"2.0","id":5,"method":"ping"},{"jsonrpc":"2.0","id":6,"method":"ping"}]`+"\n")
	got, _ := s.next()
	if !strings.HasPrefix(got, "[") || !strings.Contains(got, `"id":5`) || !strings.Contains(got, `"id":6`) {
		t.Errorf("batch answered with %q", got)
	}
	s.send(t, `[{"jsonrpc":"2.0","id":7,"method":"ping"},{"jsonrpc":"2.0","id":7,"method":"ping"}]`+"\n")
	if before := s.ping(t); len(before) != 1 || !strings.Contains(before[0], "-32600") {
		t.Errorf("duplicate id: %q", before)
	}
}

// The last message may come without a newline, and the end of input ends the
// session.
func TestStdioTransport_EndOfInput(t *testing.T) {
	s := newStdioSession(t, "2025-06-18")
	s.send(t, `{"jsonrpc":"2.0","id":5`)
	s.in.Close()
	if got, _ := s.next(); !strings.Contains(got, "-32700") {
		t.Errorf("unterminated line: %q", got)
	}
	if got, ok := s.next(); ok {
		t.Errorf("after the end of input: %q", got)
	}
}

// FuzzStdioTransport sends any bytes and requires the server to go on
// answering. Initialize is left out: a second one is the SDK's to judge.
func FuzzStdioTransport(f *testing.F) {
	for _, seed := range []string{
		"nope", `{"jsonrpc":"2.0","id":1`, "[]", "{}", "1\n2", `[{"jsonrpc":"2.0","id":1,"method":"ping"}]`,
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":[]}`, `{"jsonrpc":"2.0","id":1,"result":{}}`,
		`{"jsonrpc":"2.0","method":"notifications/cancelled","params":{"requestId":1}}`, "\r\n\x00", `{"jsonrpc":"2.0","id":1.5,"method":"ping"}`,
		`{"jsonrpc":"2.0","id":null,"method":"ping"}`, `{"jsonrpc":"2.0","ID":1,"Method":"ping","method":"x"}`,
	} {
		f.Add(seed, false)
		f.Add(seed, true)
	}
	f.Fuzz(func(t *testing.T, data string, older bool) {
		version := "2025-06-18"
		if older {
			version = "2025-03-26"
		}
		s := newStdioSession(t, version)
		s.send(t, data+"\n")
		s.ping(t)
	})
}
