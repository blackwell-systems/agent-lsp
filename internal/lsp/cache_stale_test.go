package lsp

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// TestSymbolRefCache_StaleAfterOtherFileChanges: an entry is checked only
// against the file that declares its symbol, so a caller added in another
// file (here, while the cache was closed) must still make the entry go.
func TestSymbolRefCache_StaleAfterOtherFileChanges(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	root := t.TempDir()
	decl := filepath.Join(root, "lib.go")
	if err := os.WriteFile(decl, []byte("package x\n\nfunc F() {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-time.Hour)
	_ = os.Chtimes(decl, old, old)

	c := NewSymbolRefCache(root)
	if c == nil {
		t.Skip("sqlite cache unavailable")
	}
	c.Put(decl, "F", 3, []types.Location{{URI: "file:///x/lib.go"}})
	if c.Get(decl, "F", 3) == nil {
		t.Fatal("entry not cached")
	}
	c.db.Close()

	// Another file gains a caller after the entry was written.
	caller := filepath.Join(root, "main.go")
	if err := os.WriteFile(caller, []byte("package x\n\nfunc g() { F() }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(time.Hour)
	_ = os.Chtimes(caller, future, future)

	c = NewSymbolRefCache(root)
	defer c.db.Close()
	if c.Get(decl, "F", 3) != nil {
		t.Fatal("stale entry served after another file changed")
	}

	// Within a session the watcher clears everything on any change.
	c.Put(decl, "F", 3, []types.Location{{URI: "file:///x/lib.go"}})
	c.InvalidateAll()
	if c.Get(decl, "F", 3) != nil {
		t.Fatal("InvalidateAll left an entry")
	}
}
