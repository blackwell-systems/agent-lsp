//go:build windows

package tools

import "os/exec"

// setProcessGroup leaves cmd as is on Windows; cancelling kills the direct
// child only.
func setProcessGroup(_ *exec.Cmd) {}

// killProcessGroup kills cmd's process.
func killProcessGroup(cmd *exec.Cmd) error {
	if cmd.Process == nil {
		return nil
	}
	return cmd.Process.Kill()
}
