// navigation.go implements MCP tool handlers for code navigation:
// go_to_definition, go_to_type_definition, go_to_implementation,
// go_to_declaration, and find_references.
//
// All navigation handlers follow the same pattern: validate args, open the
// document via WithDocument, call the corresponding LSP method, and format
// the resulting locations into 1-indexed file:line:column tuples.
//
// LSP returns 0-indexed positions (per the spec); all handlers convert to
// 1-indexed before returning to the MCP client. This matches editor conventions
// and is less error-prone for AI agents.
package tools

import (
	"context"
	"fmt"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// formatLocations converts a slice of LSP Location values to FormattedLocation,
// converting URIs to file paths and converting to 1-indexed positions.
func formatLocations(locs []types.Location) ([]types.FormattedLocation, error) {
	result := make([]types.FormattedLocation, 0, len(locs))
	for _, loc := range locs {
		fp, err := URIToFilePath(loc.URI)
		if err != nil {
			return nil, fmt.Errorf("converting URI %s: %w", loc.URI, err)
		}
		result = append(result, types.FormattedLocation{
			FilePath:  fp,
			StartLine: loc.Range.Start.Line + 1,
			StartCol:  loc.Range.Start.Character + 1,
			EndLine:   loc.Range.End.Line + 1,
			EndCol:    loc.Range.End.Character + 1,
		})
	}
	return result, nil
}

// locationsResult marshals formatted locations into a ToolResult.
func locationsResult(ctx context.Context, locs []types.Location) (types.ToolResult, error) {
	formatted, err := formatLocations(locs)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("formatting locations: %s", err)), nil
	}
	// Locations are tabular data (file, line, column, end_line, end_column), not a
	// symbol graph. EncodeResult routes a non-Payload value to GCF's tabular
	// encoder under gcf mode (and to JSON otherwise), preserving the real position
	// of every result. A graph payload cannot carry line/column (gcfgo.Symbol has
	// no position field), which previously forced synthetic "ref_N"/"var"
	// placeholders that dropped the location entirely (issue #27).
	return EncodeResult(ctx, formatted)
}

// HandleGetReferences retrieves all references to the symbol at the given location.
func HandleGetReferences(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "referencesProvider", "find references"); !ok {
		return r, nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	line, col, err := ExtractPositionWithPattern(args, filePath, client.RootDir())
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	includeDecl := false
	if v, ok := args["include_declaration"].(bool); ok {
		includeDecl = v
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = "plaintext"
	}

	fileURI := CreateFileURI(filePath)
	locs, wErr := WithDocument[[]types.Location](ctx, client, filePath, languageID, func(fURI string) ([]types.Location, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetReferences(ctx, fURI, pos, includeDecl)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("find_references: %s", wErr)), nil
	}
	fallbackUsed := false
	if len(locs) == 0 {
		var fLocs []types.Location
		fLocs, fallbackUsed, wErr = fuzzyPositionFallback(ctx, client, fileURI, line, col, client.RootDir(), func(pos types.Position) ([]types.Location, error) {
			return client.GetReferences(ctx, fileURI, pos, includeDecl)
		})
		if wErr != nil {
			return types.ErrorResult(fmt.Sprintf("find_references (fuzzy): %s", wErr)), nil
		}
		locs = fLocs
	}
	res, err := locationsResult(ctx, locs)
	if err != nil {
		return res, err
	}
	leanNote := ""
	if client.IsLean() {
		leanNote = leanUnindexedNote(client, renamedSymbolAt(filePath, client.RootDir(), line, col))
	}
	if len(locs) == 0 {
		hint := referencesEmptyHint
		if leanNote != "" {
			hint += " Note: " + leanNote + "."
		} else if note := noteIndexCoverage(ctx, client); note != "" && !client.IsLean() {
			hint += " Note: " + note + "."
		}
		return appendHint(res, hint), nil
	}
	if fallbackUsed {
		return appendHint(res, fuzzyFallbackProvenanceHint), nil
	}
	if leanNote != "" {
		return appendHint(res, "INCOMPLETE: "+leanNote+"."), nil
	}
	return appendHint(res, "Use blast_radius for blast radius with test/non-test partitioning."), nil
}

