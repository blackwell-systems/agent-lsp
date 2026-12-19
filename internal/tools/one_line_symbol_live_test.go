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

// replace_symbol_body used to leave the body of a one-line function in place
// and insert the new text below it, and a short name was looked up at the first
// place its letters occur in the line, which for "func c()" is the keyword.
func TestOneLineAndShortNamedSymbols(t *testing.T) {
	gopls, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not found")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	file := filepath.Join(dir, "a.go")
	src := "package a\n\nfunc c() int { return 1 }\n\nvar V = c()\n"
	writeLean(t, filepath.Join(dir, "go.mod"), "module a\n\ngo 1.21\n")
	writeLean(t, file, src)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	client := lsp.NewLSPClient(gopls, nil)
	if err := client.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())
	client.WaitForWorkspaceReadyTimeout(ctx, 30*time.Second)

	r, err := HandleReplaceSymbolBody(ctx, client, map[string]any{"file_path": file, "symbol_path": "c", "new_body": "\treturn 2\n}"})
	if err != nil || !r.IsError || !strings.Contains(allText(r), "written on one line") {
		t.Errorf("replace: %v %s", err, allText(r))
	}
	r, err = HandleSafeDeleteSymbol(ctx, client, map[string]any{"file_path": file, "symbol_path": "c"})
	if err != nil || !r.IsError || !strings.Contains(allText(r), "1 references") {
		t.Errorf("delete: %v %s", err, allText(r))
	}
	if b, _ := os.ReadFile(file); string(b) != src {
		t.Errorf("the file was changed:\n%s", b)
	}
}
