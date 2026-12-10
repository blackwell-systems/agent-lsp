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

// A second server started for a root this agent-lsp already serves with the
// same binary shuts the first one down: nothing else would, since the caller
// that replaced it holds the new client only.
func TestOneServerPerRoot_SameRootReplacesOlder(t *testing.T) {
	t.Setenv("AGENT_LSP_DISABLE_WATCHER", "1")
	root := t.TempDir()
	first := newFakeServerClient(t)
	second := newFakeServerClient(t)
	shutdownAll(t, first, second)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := first.Initialize(ctx, root); err != nil {
		t.Fatal(err)
	}
	if err := second.Initialize(ctx, root); err != nil {
		t.Fatal(err)
	}
	if !processExited(first) {
		t.Fatal("the first server for the root is still running after a second start on the same root")
	}
	second.mu.Lock()
	alive := !second.exited && second.cmd != nil
	second.mu.Unlock()
	if !alive {
		t.Fatal("the new server must keep running")
	}
	liveRootsMu.Lock()
	holder := liveRoots[rootKey(root, second.serverPath)]
	liveRootsMu.Unlock()
	if holder != second {
		t.Fatal("the registry must hold the newest server for the root")
	}
}

// Servers on different roots are left alone.
func TestOneServerPerRoot_OtherRootsKept(t *testing.T) {
	t.Setenv("AGENT_LSP_DISABLE_WATCHER", "1")
	a := newFakeServerClient(t)
	b := newFakeServerClient(t)
	shutdownAll(t, a, b)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := a.Initialize(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if err := b.Initialize(ctx, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	a.mu.Lock()
	exited := a.exited
	a.mu.Unlock()
	if exited {
		t.Fatal("a server on another root was shut down")
	}
}

// Restarting a client on its own root keeps it registered, and its exit
// leaves the registry empty for that root.
func TestOneServerPerRoot_RestartAndExit(t *testing.T) {
	t.Setenv("AGENT_LSP_DISABLE_WATCHER", "1")
	root := t.TempDir()
	c := newFakeServerClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := c.Initialize(ctx, root); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Restart(ctx, root); err != nil {
		t.Fatal(err)
	}
	key := rootKey(root, c.serverPath)
	liveRootsMu.Lock()
	holder := liveRoots[key]
	liveRootsMu.Unlock()
	if holder != c {
		t.Fatal("a restarted client must still hold its root")
	}
	if err := c.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	liveRootsMu.Lock()
	_, held := liveRoots[key]
	liveRootsMu.Unlock()
	if held {
		t.Fatal("a server that exited must leave the registry")
	}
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
