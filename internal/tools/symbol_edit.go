package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// getDiagnosticsForFile refreshes diagnostics for a file and returns the count
// of errors (severity==1) and warnings (severity==2). Returns (0, 0) if the
// client is nil or diagnostics cannot be retrieved.
//
// This 2-value wrapper is retained for callers that only need the counts. New
// code should use getDiagnosticsForFileStatus, which also reports whether the
// diagnostics channel actually delivered anything (issue #44).
func getDiagnosticsForFile(ctx context.Context, client *lsp.LSPClient, filePath string) (errors int, warnings int) {
	errors, warnings, _ = getDiagnosticsForFileStatus(ctx, client, filePath)
	return errors, warnings
}

// getDiagnosticsForFileStatus refreshes diagnostics for a file and returns the
// count of errors (severity==1), warnings (severity==2), and whether the server
// published diagnostics for this document during THIS check.
//
// verified is false when no textDocument/publishDiagnostics notification was
// ever received for the document, which is indistinguishable from a server that
// analyzed the file and found nothing, and the server did not answer a request
// for them either (one that declares diagnosticProvider but never pushes is
// asked). A zero count from an unverified document proves nothing. Callers
// must annotate the result rather than asserting the file is clean. A false
// result is returned for a nil client. (issue #44)
func getDiagnosticsForFileStatus(ctx context.Context, client *lsp.LSPClient, filePath string) (errors int, warnings int, verified bool) {
	if client == nil {
		return 0, 0, false
	}

	fileURI := CreateFileURI(filePath)

	// Drop any cached diagnostics from before the edit, so the wait below and
	// the counts read here observe only notifications published after the
	// reopen. Without this, a timed-out wait would silently report the stale
	// pre-edit counts as post-edit results.
	client.ResetDiagnostics(fileURI)

	// Reopen the document to trigger fresh diagnostics from the server.
	_ = client.ReopenDocument(ctx, fileURI)

	count := func(diags []types.LSPDiagnostic) {
		for _, d := range diags {
			switch d.Severity {
			case 1:
				errors++
			case 2:
				warnings++
			}
		}
	}

	// A server whose pull gives its final answer for the current version
	// (gopls) is asked directly: its pushes arrive in stages, and an early
	// one without the type errors read as "errors_after: 0".
	if client.PrefersPullDiagnostics() {
		if diags, err := client.PullDiagnostics(ctx, fileURI); err == nil {
			count(diags)
			return errors, warnings, true
		}
	}

	// Otherwise wait for the diagnostics to settle. Only a settled wait
	// verifies the counts; any single publication did before, including a
	// syntax pass published ahead of the type check.
	settled, _ := lsp.WaitForDiagnosticsSettled(ctx, client, []string{fileURI}, nil, 5000)
	if client.NeedsPull(fileURI) {
		if diags, err := client.PullDiagnostics(ctx, fileURI); err == nil {
			count(diags)
			return errors, warnings, true
		}
	}
	count(client.GetDiagnostics(fileURI))
	return errors, warnings, settled && client.HasPublishedDiagnostics(fileURI)
}

// postEditDiagnosticsHint builds the post-edit verification hint for the edit
// tools. When the server published diagnostics for the document (verified), the
// counts are reported plainly. When it did not, the hint is annotated as
// unverified so the audit record does not assert a verification that never
// happened: a zero count from a dead channel is not evidence the edit is clean.
// (issue #44)
func postEditDiagnosticsHint(errCount, warnCount int, verified bool) string {
	if verified {
		return fmt.Sprintf("errors_after: %d, warnings_after: %d. Run get_diagnostics for details.", errCount, warnCount)
	}
	return fmt.Sprintf(
		"errors_after: %d, warnings_after: %d (unverified: the server's diagnostics for this document did not settle within the wait, or it published none). Run get_diagnostics for details.",
		errCount, warnCount,
	)
}

