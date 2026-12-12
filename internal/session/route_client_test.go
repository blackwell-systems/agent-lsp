package session

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// extResolver routes .h files to one client and everything else to another,
// like a multi-server setup where the session's language name ("cpp-header",
// "csharp") matched no extension and fell back to the default server.
type extResolver struct{ header, other *lsp.LSPClient }

func (r *extResolver) ClientForFile(p string) *lsp.LSPClient {
	if filepath.Ext(p) == ".h" {
		return r.header
	}
	return r.other
}
func (r *extResolver) DefaultClient() *lsp.LSPClient       { return r.other }
func (r *extResolver) AllClients() []*lsp.LSPClient        { return []*lsp.LSPClient{r.header, r.other} }
func (r *extResolver) Shutdown(ctx context.Context) error { return nil }

func TestRouteSessionClient(t *testing.T) {
	header, other := lsp.NewLSPClient("clangd", nil), lsp.NewLSPClient("gopls", nil)
	m := NewSessionManager(&extResolver{header: header, other: other})
	s := &SimulationSession{Client: other, Baselines: map[string]DiagnosticsSnapshot{}}

	// Before any edit: the file's owner replaces the guessed default.
	if err := m.routeSessionClient(s, "/w/a.h"); err != nil || s.Client != header {
		t.Fatalf("first edit to a.h: err=%v, client switched=%v", err, s.Client == header)
	}
	// After an edit: a file owned by another server is refused.
	s.Baselines["file:///w/a.h"] = DiagnosticsSnapshot{Diagnostics: []types.LSPDiagnostic{}}
	if err := m.routeSessionClient(s, "/w/main.go"); err == nil || !strings.Contains(err.Error(), "different language server") {
		t.Fatalf("edit to a file another server owns: want a refusal, got %v", err)
	}
	// The same server's files are fine.
	if err := m.routeSessionClient(s, "/w/b.h"); err != nil {
		t.Fatalf("edit to b.h: %v", err)
	}
}
