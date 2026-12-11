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
	// Roots first: cleanups run last-registered first, so the servers are
	// shut down before their roots are removed (Windows refuses to remove
	// a directory a running process uses).
	rootA, rootB := t.TempDir(), t.TempDir()
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	if err := m.StartAll(ctx, rootA); err != nil {
		t.Fatal(err)
	}
	first := m.DefaultClient()
	if got, _ := settingsAt(first.settings, "fake.on"); got != true {
		t.Fatalf("the entry's settings did not reach its client: %v", first.settings)
	}
	if err := m.StartAll(ctx, rootB); err != nil {
		t.Fatal(err)
	}
	if m.DefaultClient() == first {
		t.Fatal("StartAll kept the previous client")
	}
	if !processExited(first) {
		t.Fatal("StartAll left the previous server running")
	}
}

// Auto-detect makes separate entries that share a binary (typescript and
// javascript use typescript-language-server, c and cpp use clangd). Starting
// and re-rooting must keep a live server for each of them.
func TestStartAll_SharedBinaryEntriesKeepTheirServers(t *testing.T) {
	t.Setenv("AGENT_LSP_DISABLE_WATCHER", "1")
	t.Setenv("AGENT_LSP_FAKE_SERVER", "1")
	cmd := []string{os.Args[0], "-test.run=^TestHelperFakeLSPServer$"}
	m := NewMultiServerManager([]config.ServerEntry{
		{LanguageID: "typescript", Extensions: []string{"ts"}, Command: cmd},
		{LanguageID: "javascript", Extensions: []string{"js"}, Command: cmd},
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	root := t.TempDir() // before the Shutdown cleanup, as above
	t.Cleanup(func() { _ = m.Shutdown(context.Background()) })
	for i := 0; i < 2; i++ {
		if err := m.StartAll(ctx, root); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	for _, f := range []string{"/x/a.ts", "/x/a.js"} {
		c := m.ClientForFile(f)
		if c == nil {
			t.Fatalf("%s: no client", f)
		}
		c.mu.Lock()
		dead := c.exited || c.cmd == nil
		c.mu.Unlock()
		if dead {
			t.Errorf("%s: its server is not running", f)
		}
	}
}