// referencesEmptyHint qualifies an empty find_references result. An empty
// result has at least two causes — the symbol is genuinely unreferenced, or
// the language server could not resolve references for this position (index
// state, cross-file limitations, servers that only index opened documents).
// The unconditional dead-code claim was a false positive pushing agents toward
// deleting used code. (issue #38)
const referencesEmptyHint = "No references found. This may be dead code, or the language server could not resolve references for this position — use /lsp-dead-code to verify."

// fuzzyFallbackProvenanceHint marks results that the tool could not resolve
// directly and instead produced via the fuzzy position fallback, so agents can
// distrust them accordingly. (issue #40)
const fuzzyFallbackProvenanceHint = "Result produced via fuzzy position fallback — verify the symbol identity before use."

// HandleGoToDefinition finds the definition of the symbol at the given location.
func HandleGoToDefinition(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "definitionProvider", "go to definition"); !ok {
		return r, nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	// position_pattern is advertised in the schema; resolve it like the
	// other navigation tools instead of reading only line/column.
	line, col, err := ExtractPositionWithPattern(args, filePath, client.RootDir())
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = "plaintext"
	}

	fileURI := CreateFileURI(filePath)
	locs, wErr := WithDocument[[]types.Location](ctx, client, filePath, languageID, func(fURI string) ([]types.Location, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetDefinition(ctx, fURI, pos)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("go_to_definition: %s", wErr)), nil
	}
	fallbackUsed := false
	if len(locs) == 0 {
		var fLocs []types.Location
		fLocs, fallbackUsed, wErr = fuzzyPositionFallback(ctx, client, fileURI, line, col, client.RootDir(), func(pos types.Position) ([]types.Location, error) {
			return client.GetDefinition(ctx, fileURI, pos)
		})
		if wErr != nil {
			return types.ErrorResult(fmt.Sprintf("go_to_definition (fuzzy): %s", wErr)), nil
		}
		locs = fLocs
	}
	res, err := locationsResult(ctx, locs)
	if err != nil {
		return res, err
	}
	if fallbackUsed {
		return appendHint(res, fuzzyFallbackProvenanceHint), nil
	}
	return appendHint(res, "Use inspect_symbol at the definition for type details and documentation."), nil
}

// HandleGoToTypeDefinition finds the type definition of the symbol at the given location.
func HandleGoToTypeDefinition(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "typeDefinitionProvider", "go to type definition"); !ok {
		return r, nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	line, col, err := extractPosition(args)
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = "plaintext"
	}

	locs, wErr := WithDocument[[]types.Location](ctx, client, filePath, languageID, func(fileURI string) ([]types.Location, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetTypeDefinition(ctx, fileURI, pos)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("go_to_type_definition: %s", wErr)), nil
	}
	return locationsResult(ctx, locs)
}

// HandleGoToImplementation finds implementations of the symbol at the given location.
func HandleGoToImplementation(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "implementationProvider", "go to implementation"); !ok {
		return r, nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	line, col, err := extractPosition(args)
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = "plaintext"
	}

	locs, wErr := WithDocument[[]types.Location](ctx, client, filePath, languageID, func(fileURI string) ([]types.Location, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetImplementation(ctx, fileURI, pos)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("go_to_implementation: %s", wErr)), nil
	}
	res, err := locationsResult(ctx, locs)
	if err != nil {
		return res, err
	}
	return appendHint(res, "Use find_references on an implementation to see its callers."), nil
}

// HandleGoToDeclaration finds the declaration of the symbol at the given location.
func HandleGoToDeclaration(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "declarationProvider", "go to declaration"); !ok {
		return r, nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	line, col, err := extractPosition(args)
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = "plaintext"
	}

	locs, wErr := WithDocument[[]types.Location](ctx, client, filePath, languageID, func(fileURI string) ([]types.Location, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetDeclaration(ctx, fileURI, pos)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("go_to_declaration: %s", wErr)), nil
	}
	return locationsResult(ctx, locs)
}
