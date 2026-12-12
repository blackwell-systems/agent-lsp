package tools

import (
	"context"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	gcf "github.com/blackwell-systems/agent-lsp/internal/encoding/gcf"
	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
	gcfgo "github.com/blackwell-systems/gcf-go"
)

// crossRepoRef represents a single reference found in a cross-repo lookup,
// annotated with the consumer repo it belongs to.
type crossRepoRef struct {
	File   string `json:"file"`
	Line   int    `json:"line"`
	Column int    `json:"column"`
	Repo   string `json:"repo"`
}

// repoForFile returns the first consumer root that is a prefix of filePath.
// Returns "primary" when no root matches.
//
// Windows: compare case-insensitively AND after normalizing path
// separators. NTFS is case-insensitive and Windows tools mix `/` and
// `\` freely — without normalization the same logical path written
// two different ways (`S:/Source/foo` vs `s:\source\foo`) fails the
// prefix check and the cross-repo partition mis-attributes the result
// to "primary" instead of the matching consumer root.
func repoForFile(filePath string, consumerRoots []string) string {
	normFile := normalizePathForCompare(filePath)
	for _, root := range consumerRoots {
		if strings.HasPrefix(normFile, normalizePathForCompare(root)) {
			return root
		}
	}
	return "primary"
}

// normalizePathForCompare lowercases on Windows and converts all
// separators to forward slashes. No-op stylistically on POSIX (still
// runs ToLower / ToSlash but both are idempotent in the case-sensitive
// world). Centralised here rather than inline so future call sites can
// reuse it.
func normalizePathForCompare(p string) string {
	p = filepath.ToSlash(p)
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return p
}

// HandleGetCrossRepoReferences handles the get_cross_repo_references MCP tool.
// It adds each consumer_root as a workspace folder, calls GetReferences on the
// symbol, then partitions results by which consumer_root prefix they belong to.
func HandleGetCrossRepoReferences(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	// Decode symbol_file (required).
	symbolFile, ok := args["symbol_file"].(string)
	if !ok || symbolFile == "" {
		return types.ErrorResult("symbol_file is required"), nil
	}

	// Decode consumer_roots (required, non-empty) — validated before CheckInitialized
	// so arg errors are reported regardless of client state.
	rawRoots, ok := args["consumer_roots"].([]any)
	if !ok || len(rawRoots) == 0 {
		return types.ErrorResult("consumer_roots must be non-empty; use find_references for single-repo lookup"), nil
	}
	consumerRoots := make([]string, 0, len(rawRoots))
	for _, r := range rawRoots {
		s, ok := r.(string)
		if !ok || s == "" {
			continue
		}
		consumerRoots = append(consumerRoots, s)
	}
	if len(consumerRoots) == 0 {
		return types.ErrorResult("consumer_roots must be non-empty; use find_references for single-repo lookup"), nil
	}

	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	// Decode line and column (required, 1-indexed).
	line, col, err := extractPosition(args)
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	// Decode language_id (optional, default "plaintext").
	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = "plaintext"
	}

	// Add each consumer root as a workspace folder. Continue even if some fail.
	var warnings []string
	if !supportsWorkspaceFolders(client) {
		warnings = append(warnings, "the language server does not declare workspace folder support, so the consumer repos may not be indexed and their references may be missing")
	}
	for _, root := range consumerRoots {
		if err := client.AddWorkspaceFolder(ctx, root); err != nil {
			warnings = append(warnings, fmt.Sprintf("add_workspace_folder %q: %s", root, err))
		}
	}
	// The server indexes the added folders before it can report references
	// in them; asking at once returned only the library's own references.
	// Over 60s, the wait first gives the server up to 10s to begin its
	// progress for the new folders; a shorter wait returned at once, before
	// indexing of them had started.
	if !client.WaitForWorkspaceReadyTimeout(ctx, crossRepoIndexWait) {
		warnings = append(warnings, fmt.Sprintf("the consumer repos were still being indexed after %s, so references in them may be missing", crossRepoIndexWait))
	}

	// Call GetReferences via WithDocument.
	locs, wErr := WithDocument[[]types.Location](ctx, client, symbolFile, languageID, func(fURI string) ([]types.Location, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetReferences(ctx, fURI, pos, false)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("find_references: %s", wErr)), nil
	}

	// Try to get the symbol name via hover (separate WithDocument call).
	symbolName := "unknown"
	hoverResult, hErr := WithDocument[string](ctx, client, symbolFile, languageID, func(fURI string) (string, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetInfoOnLocation(ctx, fURI, pos)
	})
	if hErr == nil && hoverResult != "" {
		if name := symbolNameFromHover(hoverResult); name != "" {
			symbolName = name
		}
	}

	// Partition locations by consumer root.
	refs := make([]crossRepoRef, 0, len(locs))
	for _, loc := range locs {
		fp, err := URIToFilePath(loc.URI)
		if err != nil {
			continue
		}
		refs = append(refs, crossRepoRef{
			File:   fp,
			Line:   loc.Range.Start.Line + 1,
			Column: loc.Range.Start.Character + 1,
			Repo:   repoForFile(fp, consumerRoots),
		})
	}

	// Count unique repos.
	repoSet := make(map[string]struct{})
	for _, ref := range refs {
		repoSet[ref.Repo] = struct{}{}
	}

	// Build response.
	response := map[string]any{
		"symbol":     symbolName,
		"references": refs,
		"summary":    fmt.Sprintf("Found %d references across %d repos.", len(refs), len(repoSet)),
	}
	if len(warnings) > 0 {
		response["warnings"] = warnings
	}

	var encoded types.ToolResult
	var encErr error
	if OutputFormatFromContext(ctx) == "gcf" {
		encoded, encErr = EncodeResult(ctx, buildCrossRepoPayload(symbolName, refs, consumerRoots))
	} else {
		encoded, encErr = EncodeResult(ctx, response)
	}
	if encErr == nil && len(warnings) > 0 {
		// As a hint too: the GCF payload has no warnings field.
		encoded = appendHint(encoded, "Not verified: "+strings.Join(warnings, "; ")+".")
	}
	return encoded, encErr
}

