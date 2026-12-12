package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestHandleExploreSymbol_UncheckedCountsAreFlagged: a server without call
// hierarchy or references support used to give callers_count 0 and
// references.count 0 with no sign that nothing was checked.
func TestHandleExploreSymbol_UncheckedCountsAreFlagged(t *testing.T) {
	client := startFakeLSP(t, []string{"textDocument/hover"}, nil, false)
	dir := t.TempDir()
	client.SetRootDirForTest(dir)
	src := filepath.Join(dir, "a.go")
	if err := os.WriteFile(src, []byte("package x\n\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r, err := HandleExploreSymbol(context.Background(), client, map[string]any{
		"file_path": src, "line": 3, "column": 6, "language_id": "go",
	})
	if err != nil || r.IsError {
		t.Fatalf("explore: err=%v %s", err, contentText(r))
	}
	out := contentText(r)
	for _, want := range []string{"callers not checked", "references not checked", "does not mean none"} {
		if !strings.Contains(out, want) {
			t.Errorf("result does not say %q:\n%s", want, out)
		}
	}
}