// SymbolLocation holds the resolved position of a symbol.
type SymbolLocation struct {
	FilePath       string      // absolute file path
	StartLine      int         // 0-indexed start line
	StartCol       int         // 0-indexed start column
	EndLine        int         // 0-indexed end line
	EndCol         int         // 0-indexed end column
	Range          types.Range // full symbol range (for body replacement)
	SelectionRange types.Range // name/signature range
}

// overloadPattern matches a trailing "[N]" index suffix on a name segment.
var overloadPattern = regexp.MustCompile(`^(.+)\[(\d+)\]$`)

// ResolveSymbolByNamePath resolves a symbol name path to its location.
// If filePath is empty, workspace symbols are searched first to find the file.
// If filePath is provided, document symbols are used directly.
//
// Name path resolution:
//   - "Foo" matches top-level symbol named Foo
//   - "Foo.Bar" matches child Bar under parent Foo
//   - "Foo.Bar.Baz" matches arbitrarily nested paths
//   - "Bar[0]", "Bar[1]" disambiguates when multiple symbols share a name
//
// Returns error if symbol not found, index out of range, or LSP calls fail.
func ResolveSymbolByNamePath(ctx context.Context, client *lsp.LSPClient, filePath string, namePath string) (*SymbolLocation, error) {
	if client == nil {
		return nil, fmt.Errorf("LSP client not initialized; call start_lsp first")
	}
	if namePath == "" {
		return nil, fmt.Errorf("symbol name path is required")
	}

	// If no filePath, resolve via workspace symbols.
	if filePath == "" {
		// Extract leaf name (last segment, strip any overload index).
		parts := strings.Split(namePath, ".")
		leafName := parts[len(parts)-1]
		if m := overloadPattern.FindStringSubmatch(leafName); m != nil {
			leafName = m[1]
		}

		syms, err := client.GetWorkspaceSymbols(ctx, leafName)
		if err != nil {
			return nil, fmt.Errorf("workspace symbol search: %w", err)
		}
		if len(syms) == 0 {
			return nil, fmt.Errorf("no workspace symbols found for %q", namePath)
		}

		best := bestSymbolMatch(syms, namePath)
		if best == nil {
			return nil, fmt.Errorf("no matching symbol for %q", namePath)
		}

		resolved, err := URIToFilePath(best.Location.URI)
		if err != nil {
			return nil, fmt.Errorf("converting symbol URI: %w", err)
		}
		filePath = resolved
	}

	// Use document symbols for precise range resolution.
	docSyms, wErr := WithDocument[[]types.DocumentSymbol](ctx, client, filePath, "", func(fileURI string) ([]types.DocumentSymbol, error) {
		return client.GetDocumentSymbols(ctx, fileURI)
	})
	if wErr != nil {
		return nil, fmt.Errorf("getting document symbols: %w", wErr)
	}

	matched, err := resolveInDocumentSymbols(docSyms, namePath)
	if err != nil {
		return nil, err
	}

	return &SymbolLocation{
		FilePath:       filePath,
		StartLine:      matched.Range.Start.Line,
		StartCol:       matched.Range.Start.Character,
		EndLine:        matched.Range.End.Line,
		EndCol:         matched.Range.End.Character,
		Range:          matched.Range,
		SelectionRange: matched.SelectionRange,
	}, nil
}

// resolveInDocumentSymbols walks the document symbol tree to find the
// symbol matching namePath. Returns the matched DocumentSymbol or error.
func resolveInDocumentSymbols(symbols []types.DocumentSymbol, namePath string) (*types.DocumentSymbol, error) {
	segments := strings.Split(namePath, ".")
	if len(segments) == 0 || (len(segments) == 1 && segments[0] == "") {
		return nil, fmt.Errorf("empty name path")
	}

	current := symbols
	var result *types.DocumentSymbol

	for _, seg := range segments {
		name := seg
		index := -1 // -1 means "take first match"

		if m := overloadPattern.FindStringSubmatch(seg); m != nil {
			name = m[1]
			idx, err := strconv.Atoi(m[2])
			if err != nil {
				return nil, fmt.Errorf("invalid overload index in %q: %w", seg, err)
			}
			index = idx
		}

		// Collect all matches at this level.
		var matches []*types.DocumentSymbol
		for i := range current {
			if current[i].Name == name {
				matches = append(matches, &current[i])
			}
		}

		if len(matches) == 0 {
			return nil, fmt.Errorf("symbol %q not found at current level", name)
		}

		var picked *types.DocumentSymbol
		if index < 0 {
			picked = matches[0]
		} else {
			if index >= len(matches) {
				return nil, fmt.Errorf("overload index [%d] out of bounds for %q (found %d matches)", index, name, len(matches))
			}
			picked = matches[index]
		}

		result = picked
		current = picked.Children
	}

	return result, nil
}

