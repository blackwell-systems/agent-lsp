package lsp

import (
	"errors"

	"github.com/blackwell-systems/agent-lsp/pkg/types"
)

// SubscribeToFileChanges registers a callback that is invoked whenever the
// auto-watcher detects file changes in the workspace. The callback receives
// the same batch of FileChangeEvent values sent to the language server via
// didChangeWatchedFiles. The returned function removes the callback.
func (c *LSPClient) SubscribeToFileChanges(cb func([]types.FileChangeEvent)) (unsubscribe func()) {
	sub := &fileChangeSub{cb: cb}
	c.watcherMu.Lock()
	c.fileChangeCbs = append(c.fileChangeCbs, sub)
	c.watcherMu.Unlock()
	return func() {
		c.watcherMu.Lock()
		defer c.watcherMu.Unlock()
		for i, s := range c.fileChangeCbs {
			if s == sub {
				c.fileChangeCbs = append(c.fileChangeCbs[:i], c.fileChangeCbs[i+1:]...)
				return
			}
		}
	}
}

// fileChangeSub is one SubscribeToFileChanges registration; its pointer
// identifies it for removal.
type fileChangeSub struct {
	cb func([]types.FileChangeEvent)
}

// IsAlive reports whether the language server process is running. For daemon
// and passive mode clients the server is managed externally and always
// considered alive.
func (c *LSPClient) IsAlive() bool {
	if c.isDaemon || c.isPassive {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.processRunningLocked()
}

// processRunningLocked reports whether the server process is running. It does
// not wait for the exit monitor, which marks the client exited only after the
// process's stderr is drained (up to WaitDelay later, longer if a child of the
// server holds stderr open). Caller holds c.mu.
func (c *LSPClient) processRunningLocked() bool {
	if c.cmd == nil || c.cmd.Process == nil || c.exited {
		return false
	}
	return processRunning(c.cmd.Process)
}

// serverRunning reports whether the client is initialized and its server can
// still answer. For daemon and passive clients the server is managed
// elsewhere, so it is the initialized state alone.
func (c *LSPClient) serverRunning() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.initialized {
		return false
	}
	if c.isDaemon || c.isPassive {
		return true
	}
	return c.processRunningLocked()
}

// IsWorkspaceLoaded reports whether the language server has finished
// indexing the workspace. It is what tools report as "indexed".
//
// A readiness wait that ran to its cap marks the workspace loaded so later
// queries do not wait again, but the server is still working: while any
// progress token that outlasted a wait (a stale token) is active, this
// returns false, so the agent is told its results may be incomplete instead
// of the timeout being silently swallowed. (issue #77)
func (c *LSPClient) IsWorkspaceLoaded() bool {
	if !c.workspaceLoaded.Load() {
		return false
	}
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	for tok := range c.staleProgress {
		if _, active := c.progressTokens[tok]; active {
			return false
		}
	}
	return true
}

// ExitError returns why the server process (or a daemon or passive client's
// connection) ended, or nil while it is running or before it started.
func (c *LSPClient) ExitError() error {
	if c == nil {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.exited {
		return nil
	}
	if c.exitErr == nil {
		return errors.New("lsp process exited")
	}
	return c.exitErr
}
