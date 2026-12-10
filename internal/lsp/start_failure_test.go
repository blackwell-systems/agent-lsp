package lsp

import (
	"strings"
	"testing"
)

// #91: rustup's rust-analyzer proxy without the component installed loops on
// itself and prints the same two lines until rustup gives up.
const rustupLoop = "info: `rust-analyzer` is unavailable for the active toolchain\n" +
	"info: falling back to \"/opt/homebrew/opt/rustup/bin/rust-analyzer\"\n"

func TestStartFailureHint_RustupProxyWithoutComponent(t *testing.T) {
	stderr := strings.Repeat(rustupLoop, 20) + "error: infinite recursion detected\n"
	hint := startFailureHint(stderr)
	if !strings.Contains(hint, "rustup component add rust-analyzer") {
		t.Fatalf("hint = %q, want the rustup command", hint)
	}
	if startFailureHint("some other failure") != "" {
		t.Error("an unrecognised failure must give no hint")
	}
}

func TestStderrSummary_CollapsesRepeatedLines(t *testing.T) {
	c := NewLSPClient("rust-analyzer", nil)
	c.stderrBuf = []byte(strings.Repeat(rustupLoop, 20) + "error: infinite recursion detected\n")
	got := c.stderrSummary()
	if n := strings.Count(got, "is unavailable for the active toolchain"); n != 1 {
		t.Errorf("repeated line appears %d times in %q", n, got)
	}
	if !strings.Contains(got, "infinite recursion detected") {
		t.Errorf("the final error line was lost: %q", got)
	}
}
