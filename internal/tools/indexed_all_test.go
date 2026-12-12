package tools

import (
	"strings"
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// find_symbol's answer comes from every server; it is indexed only when all
// of them are.
func TestAppendIndexedFieldAll(t *testing.T) {
	ready := lsp.NewLSPClient("a", nil)
	ready.MarkInitializedForTest()
	ready.MarkWorkspaceLoadedForTest()
	indexing := lsp.NewLSPClient("b", nil)
	indexing.MarkInitializedForTest()

	r := AppendIndexedFieldAll(types.TextResult(`{"symbols":[]}`), []*lsp.LSPClient{ready, indexing})
	if !strings.Contains(r.Content[0].Text, `"indexed":false`) {
		t.Errorf("one server still indexing: %s", r.Content[0].Text)
	}
	r = AppendIndexedFieldAll(types.TextResult(`{"symbols":[]}`), []*lsp.LSPClient{ready})
	if !strings.Contains(r.Content[0].Text, `"indexed":true`) {
		t.Errorf("all indexed: %s", r.Content[0].Text)
	}
}
