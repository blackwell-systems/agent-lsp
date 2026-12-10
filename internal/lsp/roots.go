package lsp

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
)

// One server process per workspace root and server binary.
//
// start_lsp, auto-init, StartAll and the single-server start path each create
// a fresh client, and a client that one of them replaces is not always shut
// down by its caller. A language server holds its whole workspace in memory
// (rust-analyzer: 1-2 GB for a mid-sized Cargo workspace), so every server
// left behind on a re-root is memory lost until agent-lsp exits. The registry
// below makes the rule hold at the one place every subprocess is spawned
// (LSPClient.start): starting a server for a root that already has a live
// server of the same binary from this agent-lsp first shuts the older one
// down. Servers on other roots, other binaries, daemons and passive
// connections are not touched.

// sameRootShutdownTimeout bounds the graceful shutdown of a replaced server;
// Shutdown force-kills it when it does not exit in time.
const sameRootShutdownTimeout = 10 * time.Second

var (
	liveRootsMu sync.Mutex
	liveRoots   = map[string]*LSPClient{}
)

// rootKey identifies the server a client runs: its workspace root (cleaned,
// symlinks resolved) and its binary.
func rootKey(rootDir, serverPath string) string {
	root := filepath.Clean(rootDir)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	return root + "\x00" + serverPath
}

// claimRoot registers c as the live server for its root and binary, and shuts
// down the server that held them before, if any. Called by start() before the
// new process is spawned, so the old one's memory is given back first.
func (c *LSPClient) claimRoot() {
	if c.rootDir == "" {
		return
	}
	key := rootKey(c.rootDir, c.serverPath)
	liveRootsMu.Lock()
	old := liveRoots[key]
	liveRoots[key] = c
	liveRootsMu.Unlock()
	if old == nil || old == c {
		return
	}
	logging.Log(logging.LevelInfo, fmt.Sprintf("one server per root: shutting down the previous %s for %s", c.serverPath, c.rootDir))
	ctx, cancel := context.WithTimeout(context.Background(), sameRootShutdownTimeout)
	defer cancel()
	if err := old.Shutdown(ctx); err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("one server per root: shutdown of previous server: %v", err))
	}
}

// releaseRoot drops c from the registry once its process has exited, unless
// a newer client already holds the root.
func (c *LSPClient) releaseRoot() {
	if c.rootDir == "" {
		return
	}
	key := rootKey(c.rootDir, c.serverPath)
	liveRootsMu.Lock()
	if liveRoots[key] == c {
		delete(liveRoots, key)
	}
	liveRootsMu.Unlock()
}
