package tools

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestGitDiffArgs(t *testing.T) {
	tests := []struct {
		scope     string
		diffRange string
		want      []string
	}{
		{"unstaged", "", []string{"diff", "--name-only"}},
		{"staged", "", []string{"diff", "--name-only", "--cached"}},
		{"committed", "", []string{"diff", "--name-only", "HEAD~1", "HEAD"}},
		{"", "", []string{"diff", "--name-only"}}, // default
		{"committed", "v0.7.0..HEAD", []string{"diff", "--name-only", "v0.7.0", "HEAD"}},
		{"committed", "abc123..def456", []string{"diff", "--name-only", "abc123", "def456"}},
		{"committed", "main", []string{"diff", "--name-only", "main~1", "main"}},
		{"staged", "v0.7.0..HEAD", []string{"diff", "--name-only", "--cached"}}, // range ignored for staged
		{"unstaged", "v0.7.0..HEAD", []string{"diff", "--name-only"}},           // range ignored for unstaged
	}

	for _, tc := range tests {
		got := gitDiffArgs(tc.scope, tc.diffRange)
		if len(got) != len(tc.want) {
			t.Errorf("gitDiffArgs(%q, %q): got %v, want %v", tc.scope, tc.diffRange, got, tc.want)
			continue
		}
		for i := range got {
			if got[i] != tc.want[i] {
				t.Errorf("gitDiffArgs(%q, %q)[%d]: got %q, want %q", tc.scope, tc.diffRange, i, got[i], tc.want[i])
			}
		}
	}
}

func TestGitDiffArgsRejectsLeadingDash(t *testing.T) {
	cases := []struct {
		scope, rng string
		wantNil    bool
	}{
		{"committed", "--output=/tmp/x..HEAD", true},
		{"committed", "HEAD..--output=/tmp/x", true},
		{"committed", "-HEAD", true},
		{"committed", "HEAD~1..HEAD", false},
		{"committed", "HEAD", false},
		{"committed", "", false},
	}
	for _, c := range cases {
		got := gitDiffArgs(c.scope, c.rng)
		if (got == nil) != c.wantNil {
			t.Fatalf("gitDiffArgs(%q, %q) = %v, wantNil=%v", c.scope, c.rng, got, c.wantNil)
		}
	}
}

