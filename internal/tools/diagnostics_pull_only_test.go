package tools

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/session"
)

// pullOnlyClient fakes a server like typescript-go (issue #88): it declares
// pull diagnostics, never publishes for the opened file, and answers
// textDocument/diagnostic with a full report.
func pullOnlyClient(t *testing.T, pullAnswers bool) (*lsp.LSPClient, string) {
	t.Helper()
	return pullOnlyClientFor(t, func(string) bool { return pullAnswers })
}

// pullOnlyClientFor is pullOnlyClient with a server that gives a full report
// only for a text answers accepts. It reports an error where a quoted string
// is assigned to the number.
func pullOnlyClientFor(t *testing.T, answers func(text string) bool) (*lsp.LSPClient, string) {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "a.ts")
	if err := os.WriteFile(path, []byte("const count: number = \"x\";\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		defer conn.Close()
		write := func(v any) bool {
			b, _ := json.Marshal(v)
			_, err := conn.Write(lsp.EncodeMessage(b))
			return err == nil
		}
		if !write(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "client/registerCapability",
			"params": map[string]any{"registrations": []map[string]any{{"id": "diag", "method": "textDocument/diagnostic"}}}}) {
			return
		}
		text := ""
		r := lsp.NewFrameReader(conn)
		for {
			raw, err := r.ReadMessage()
			if err != nil {
				return
			}
			var msg struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params struct {
					TextDocument struct {
						Text string `json:"text"`
					} `json:"textDocument"`
					ContentChanges []struct {
						Text string `json:"text"`
					} `json:"contentChanges"`
				} `json:"params"`
			}
			if json.Unmarshal(raw, &msg) != nil {
				return
			}
			switch msg.Method {
			case "textDocument/didOpen":
				text = msg.Params.TextDocument.Text
			case "textDocument/didChange":
				text = msg.Params.ContentChanges[0].Text
			}
			if len(msg.ID) == 0 || msg.Method == "" {
				continue
			}
			result := any(nil)
			if msg.Method == "textDocument/diagnostic" {
				if !answers(text) {
					result = map[string]any{"kind": "unchanged", "resultId": "x"}
				} else if !strings.Contains(text, "= \"") {
					result = map[string]any{"kind": "full", "items": []any{}}
				} else {
					result = map[string]any{"kind": "full", "items": []any{map[string]any{
						"range":    map[string]any{"start": map[string]any{"line": 0, "character": 6}, "end": map[string]any{"line": 0, "character": 11}},
						"severity": 1, "code": 2322, "source": "ts",
						"message": "Type 'string' is not assignable to type 'number'.",
					}}}
				}
			}
			if !write(map[string]any{"jsonrpc": "2.0", "id": msg.ID, "result": result}) {
				return
			}
		}
	}()
	client, err := lsp.NewPassiveClient(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	client.MarkInitializedForTest()
	client.SetRootDirForTest(root)
	t.Cleanup(func() { client.Shutdown(context.Background()) })
	for deadline := time.Now().Add(2 * time.Second); !client.SupportsPullDiagnostics(); {
		if time.Now().After(deadline) {
			t.Fatal("diagnosticProvider registration never arrived")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := client.OpenDocument(context.Background(), CreateFileURI(path), "const count: number = \"x\";\n", "typescript"); err != nil {
		t.Fatal(err)
	}
	return client, path
}

// A server that never pushes for the file is pulled after the short grace
// period instead of the full 25 s wait, and the pulled error is reported.
func TestGetDiagnostics_PullOnlyServerAnswersWithoutFullWait(t *testing.T) {
	client, path := pullOnlyClient(t, true)
	start := time.Now()
	res, err := HandleGetDiagnostics(context.Background(), client, map[string]any{"file_path": path})
	elapsed := time.Since(start)
	if err != nil || res.IsError {
		t.Fatalf("get_diagnostics: %v %v", err, res)
	}
	text := diagnosticsResultText(res)
	if !strings.Contains(text, "not assignable") {
		t.Fatalf("pulled diagnostic missing: %s", text)
	}
	if elapsed > (pushGraceMs+5000)*time.Millisecond {
		t.Errorf("took %s; a pull-only server should not wait the full %d ms", elapsed.Round(time.Millisecond), diagnosticsWaitMs)
	}
}

// When the pull gives no full report the file is still reported as unverified.
func TestGetDiagnostics_PullOnlyServerWithoutReportIsUnverified(t *testing.T) {
	client, path := pullOnlyClient(t, false)
	res, err := HandleGetDiagnostics(context.Background(), client, map[string]any{"file_path": path})
	if err != nil {
		t.Fatal(err)
	}
	text := diagnosticsResultText(res)
	if !strings.Contains(text, "does not confirm the file is clean") {
		t.Fatalf("expected an unverified result, got: %s", text)
	}
}

// The server's silence used to read as "no new errors", so safe_apply_edit
// wrote an edit with a type error (issue #88).
func TestSafeApplyEdit_PullOnlyServer(t *testing.T) {
	const clean, broken = "const count: number = 1;\n", "const count: number = \"x\";\n"
	for _, c := range []struct {
		name          string
		before, after string
		answers       func(text string) bool
		applied       bool
	}{
		{"edit adds an error", clean, broken, func(string) bool { return true }, false},
		{"clean edit", clean, "const count: number = 2;\n", func(string) bool { return true }, true},
		{"error was already there", broken, "const count: number = \"y\";\n", func(string) bool { return true }, true},
		{"no answer for the edit", clean, broken, func(text string) bool { return text == clean }, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			client, path := pullOnlyClientFor(t, c.answers)
			if err := os.WriteFile(path, []byte(c.before), 0o644); err != nil {
				t.Fatal(err)
			}
			mgr := session.NewSessionManager(&fakeResolver{client: client})
			res, err := HandleSafeApplyEdit(ContextWithOutputFormat(context.Background(), "json"), client, mgr, map[string]any{
				"file_path": path, "old_text": strings.TrimSpace(c.before), "new_text": strings.TrimSpace(c.after),
			})
			if err != nil {
				t.Fatal(err)
			}
			want := c.before
			if c.applied {
				want = c.after
			}
			if got, _ := os.ReadFile(path); string(got) != want {
				t.Errorf("file holds %q, want %q; result: %s", got, want, diagnosticsResultText(res))
			}
		})
	}
}
