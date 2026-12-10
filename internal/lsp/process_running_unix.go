//go:build !windows

package lsp

import (
	"os"
	"syscall"
)

// processRunning reports whether p has not exited. Once the process has
// exited and been reaped, Signal returns os.ErrProcessDone without sending;
// between its exit and the reaping it is a zombie, which Signal still
// reaches, so that state is checked too.
func processRunning(p *os.Process) bool {
	return p.Signal(syscall.Signal(0)) == nil && !isZombie(p.Pid)
}