// crossRepoIndexWait caps the wait for added consumer folders to be indexed.
var crossRepoIndexWait = 90 * time.Second

// supportsWorkspaceFolders reports whether the server declared
// workspace.workspaceFolders.supported.
func supportsWorkspaceFolders(client *lsp.LSPClient) bool {
	ws, _ := client.GetCapabilities()["workspace"].(map[string]any)
	wf, _ := ws["workspaceFolders"].(map[string]any)
	supported, _ := wf["supported"].(bool)
	return supported
}

// buildCrossRepoPayload converts cross-repo references into a graph Payload.
// symbolNameFromHover extracts a symbol name from LSP hover text. Hover is
// usually markdown: a fenced code block (```lang ... ```) containing the
// declaration. The previous "first whitespace-delimited token" heuristic
// grabbed the opening fence itself (e.g. "```go"), so this skips fence lines
// and leading declaration keywords and returns the first identifier.
func symbolNameFromHover(hover string) string {
	// Find the first meaningful line: not blank, not a markdown fence.
	var decl string
	for _, line := range strings.Split(hover, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "```") {
			continue
		}
		decl = t
		break
	}
	if decl == "" {
		return ""
	}
	declKeywords := map[string]bool{
		"type": true, "func": true, "fn": true, "function": true, "def": true,
		"var": true, "const": true, "let": true, "val": true,
		"class": true, "struct": true, "interface": true, "enum": true,
		"trait": true, "module": true, "package": true, "namespace": true,
		"public": true, "private": true, "protected": true, "static": true,
		"final": true, "abstract": true, "async": true, "export": true,
	}
	tokens := strings.FieldsFunc(decl, func(r rune) bool {
		return !(r == '_' || r == '.' ||
			(r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9'))
	})
	for _, tok := range tokens {
		if tok == "" || declKeywords[tok] {
			continue
		}
		return tok
	}
	return ""
}

func buildCrossRepoPayload(symbolName string, refs []crossRepoRef, consumerRoots []string) *gcfgo.Payload {
	var symbols []gcfgo.Symbol
	var edges []gcfgo.Edge

	// Target symbol (distance 0)
	targetQN := symbolName
	symbols = append(symbols, gcfgo.Symbol{
		QualifiedName: targetQN,
		Kind:          "function",
		Score:         1.0,
		Provenance:    "lsp_resolved",
		Distance:      0,
	})

	// References as symbols (distance 1), grouped by repo
	seen := map[string]bool{}
	for i, ref := range refs {
		qn := gcf.QualifiedName(ref.File, symbolName)
		if seen[qn] {
			continue
		}
		seen[qn] = true
		score := max(0.1, 0.9-float64(i)*0.02)
		symbols = append(symbols, gcfgo.Symbol{
			QualifiedName: qn,
			Kind:          "external",
			Score:         score,
			Provenance:    "lsp_resolved",
			Distance:      1,
		})
		edges = append(edges, gcfgo.Edge{
			Source:   qn,
			Target:   targetQN,
			EdgeType: "references",
		})
	}

	return gcf.BuildGraphPayload("cross_repo", symbols, edges)
}
