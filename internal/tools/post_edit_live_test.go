package tools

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

// TestReplaceSymbolBody_ReportsVerifiedTypeError: an edit that introduces a
// type error must come back as errors_after: 1, verified. gopls pushes its
// diagnostics in stages, and an early stage without the type error used to be
// reported as a verified errors_after: 0.
func TestReplaceSymbolBody_ReportsVerifiedTypeError(t *testing.T) {
	gopls, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not found")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	_ = os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module x\n\ngo 1.21\n"), 0o644)
	src := filepath.Join(dir, "a.go")
	_ = os.WriteFile(src, []byte("package x\n\nfunc Count() int {\n\treturn 1\n}\n"), 0o644)

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := lsp.NewLSPClient(gopls, nil)
	if err := client.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())
	client.WaitForWorkspaceReadyTimeout(ctx, 30*time.Second)

	r, _ := HandleReplaceSymbolBody(ctx, client, map[string]any{
		"file_path": src, "symbol_path": "Count", "new_body": "\treturn \"one\"\n",
	})
	out := resultText(r)
	if r.IsError {
		t.Fatalf("replace_symbol_body: %s", out)
	}
	if !strings.Contains(out, "errors_after: 1") || strings.Contains(out, "unverified") {
		t.Fatalf("want a verified errors_after: 1 for a string returned as int, got: %s", out)
	}
}
