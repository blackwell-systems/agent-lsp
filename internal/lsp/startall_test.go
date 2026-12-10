package lsp

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/config"
)

func processExited(c *LSPClient) bool {
	c.mu.Lock()
	done := c.procDone
	c.mu.Unlock()
	if done == nil {
		return true
	}
	select {
	case <-done:
		return true
	case <-time.After(5 * time.Second):
		return false
	}
}

func shutdownAll(t *testing.T, clients ...*LSPClient) {
	t.Cleanup(func() {
		for _, c := range clients {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = c.Shutdown(ctx)
			cancel()
		}
	})
}

// StartAll on a new root replaces the clients it started before, and shuts
// them down: before, it dropped them while their processes kept running.
func TestStartAll_ShutsDownPreviousClients(t *testing.T) {
	t.Setenv("AGENT_LSP_DISABLE_WATCHER", "1")
	t.Setenv("AGENT_LSP_FAKE_SERVER", "1")
	m := NewMultiServerManager([]config.ServerEntry{{
		Extensions: []string{"fake"},
		Command:    []string{os.Args[0], "-test.run=^TestHelperFakeLSPServer$"},
		Settings:   map[string]any{"fake": map[string]any{"on": true}},
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	if err := m.StartAll(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	first := m.DefaultClient()
	if got, _ := settingsAt(first.settings, "fake.on"); got != true {
		t.Fatalf("the entry's settings did not reach its client: %v", first.settings)
	}
	if err := m.StartAll(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if m.DefaultClient() == first {
		t.Fatal("StartAll kept the previous client")
	}
	if !processExited(first) {
		t.Fatal("StartAll left the previous server running")
	}
}
