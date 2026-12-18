package tools

import (
	"context"
	"strings"
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
)

// TestRequireCapability_RefusesInsteadOfEmpty: a server without
// implementationProvider used to give go_to_implementation an empty success,
// which reads as "no implementations".
func TestRequireCapability_RefusesInsteadOfEmpty(t *testing.T) {
	c := lsp.NewLSPClient("/bin/echo", nil)
	c.MarkInitializedForTest()
	r, err := HandleGoToImplementation(context.Background(), c, map[string]any{"file_path": "/x/a.go", "line": 1, "column": 1})
	if err != nil {
		t.Fatal(err)
	}
	if !r.IsError || !strings.Contains(resultText(r), "does not support go to implementation") {
		t.Fatalf("want a refusal naming the missing capability, got isError=%v %s", r.IsError, resultText(r))
	}

	c.SetCapabilityForTest("implementationProvider", true)
	if _, ok := requireCapability(context.Background(), c, "implementationProvider", "go to implementation"); !ok {
		t.Fatal("refused although the capability is declared")
	}
}
