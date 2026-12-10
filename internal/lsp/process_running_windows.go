//go:build windows

package lsp

import "os"

// processRunning cannot probe a process without signals on Windows, so it
// reports true and callers rely on the exit monitor's state.
func processRunning(_ *os.Process) bool {
	return true
}
