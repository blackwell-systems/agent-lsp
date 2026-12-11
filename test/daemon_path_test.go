package main_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestDaemonPathDiagnostics drives the path agents take for Python: start_lsp
// with language_id, which runs the server in a daemon broker. Pushed
// diagnostics never reached agent-lsp on that path (#90), and pull-only
// servers were never asked (#88); the multi-language tests start without
// language_id and so never ran it.
func TestDaemonPathDiagnostics(t *testing.T) {
	pyright, err := exec.LookPath("pyright-langserver")
	if err != nil {
		skipOrFailInCI(t, "pyright-langserver not installed")
		return
	}
	// A short HOME keeps the daemon's unix socket path under the length limit,
	// and keeps this test's daemon apart from any real one.
	home, err := os.MkdirTemp("/tmp", "alh")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { stopDaemons(home); os.RemoveAll(home) })

	ws := t.TempDir()
	file := filepath.Join(ws, "bad.py")
	if err := os.WriteFile(file, []byte("count: int = \"not a number\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg := filepath.Join(ws, "agent-lsp.json")
	conf, _ := json.Marshal(map[string]any{"servers": []any{map[string]any{
		"language_id": "python", "extensions": []string{"py"}, "command": []string{pyright, "--stdio"},
	}}})
	if err := os.WriteFile(cfg, conf, 0o644); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.Command(getMultilangBinary(t), "--config", cfg)
	cmd.Env = append(os.Environ(), "HOME="+home, "AGENT_LSP_OUTPUT_FORMAT=json")
	session, err := mcp.NewClient(&mcp.Implementation{Name: "daemon-path-test", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	call := func(name string, args map[string]any) string {
		t.Helper()
		r, err := callTool(ctx, session, name, args)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		text, _ := textFromResult(r)
		return text
	}

	if out := call("start_lsp", map[string]any{"root_dir": ws, "language_id": "python"}); !strings.Contains(out, "started") {
		t.Fatalf("start_lsp: %s", out)
	}
	if entries, _ := filepath.Glob(filepath.Join(home, ".cache", "agent-lsp", "daemons", "*", "daemon.json")); len(entries) == 0 {
		t.Fatal("start_lsp with language_id python did not run a daemon broker; this test would not cover the daemon path")
	}
	call("open_document", map[string]any{"file_path": file})

	for _, args := range []map[string]any{{"file_path": file}, {}} {
		start := time.Now()
		out := call("get_diagnostics", args)
		if !strings.Contains(out, "not assignable") && !strings.Contains(out, "is incompatible") {
			t.Errorf("get_diagnostics %v: the type error was not reported through the daemon: %s", args, out)
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("get_diagnostics %v took %s; pushed diagnostics should arrive promptly", args, d.Round(time.Millisecond))
		}
	}
}

// stopDaemons stops every daemon broker registered under home.
func stopDaemons(home string) {
	files, _ := filepath.Glob(filepath.Join(home, ".cache", "agent-lsp", "daemons", "*", "daemon.json"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var info struct {
			PID int `json:"pid"`
		}
		if json.Unmarshal(data, &info) == nil && info.PID > 0 {
			// SIGTERM lets the broker stop its server; Windows has no
			// SIGTERM, so it is killed there.
			if p, err := os.FindProcess(info.PID); err == nil && p.Signal(syscall.SIGTERM) != nil {
				_ = p.Kill()
			}
		}
	}
}