// HandleReplaceSymbolBody replaces the body of a named symbol, preserving the
// declaration/signature line. The body is considered to start at the line after
// SelectionRange.End.Line.
func HandleReplaceSymbolBody(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	filePath, _ := args["file_path"].(string)
	symbolPath, _ := args["symbol_path"].(string)
	newBody, _ := args["new_body"].(string)

	if symbolPath == "" {
		return types.ErrorResult("symbol_path is required"), nil
	}
	if newBody == "" {
		return types.ErrorResult("new_body is required"), nil
	}

	loc, err := ResolveSymbolByNamePath(ctx, client, filePath, symbolPath)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("resolve symbol: %s. Use list_symbols to see available symbols in the file.", err)), nil
	}

	// Body starts at line after SelectionRange end.
	bodyStartLine := loc.SelectionRange.End.Line + 1
	bodyStartPos := types.Position{Line: bodyStartLine, Character: 0}
	bodyEndPos := loc.Range.End

	if client.IsHaskell() {
		start, reason := haskellBodyStart(symbolPath, newBody, loc)
		if reason != "" {
			return types.ErrorResult("not replaced: " + reason), nil
		}
		bodyStartPos = start
	} else if bodyStartLine > bodyEndPos.Line {
		// There is no line after the declaration to replace. The edit used to
		// insert new_body below it and leave the old body in place.
		return types.ErrorResult(fmt.Sprintf("not replaced: %q is written on one line (%d), so its body cannot be told from its declaration. Use apply_edit with old_text and new_text to replace the whole line.", symbolPath, loc.Range.Start.Line+1)), nil
	}

	fileURI := CreateFileURI(loc.FilePath)
	edit := map[string]any{
		"changes": map[string]any{
			fileURI: []any{
				map[string]any{
					"range": map[string]any{
						"start": map[string]any{"line": bodyStartPos.Line, "character": bodyStartPos.Character},
						"end":   map[string]any{"line": bodyEndPos.Line, "character": bodyEndPos.Character},
					},
					"newText": newBody,
				},
			},
		},
	}

	if err := client.ApplyWorkspaceEdit(ctx, edit); err != nil {
		return types.ErrorResult(fmt.Sprintf("apply edit: %s", err)), nil
	}

	errCount, warnCount, verified := getDiagnosticsForFileStatus(ctx, client, loc.FilePath)
	hint := postEditDiagnosticsHint(errCount, warnCount, verified)
	return appendHint(types.TextResult(fmt.Sprintf("Replaced body of %q in %s", symbolPath, loc.FilePath)), hint), nil
}

