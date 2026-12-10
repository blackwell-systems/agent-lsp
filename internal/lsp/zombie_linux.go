//go:build linux

package lsp

import (
	"os"
	"strconv"
	"strings"
)

// isZombie reports whether pid has exited and awaits its parent's wait.
// Signal 0 still succeeds for such a process.
func isZombie(pid int) bool {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return false
	}
	// The state follows the parenthesized command name, which may itself
	// contain spaces or parentheses.
	s := string(data)
	i := strings.LastIndexByte(s, ')')
	if i < 0 || i+2 >= len(s) {
		return false
	}
	return s[i+2] == 'Z'
}
