//go:build !darwin && !linux && !windows

package lsp

// isZombie cannot tell on this platform and reports false.
func isZombie(int) bool { return false }