// HandleInsertAfterSymbol inserts code immediately after a named symbol definition.
func HandleInsertAfterSymbol(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	filePath, _ := args["file_path"].(string)
	symbolPath, _ := args["symbol_path"].(string)
	code, _ := args["code"].(string)

	if symbolPath == "" {
		return types.ErrorResult("symbol_path is required"), nil
	}
	if code == "" {
		return types.ErrorResult("code is required"), nil
	}

	loc, err := ResolveSymbolByNamePath(ctx, client, filePath, symbolPath)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("resolve symbol: %s. Use list_symbols to see available symbols in the file.", err)), nil
	}

	// Insert at the end of the symbol range.
	insertPos := loc.Range.End
	fileURI := CreateFileURI(loc.FilePath)
	edit := map[string]any{
		"changes": map[string]any{
			fileURI: []any{
				map[string]any{
					"range": map[string]any{
						"start": map[string]any{"line": insertPos.Line, "character": insertPos.Character},
						"end":   map[string]any{"line": insertPos.Line, "character": insertPos.Character},
					},
					"newText": "\n" + code,
				},
			},
		},
	}

	if err := client.ApplyWorkspaceEdit(ctx, edit); err != nil {
		return types.ErrorResult(fmt.Sprintf("apply edit: %s", err)), nil
	}

	errCount, warnCount, verified := getDiagnosticsForFileStatus(ctx, client, loc.FilePath)
	hint := postEditDiagnosticsHint(errCount, warnCount, verified)
	return appendHint(types.TextResult(fmt.Sprintf("Inserted code after %q in %s", symbolPath, loc.FilePath)), hint), nil
}

// HandleInsertBeforeSymbol inserts code immediately before a named symbol definition.
func HandleInsertBeforeSymbol(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	filePath, _ := args["file_path"].(string)
	symbolPath, _ := args["symbol_path"].(string)
	code, _ := args["code"].(string)

	if symbolPath == "" {
		return types.ErrorResult("symbol_path is required"), nil
	}
	if code == "" {
		return types.ErrorResult("code is required"), nil
	}

	loc, err := ResolveSymbolByNamePath(ctx, client, filePath, symbolPath)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("resolve symbol: %s. Use list_symbols to see available symbols in the file.", err)), nil
	}

	// Insert at the start of the symbol range (column 0 of its start line).
	insertPos := types.Position{Line: loc.Range.Start.Line, Character: 0}
	fileURI := CreateFileURI(loc.FilePath)
	edit := map[string]any{
		"changes": map[string]any{
			fileURI: []any{
				map[string]any{
					"range": map[string]any{
						"start": map[string]any{"line": insertPos.Line, "character": insertPos.Character},
						"end":   map[string]any{"line": insertPos.Line, "character": insertPos.Character},
					},
					"newText": code + "\n",
				},
			},
		},
	}

	if err := client.ApplyWorkspaceEdit(ctx, edit); err != nil {
		return types.ErrorResult(fmt.Sprintf("apply edit: %s", err)), nil
	}

	errCount, warnCount, verified := getDiagnosticsForFileStatus(ctx, client, loc.FilePath)
	hint := postEditDiagnosticsHint(errCount, warnCount, verified)
	return appendHint(types.TextResult(fmt.Sprintf("Inserted code before %q in %s", symbolPath, loc.FilePath)), hint), nil
}

