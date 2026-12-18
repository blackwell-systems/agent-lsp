// detect_changes.go implements the detect_changes MCP tool. It runs git diff
// to identify changed files, feeds them to the existing blast_radius
// logic, and returns affected symbols with risk classification.
package tools

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// gitDiffArgs returns the git diff arguments for the given scope.
// If diffRange is non-empty and scope is "committed", it overrides the default HEAD~1..HEAD.
func gitDiffArgs(scope, diffRange string) []string {
	switch scope {
	case "staged":
		return []string{"diff", "--name-only", "--cached"}
	case "committed":
		if diffRange != "" {
			parts := strings.SplitN(diffRange, "..", 2)
			if len(parts) == 2 {
				if !safeGitRev(parts[0]) || !safeGitRev(parts[1]) {
					return nil
				}
				return []string{"diff", "--name-only", parts[0], parts[1]}
			}
			if !safeGitRev(diffRange) {
				return nil
			}
			return []string{"diff", "--name-only", diffRange + "~1", diffRange}
		}
		return []string{"diff", "--name-only", "HEAD~1", "HEAD"}
	default: // "unstaged" or empty
		return []string{"diff", "--name-only"}
	}
}

// safeGitRev reports whether s can be passed to git as a revision argument.
// Empty pieces and pieces starting with "-" are rejected so a range value
// cannot inject git options.
func safeGitRev(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.HasPrefix(s, "-") {
		return false
	}
	return true
}

// filterChangedFiles keeps only files that exist on disk and have a recognized
// language (LanguageIDFromPath returns something other than "plaintext").
func filterChangedFiles(root string, paths []string) []string {
	var out []string
	for _, p := range paths {
		abs := p
		if !filepath.IsAbs(p) {
			abs = filepath.Join(root, p)
		}
		if _, err := os.Stat(abs); err != nil {
			continue
		}
		if lsp.LanguageIDFromPath(abs) == "plaintext" {
			continue
		}
		out = append(out, abs)
	}
	return out
}

// classifyRisk assigns a risk level to a symbol based on its non-test callers.
//   - "high": callers from multiple packages
//   - "medium": callers from the same package only
//   - "low": zero non-test callers
func classifyRisk(nonTestCallers []symbolRef, symbolFile string) string {
	if len(nonTestCallers) == 0 {
		return "low"
	}
	symbolDir := filepath.Dir(symbolFile)
	for _, caller := range nonTestCallers {
		if filepath.Dir(caller.File) != symbolDir {
			return "high"
		}
	}
	return "medium"
}

