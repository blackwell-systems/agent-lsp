package lsp

import (
	"context"
	"testing"
)

// A readiness wait cut short by the caller's context must not mark the
// workspace loaded: its progress tokens are still active and not stale, so
// IsWorkspaceLoaded would report true while indexing went on.
func TestWaitForWorkspaceReady_CancelledDoesNotMarkLoaded(t *testing.T) {
	c := NewLSPClient("unused", nil)
	c.progressMu.Lock()
	c.progressTokens["indexing"] = struct{}{}
	c.progressMu.Unlock()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c.waitForWorkspaceReady(ctx)
	if c.IsWorkspaceLoaded() {
		t.Fatal("workspace reported loaded after a cancelled wait with indexing still active")
	}
}
