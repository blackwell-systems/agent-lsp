package lsp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// TestWaitForWorkspaceReadyTimeout_ReportsFinished: start_lsp with
// ready_timeout_seconds builds its answer from this result. A wait that saw
// indexing finish must report it and mark the workspace loaded, or start_lsp
// said "still indexing" on every call.
func TestWaitForWorkspaceReadyTimeout_ReportsFinished(t *testing.T) {
	gopls, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not found")
	}
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n\ngo 1.21\n"), 0o644)
	_ = os.WriteFile(filepath.Join(dir, "a.go"), []byte("package x\n"), 0o644)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := NewLSPClient(gopls, nil)
	if err := c.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	if !c.WaitForWorkspaceReadyTimeout(ctx, 30*time.Second) {
		t.Fatal("wait on a small module did not report indexing finished")
	}
	if !c.IsWorkspaceLoaded() {
		t.Fatal("workspace not marked loaded after a finished wait")
	}
}
