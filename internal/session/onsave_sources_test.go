package session

import (
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/types"
)

func diagAt(line int, msg, source string, severity int) types.LSPDiagnostic {
	var d types.LSPDiagnostic
	d.Range.Start.Line, d.Range.End.Line = line, line
	d.Range.Start.Character, d.Range.End.Character = 4, 7
	d.Message, d.Source, d.Severity = msg, source, severity
	return d
}

// rust-analyzer clears its `cargo check` results while a check reruns. A
// baseline taken in that window lacks them, the evaluation after a
// comment-only edit has them at their unshifted (on-disk) position, and the
// edit read as introducing a warning.
func TestDiff_OnSaveDiagnosticsDoNotCountAsIntroduced(t *testing.T) {
	native := "rust-analyzer"
	baseline := []types.LSPDiagnostic{diagAt(10, "unused variable", native, 2)}
	current := []types.LSPDiagnostic{
		diagAt(11, "unused variable", native, 2),           // native: moved down by the inserted comment
		diagAt(3, "field `age` is never read", "rustc", 2), // cargo check: computed from the file on disk
	}

	if introduced, resolved := DiffDiagnostics(baseline, current); len(introduced)-len(resolved) != 1 {
		t.Fatalf("precondition: without filtering net delta = %d, want 1", len(introduced)-len(resolved))
	}

	sources := map[string]bool{"rustc": true, "clippy": true}
	introduced, resolved := DiffDiagnostics(withoutSources(baseline, sources), withoutSources(current, sources))
	if net := len(introduced) - len(resolved); net != 0 {
		t.Fatalf("net delta = %d, want 0: introduced=%v resolved=%v", net, introduced, resolved)
	}
}

// Native diagnostics are still compared: a real in-memory error is reported.
func TestDiff_NativeErrorsStillReported(t *testing.T) {
	sources := map[string]bool{"rustc": true}
	current := []types.LSPDiagnostic{diagAt(5, "unresolved import", "rust-analyzer", 1), diagAt(3, "stale", "rustc", 1)}
	introduced, _ := DiffDiagnostics(nil, withoutSources(current, sources))
	if len(introduced) != 1 || introduced[0].Message != "unresolved import" {
		t.Fatalf("introduced = %v, want only the native error", introduced)
	}
}

func TestWithoutSources_NoSourcesKeepsEverything(t *testing.T) {
	in := []types.LSPDiagnostic{diagAt(1, "a", "rustc", 1), diagAt(2, "b", "", 1)}
	if got := withoutSources(in, nil); len(got) != 2 {
		t.Fatalf("got %d diagnostics, want 2", len(got))
	}
}
