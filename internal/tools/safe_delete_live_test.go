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

// TestSafeDeleteSymbol_NotesOtherFileMentions: a symbol whose name another
// file mentions (a comment here, which gopls rightly does not count) is
// deleted, with a note naming that file so a reference the server missed can
// be caught.
func TestSafeDeleteSymbol_NotesOtherFileMentions(t *testing.T) {
	gopls, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not found")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	write := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}
	write("go.mod", "module x\n\ngo 1.21\n")
	lib := write("lib.go", "package x\n\nfunc Unused() int { return 1 }\n\nfunc Mentioned() int { return 2 }\n")
	write("notes.go", "package x\n\n// Mentioned used to be called from here.\nvar _ = 0\n")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := lsp.NewLSPClient(gopls, nil)
	if err := client.Initialize(ctx, dir); err != nil {
		t.Fatalf("initialize gopls: %v", err)
	}
	defer client.Shutdown(context.Background())
	client.WaitForWorkspaceReadyTimeout(ctx, 30*time.Second)

	r, _ := HandleSafeDeleteSymbol(ctx, client, map[string]any{"file_path": lib, "symbol_path": "Mentioned"})
	if r.IsError || !strings.Contains(resultText(r), "notes.go") {
		t.Fatalf("deleting a symbol another file mentions: want it deleted with a note naming notes.go, got %s", resultText(r))
	}

	r, _ = HandleSafeDeleteSymbol(ctx, client, map[string]any{"file_path": lib, "symbol_path": "Unused"})
	if r.IsError {
		t.Fatalf("deleting an unused symbol: %s", resultText(r))
	}
	if data, _ := os.ReadFile(lib); strings.Contains(string(data), "func Unused") {
		t.Fatal("Unused was not deleted")
	}
}