// HandleDetectChanges runs git diff for the given scope, filters the results,
// delegates to HandleGetChangeImpact, and enriches the response with per-symbol
// risk classification.
func HandleDetectChanges(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	// Parse workspace_root; fall back to client.RootDir().
	workspaceRoot, _ := args["workspace_root"].(string)
	if workspaceRoot == "" {
		workspaceRoot = client.RootDir()
	}
	if workspaceRoot == "" {
		return types.ErrorResult("workspace_root is required when no LSP root is set"), nil
	}

	// Parse scope (default "unstaged") and optional range for "committed" scope.
	scope, _ := args["scope"].(string)
	if scope == "" {
		scope = "unstaged"
	}
	if scope != "unstaged" && scope != "staged" && scope != "committed" {
		return types.ErrorResult(fmt.Sprintf("invalid scope %q: must be unstaged, staged, or committed", scope)), nil
	}

	// Parse optional range for "committed" scope (e.g., "v0.7.0..HEAD", "abc123").
	diffRange, _ := args["range"].(string)

	// Run git diff.
	gitArgs := gitDiffArgs(scope, diffRange)
	if gitArgs == nil {
		return types.ErrorResult("invalid range: revisions must not start with -"), nil
	}
	cmd := exec.CommandContext(ctx, "git", gitArgs...)
	cmd.Dir = workspaceRoot
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return types.ErrorResult(fmt.Sprintf("git diff failed: %s: %s", err, stderr.String())), nil
	}

	// Parse output into file list.
	raw := strings.TrimSpace(stdout.String())
	if raw == "" {
		return types.TextResult(`{"changed_files":[],"affected_symbols":[],"summary":"No changed files detected."}`), nil
	}
	lines := strings.Split(raw, "\n")
	filtered := filterChangedFiles(workspaceRoot, lines)
	if len(filtered) == 0 {
		return types.TextResult(`{"changed_files":[],"affected_symbols":[],"summary":"No recognized source files among changed files."}`), nil
	}

	// Delegate to blast_radius's analysis.
	ci, errResult := analyzeChangeImpact(ctx, client, map[string]any{
		"changed_files": toAnySlice(filtered),
	})
	if errResult != nil {
		return *errResult, nil
	}
	ci.rateRisk()

	const hint = "Review high-risk symbols before committing. Use blast_radius on specific files for detailed analysis."
	if OutputFormatFromContext(ctx) == "gcf" {
		// The graph payload has no place for a rating, so the ratings follow
		// it as text.
		result, err := ci.encode(ctx)
		if err != nil || result.IsError {
			return result, err
		}
		result.Content = append(result.Content, types.ContentItem{Type: "text", Text: ci.riskSummary()})
		return appendHint(result, hint), nil
	}

	changed := make([]ratedSymbol, len(ci.symbols))
	for i, sym := range ci.symbols {
		changed[i] = ratedSymbol{symbolRef: sym.symbolRef, Risk: sym.Risk}
	}
	encoded, err := EncodeResult(ctx, map[string]any{
		"changed_files":    filtered,
		"scope":            scope,
		"changed_symbols":  changed,
		"affected_symbols": ci.symbols,
		"test_files":       ci.testFiles,
		"test_functions":   ci.testFunctions,
		"non_test_callers": ci.nonTestCallers,
		"summary":          ci.summary,
		"warnings":         ci.warnings,
	})
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("encoding response: %s", err)), nil
	}
	return appendHint(encoded, hint), nil
}

// ratedSymbol is a changed symbol with its risk.
type ratedSymbol struct {
	symbolRef
	Risk string `json:"risk"`
}

// rateRisk sets each changed symbol's risk from that symbol's own callers. A
// symbol whose reference query failed is "unknown": its empty caller list
// says nothing about who calls it.
func (ci *changeImpact) rateRisk() {
	for i := range ci.symbols {
		sym := &ci.symbols[i]
		sym.Risk = classifyRisk(sym.NonTestCallers, sym.File)
		if sym.Unverified && len(sym.NonTestCallers) == 0 {
			sym.Risk = "unknown"
		}
	}
}

// riskSummary lists the rated symbols as text, riskiest first. Low-risk ones
// are only counted.
func (ci *changeImpact) riskSummary() string {
	const maxPerLevel = 25
	var b strings.Builder
	b.WriteString("## Risk")
	for _, level := range []string{"high", "unknown", "medium"} {
		shown, total := 0, 0
		for _, sym := range ci.symbols {
			if sym.Risk != level {
				continue
			}
			if total++; shown < maxPerLevel {
				shown++
				fmt.Fprintf(&b, "\n%s: %s (%s:%d), %d non-test caller(s)", level, sym.Name, sym.File, sym.Line, len(sym.NonTestCallers))
			}
		}
		if total > shown {
			fmt.Fprintf(&b, "\n%s: and %d more", level, total-shown)
		}
	}
	low := 0
	for _, sym := range ci.symbols {
		if sym.Risk == "low" {
			low++
		}
	}
	fmt.Fprintf(&b, "\nlow: %d symbol(s) with no non-test callers", low)
	return b.String()
}

// toAnySlice converts a []string to []any for use in args maps.
func toAnySlice(ss []string) []any {
	out := make([]any, len(ss))
	for i, s := range ss {
		out[i] = s
	}
	return out
}
