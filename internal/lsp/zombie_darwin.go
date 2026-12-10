//go:build darwin

package lsp

import "golang.org/x/sys/unix"

// sZomb is the p_stat value of a process that has exited but has not been
// reaped (SZOMB in <sys/proc.h>).
const sZomb = 5

// isZombie reports whether pid has exited and awaits its parent's wait.
// Signal 0 still succeeds for such a process.
func isZombie(pid int) bool {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return false
	}
	return kp.Proc.P_stat == sZomb
}
