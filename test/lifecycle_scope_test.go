package main_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestLifecycleScopeKeepsUserConfig calls start_lsp with one scope and then
// another in a project with its own pyrightconfig.json. The second call moved
// the first one's generated config over the backup of the user's file.
func TestLifecycleScopeKeepsUserConfig(t *testing.T) {
	pyright, err := exec.LookPath("pyright-langserver")
	if err != nil {
		skipOrFailInCI(t, "pyright-langserver not installed")
		return
	}
	for _, tt := range []struct {
		name string
		args []string
		// userFile holds the user's config once agent-lsp has exited. A
		// daemon keeps running with its scope, so there it stays backed up
		// until the daemon stops.
		userFile string
	}{
		{"direct", []string{"python", pyright, "--stdio"}, "pyrightconfig.json"},
		{"daemon", []string{"python:" + pyright + ",--stdio", "go:gopls"}, "pyrightconfig.json.agent-lsp-backup"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			// Short, for the daemon's unix socket path (see TestDaemonPathDiagnostics).
			home, err := os.MkdirTemp("/tmp", "als")
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { stopDaemons(home); os.RemoveAll(home) })

			ws := t.TempDir()
			for _, pkg := range []string{"a", "b"} {
				if err := os.Mkdir(filepath.Join(ws, pkg), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(ws, pkg, "m.py"), []byte("x = 1\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			const userConfig = `{"include": ["a", "b"], "strict": ["a"]}`
			configPath := filepath.Join(ws, "pyrightconfig.json")
			if err := os.WriteFile(configPath, []byte(userConfig), 0o644); err != nil {
				t.Fatal(err)
			}

			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			cmd := exec.Command(getMultilangBinary(t), tt.args...)
			cmd.Env = append(os.Environ(), "HOME="+home)
			session, err := mcp.NewClient(&mcp.Implementation{Name: "scope-test", Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer session.Close()

			// The second call names the same root through a symlink.
			alias := filepath.Join(t.TempDir(), "alias")
			if err := os.Symlink(ws, alias); err != nil {
				t.Skipf("symlinks unavailable: %v", err)
			}
			for _, call := range [][2]string{{"a", ws}, {"b", alias}} {
				scope, root := call[0], call[1]
				res, err := callTool(ctx, session, "start_lsp", map[string]any{"root_dir": root, "language_id": "python", "scope": scope})
				if err != nil {
					t.Fatal(err)
				}
				if res.IsError {
					t.Fatalf("start_lsp scope %s: %s", scope, resultErrorText(res))
				}
				got, err := os.ReadFile(configPath)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(got), `"`+scope+`"`) || strings.Contains(string(got), "strict") {
					t.Errorf("after start_lsp scope %s the config is %s", scope, got)
				}
			}

			session.Close()
			got, err := os.ReadFile(filepath.Join(ws, tt.userFile))
			if err != nil {
				t.Fatalf("the user's config is gone: %v", err)
			}
			if string(got) != userConfig {
				t.Errorf("%s = %s, want the user's %s", tt.userFile, got, userConfig)
			}

			stop := exec.Command(getMultilangBinary(t), "daemon-stop", "--all")
			stop.Env = cmd.Env
			if out, err := stop.CombinedOutput(); err != nil {
				t.Fatalf("daemon-stop: %v: %s", err, out)
			}
			if got, err := os.ReadFile(configPath); err != nil || string(got) != userConfig {
				t.Errorf("with no daemon left the config is %s, %v; want the user's %s", got, err, userConfig)
			}
		})
	}
}