// HandleSafeDeleteSymbol deletes a symbol only if it has zero references.
// Returns an error if the symbol has any references, preventing accidental breakage.
func HandleSafeDeleteSymbol(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	filePath, _ := args["file_path"].(string)
	symbolPath, _ := args["symbol_path"].(string)

	if symbolPath == "" {
		return types.ErrorResult("symbol_path is required"), nil
	}
	if filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	loc, err := ResolveSymbolByNamePath(ctx, client, filePath, symbolPath)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("resolve symbol: %s. Use list_symbols to see available symbols in the file.", err)), nil
	}

	// Check references (excluding the declaration itself).
	// Resolve the actual identifier column: gopls SelectionRange.Start may
	// point to the keyword (e.g., "func") rather than the symbol name.
	fileURI := CreateFileURI(loc.FilePath)
	refPos := loc.SelectionRange.Start
	if data, readErr := os.ReadFile(loc.FilePath); readErr == nil {
		lines := strings.Split(string(data), "\n")
		if refPos.Line < len(lines) {
			searchName := symbolPath
			if dotIdx := strings.LastIndex(searchName, "."); dotIdx >= 0 {
				searchName = searchName[dotIdx+1:]
			}
			if col := nameColumn(lines[refPos.Line], searchName); col >= 0 {
				refPos.Character = utf16Offset(lines[refPos.Line], col) // LSP columns are UTF-16, not bytes
			}
		}
	}
	// Deleting is destructive, so "no references" must be verified, not
	// assumed. A server without references support answers [] for
	// everything, and so does one still indexing or one that only indexes
	// the files it has been shown.
	if !client.AwaitCapability(ctx, "referencesProvider") {
		return types.ErrorResult("cannot verify that the symbol is unused: this language server does not support find references. Check usages another way before deleting."), nil
	}
	loadHaskellUses(ctx, client, symbolPath)
	refs, err := client.GetReferences(ctx, fileURI, refPos, false)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("get references: %s", err)), nil
	}

	if len(refs) > 0 {
		return types.ErrorResult(fmt.Sprintf("symbol has %d references; cannot safely delete. Use find_references to see callers, update them first, then retry safe_delete_symbol.", len(refs))), nil
	}
	if reason := unverifiedNoReferences(ctx, client, loc.FilePath, symbolPath); reason != "" {
		return types.ErrorResult("not deleted: the server reported no references, but " + reason), nil
	}

	if client.IsHaskell() {
		loc.Range.Start = haskellCommentStart(loc.FilePath, loc.Range.Start)
	}

	// Delete the entire symbol range.
	edit := map[string]any{
		"changes": map[string]any{
			fileURI: []any{
				map[string]any{
					"range": map[string]any{
						"start": map[string]any{"line": loc.Range.Start.Line, "character": loc.Range.Start.Character},
						"end":   map[string]any{"line": loc.Range.End.Line, "character": loc.Range.End.Character},
					},
					"newText": "",
				},
			},
		},
	}

	if err := client.ApplyWorkspaceEdit(ctx, edit); err != nil {
		return types.ErrorResult(fmt.Sprintf("apply edit: %s", err)), nil
	}

	errCount, warnCount, verified := getDiagnosticsForFileStatus(ctx, client, loc.FilePath)
	hint := postEditDiagnosticsHint(errCount, warnCount, verified)
	hint += otherFileMentions(client, loc.FilePath, symbolPath)
	return appendHint(types.TextResult(fmt.Sprintf("Deleted symbol %q from %s", symbolPath, loc.FilePath)), hint), nil
}

// unverifiedNoReferences returns why an empty references answer cannot be
// trusted for a delete, or "" when it can: the workspace is still indexing,
// or the server only indexes files it was shown and some were not.
func unverifiedNoReferences(ctx context.Context, client *lsp.LSPClient, filePath, symbolPath string) string {
	if !client.IsWorkspaceLoaded() {
		return "the workspace is still being indexed, so references may be missing. Retry when indexing finishes (start_lsp with ready_timeout_seconds waits for it)."
	}
	if client.IsLean() || client.IsHaskell() {
		if note := uncoveredUses(ctx, client, symbolPath); note != "" {
			return note + "."
		}
		return ""
	}
	if note := noteIndexCoverage(ctx, client); note != "" {
		return note + ", so references in those files are not known."
	}
	return ""
}

// otherFileMentions names the other source files that mention the deleted
// symbol's name, for a note after the delete. A text match is not a
// reference (comments, strings, and other symbols of the same name all
// match), so it does not block the delete: a common name such as Close or
// String would make every such delete refuse. It is shown so a reference the
// server missed can be caught.
func otherFileMentions(client *lsp.LSPClient, filePath, symbolPath string) string {
	var others []string
	for _, p := range unrenamedMentions(client.RootDir(), filePath, symbolPath, nil) {
		if filepath.Clean(p) != filepath.Clean(filePath) {
			others = append(others, p)
		}
	}
	if len(others) == 0 {
		return ""
	}
	shown := others
	if len(shown) > 5 {
		shown = shown[:5]
	}
	return fmt.Sprintf(" Note: %d other file(s) mention %q (%s); the server counted none of them as references. If any is a real use, restore the symbol.",
		len(others), lastNamePart(symbolPath), strings.Join(shown, ", "))
}
