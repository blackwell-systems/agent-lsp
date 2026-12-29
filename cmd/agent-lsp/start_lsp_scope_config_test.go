package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// TestStartLsp_FailedStartRestoresConfig scopes a server that cannot start.
// The generated config stayed in place of the user's.
func TestStartLsp_FailedStartRestoresConfig(t *testing.T) {
	root := t.TempDir()
	configPath := filepath.Join(root, "pyrightconfig.json")
	const userConfig = `{"custom": true}`
	if err := os.WriteFile(configPath, []byte(userConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	client := lsp.NewLSPClient(filepath.Join(root, "no-such-server"), nil)
	session := toolSessionWith(t, lsp.NewSingleServerManager(client))
	res, err := session.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "start_lsp",
		Arguments: map[string]any{"root_dir": root, "language_id": "python", "scope": "a"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError {
		t.Fatal("start_lsp succeeded without a server; this test would not cover a failed start")
	}
	got, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != userConfig {
		t.Errorf("config after a failed start = %s, want the user's %s", got, userConfig)
	}
}
