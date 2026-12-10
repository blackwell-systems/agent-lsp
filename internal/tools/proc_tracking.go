package tools

import (
	"bytes"
	"os/exec"
	"sync"
	"time"
)

// runningCommands holds the build and test commands in flight, so that
// KillRunningCommands can stop them when agent-lsp exits.
var runningCommands sync.Map // *exec.Cmd -> struct{}

// runTrackedCombined runs cmd like CombinedOutput, in a process group of its
// own (killed as a whole when ctx is cancelled), and registered so that
// KillRunningCommands reaches it.
func runTrackedCombined(cmd *exec.Cmd) ([]byte, error) {
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	setProcessGroup(cmd)
	// After a cancel kills the group, do not wait forever on pipes a
	// stray grandchild might still hold.
	cmd.WaitDelay = 5 * time.Second
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	runningCommands.Store(cmd, struct{}{})
	err := cmd.Wait()
	runningCommands.Delete(cmd)
	return buf.Bytes(), err
}

// KillRunningCommands kills every build and test command still running,
// with its children. agent-lsp calls it when it exits: os.Exit does not
// cancel in-flight tool calls, so a SIGTERM during run_tests left `go test`
// and the test binary running.
func KillRunningCommands() {
	runningCommands.Range(func(key, _ any) bool {
		_ = killProcessGroup(key.(*exec.Cmd))
		return true
	})
}
