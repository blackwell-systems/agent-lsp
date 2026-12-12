package session

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

type oneClientResolver struct{ c *lsp.LSPClient }

func (r oneClientResolver) ClientForFile(string) *lsp.LSPClient { return r.c }
func (r oneClientResolver) DefaultClient() *lsp.LSPClient       { return r.c }
func (r oneClientResolver) AllClients() []*lsp.LSPClient        { return []*lsp.LSPClient{r.c} }
func (r oneClientResolver) Shutdown(ctx context.Context) error  { return nil }

// TestEvaluate_WorkspaceScopeSeesBrokenCallerInOtherOpenFile: changing a
// function's signature breaks its caller in another file. File scope checks
// only the edited file; workspace scope must report the caller's new error,
// naming its file.
func TestEvaluate_WorkspaceScopeSeesBrokenCallerInOtherOpenFile(t *testing.T) {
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
	lib := write("lib.go", "package x\n\nfunc F(a int) int { return a }\n")
	caller := write("caller.go", "package x\n\nvar V = F(1)\n")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := lsp.NewLSPClient(gopls, nil)
	if err := client.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())
	client.WaitForWorkspaceReadyTimeout(ctx, 30*time.Second)
	for _, p := range []string{lib, caller} {
		data, _ := os.ReadFile(p)
		if err := client.OpenDocument(ctx, lsp.PathToFileURI(p), string(data), "go"); err != nil {
			t.Fatal(err)
		}
	}

	m := NewSessionManager(oneClientResolver{client})
	run := func(scope string) *EvaluationResult {
		id, err := m.CreateSession(ctx, dir, "go")
		if err != nil {
			t.Fatal(err)
		}
		defer m.Destroy(ctx, id)
		// "func F(a int)" -> "func F(a, b int)": V = F(1) no longer compiles.
		rng := types.Range{Start: types.Position{Line: 2, Character: 7}, End: types.Position{Line: 2, Character: 12}}
		if _, err := m.ApplyEdit(ctx, id, lsp.PathToFileURI(lib), rng, "a, b int"); err != nil {
			t.Fatal(err)
		}
		r, err := m.Evaluate(ctx, id, scope, 0)
		if err != nil {
			t.Fatal(err)
		}
		_ = m.Discard(ctx, id)
		return r
	}

	ws := run("workspace")
	found := false
	for _, e := range ws.ErrorsIntroduced {
		if strings.HasSuffix(e.File, "caller.go") {
			found = true
		}
	}
	if !found || ws.NetDelta <= 0 {
		t.Fatalf("workspace scope: want an error introduced in caller.go, got %+v", ws)
	}
}
