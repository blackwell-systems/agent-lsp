package lsp

import (
	"context"
	"testing"
)

// A server that publishes nothing for a document (and is not one that
// republishes unchanged diagnostics) settles at the deadline, and the detail
// must say the settle rested on silence.
func TestWaitForDiagnosticsSettledDetail_BySilence(t *testing.T) {
	c := NewLSPClient("pyright-langserver", nil)
	settled, silent, err := WaitForDiagnosticsSettledDetail(context.Background(), c, []string{"file:///x/a.py"}, nil, 700)
	if err != nil {
		t.Fatal(err)
	}
	if !settled || !silent {
		t.Fatalf("settled=%v bySilence=%v, want both true", settled, silent)
	}
}