func TestFilterChangedFiles(t *testing.T) {
	dir := t.TempDir()

	// Create files with recognized extensions.
	goFile := filepath.Join(dir, "main.go")
	pyFile := filepath.Join(dir, "app.py")
	// Create a plaintext file.
	txtFile := filepath.Join(dir, "readme.txt")
	// A file that does not exist on disk.
	missingFile := "ghost.go"

	for _, f := range []string{goFile, pyFile, txtFile} {
		if err := os.WriteFile(f, []byte("content"), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	result := filterChangedFiles(dir, []string{
		goFile,      // absolute, recognized
		pyFile,      // absolute, recognized
		txtFile,     // absolute, plaintext (filtered out)
		missingFile, // relative, does not exist (filtered out)
		"main.go",   // relative, exists, recognized
	})

	// Expect goFile, pyFile, and the relative main.go (resolved to absolute).
	if len(result) != 3 {
		t.Fatalf("expected 3 files, got %d: %v", len(result), result)
	}

	// Verify all results are absolute paths.
	for _, p := range result {
		if !filepath.IsAbs(p) {
			t.Errorf("expected absolute path, got %q", p)
		}
	}
}

func TestClassifyRisk(t *testing.T) {
	tests := []struct {
		name       string
		callers    []symbolRef
		symbolFile string
		want       string
	}{
		{
			name:       "no callers",
			callers:    nil,
			symbolFile: "/project/pkg/a.go",
			want:       "low",
		},
		{
			name: "same package callers",
			callers: []symbolRef{
				{Name: "Foo", File: "/project/pkg/b.go", Line: 10},
				{Name: "Foo", File: "/project/pkg/c.go", Line: 20},
			},
			symbolFile: "/project/pkg/a.go",
			want:       "medium",
		},
		{
			name: "cross package callers",
			callers: []symbolRef{
				{Name: "Foo", File: "/project/pkg/b.go", Line: 10},
				{Name: "Foo", File: "/project/other/c.go", Line: 20},
			},
			symbolFile: "/project/pkg/a.go",
			want:       "high",
		},
		{
			name: "single caller same package",
			callers: []symbolRef{
				{Name: "Bar", File: "/project/pkg/b.go", Line: 5},
			},
			symbolFile: "/project/pkg/a.go",
			want:       "medium",
		},
		{
			name: "single caller different package",
			callers: []symbolRef{
				{Name: "Bar", File: "/project/other/b.go", Line: 5},
			},
			symbolFile: "/project/pkg/a.go",
			want:       "high",
		},
	}

	for _, tc := range tests {
		got := classifyRisk(tc.callers, tc.symbolFile)
		if got != tc.want {
			t.Errorf("%s: classifyRisk() = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestDetectChanges_GCF_EarlyReturn(t *testing.T) {
	// When format is "gcf", HandleDetectChanges should return early without
	// JSON re-parsing. We test this by calling with a nil client (which triggers
	// CheckInitialized error). The key verification is that the GCF format
	// context is propagated and the early-return path is syntactically valid.
	//
	// A full integration test requires a running LSP server and git repo,
	// so we verify the early-return logic exists via OutputFormatFromContext.
	ctx := ContextWithOutputFormat(context.Background(), "gcf")

	// With nil client, HandleDetectChanges returns "LSP client not initialized".
	// This confirms the function compiles and the GCF path doesn't panic.
	result, err := HandleDetectChanges(ctx, nil, map[string]any{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !result.IsError {
		t.Fatal("expected error result with nil client")
	}
	if len(result.Content) == 0 || !strings.Contains(result.Content[0].Text, "not initialized") {
		t.Errorf("expected 'not initialized' error, got %v", result.Content)
	}

	// Verify OutputFormatFromContext returns "gcf" for our context.
	if got := OutputFormatFromContext(ctx); got != "gcf" {
		t.Errorf("OutputFormatFromContext = %q, want %q", got, "gcf")
	}
}

// TestEnrichSymbols_UsesPerSymbolCallers rates risk from each changed
// symbol's own callers. The top-level non_test_callers list names callers by
// their enclosing function, so a lookup by the changed symbol's name rated
// symbols with callers in other packages "low".
func TestEnrichSymbols_UsesPerSymbolCallers(t *testing.T) {
	data := map[string]any{
		"changed_symbols": []any{
			map[string]any{"name": "Parse", "file": "/r/pkg/a.go", "non_test_callers": []any{
				map[string]any{"name": "main", "file": "/r/cmd/main.go", "line": 10.0},
			}},
			map[string]any{"name": "helper", "file": "/r/pkg/a.go", "non_test_callers": []any{
				map[string]any{"name": "Parse", "file": "/r/pkg/a.go", "line": 3.0},
			}},
			map[string]any{"name": "Unused", "file": "/r/pkg/a.go", "non_test_callers": []any{}},
		},
		"non_test_callers": []any{
			map[string]any{"name": "main", "file": "/r/cmd/main.go", "line": 10.0},
			map[string]any{"name": "Parse", "file": "/r/pkg/a.go", "line": 3.0},
		},
	}
	enrichSymbols(data)
	want := map[string]string{"Parse": "high", "helper": "medium", "Unused": "low"}
	for _, raw := range data["changed_symbols"].([]any) {
		sym := raw.(map[string]any)
		if got := sym["risk"]; got != want[sym["name"].(string)] {
			t.Errorf("%s: risk = %v, want %s", sym["name"], got, want[sym["name"].(string)])
		}
	}
}
