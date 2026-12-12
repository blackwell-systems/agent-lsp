package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
)

// TestDiagnosticsForAllOpenDocuments_ReportsExitedServer: a server that
// crashed still lists its open documents, and get_diagnostics without a file
// must say they were not checked instead of leaving them out.
func TestDiagnosticsForAllOpenDocuments_ReportsExitedServer(t *testing.T) {
	gopls, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not found")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n\ngo 1.21\n"), 0o644)
	src := filepath.Join(dir, "a.go")
	_ = os.WriteFile(src, []byte("package x\n"), 0o644)

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	c := lsp.NewLSPClient(gopls, nil)
	if err := c.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	defer c.Shutdown(context.Background())
	if err := c.OpenDocument(ctx, lsp.PathToFileURI(src), "package x\n", "go"); err != nil {
		t.Fatal(err)
	}
	c.KillProcessForTest()
	for deadline := time.Now().Add(10 * time.Second); c.ExitError() == nil; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("client never noticed the exit")
		}
	}

	r, err := diagnosticsForAllOpenDocuments(ctx, []*lsp.LSPClient{c}, map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if r == nil {
		t.Fatal("got no result: the exited server's documents were left out")
	}
	var text strings.Builder
	for _, item := range r.Content {
		text.WriteString(item.Text + "\n")
	}
	if !strings.Contains(text.String(), "Not checked") || !strings.Contains(text.String(), "## Server: gopls") {
		t.Fatalf("want a 'Not checked' section for gopls, got:\n%s", text.String())
	}
}
