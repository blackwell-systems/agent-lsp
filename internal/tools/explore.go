// explore.go implements the explore_symbol composite tool handler.
// It combines hover info, call hierarchy, document symbols (source), and
// references into a single response for deep-dive symbol exploration.
package tools

import (
	"context"
	"fmt"
	"os"
	"strings"

	gcf "github.com/blackwell-systems/agent-lsp/internal/encoding/gcf"
	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
	gcfgo "github.com/blackwell-systems/gcf-go"
)

// exploreResult is the JSON response structure for explore_symbol.
type exploreResult struct {
	TypeInfo         string              `json:"type_info"`
	Source           *exploreSource      `json:"source,omitempty"`
	Callers          []exploreCaller     `json:"callers"`
	CallersCount     int                 `json:"callers_count"`
	References       exploreReferences   `json:"references"`
	TestCallersCount int                 `json:"test_callers_count"`
	// Warnings name the counts that were not actually checked (the server
	// lacks the capability, or the query failed), so a zero is not read as
	// "no callers" or "no references".
	Warnings []string `json:"warnings,omitempty"`
}

type exploreSource struct {
	SymbolName string `json:"symbol_name"`
	StartLine  int    `json:"start_line"`
	EndLine    int    `json:"end_line"`
	Source     string `json:"source"`
}

type exploreCaller struct {
	Name string `json:"name"`
	File string `json:"file"`
	Line int    `json:"line"`
}

type exploreReferences struct {
	Count    int      `json:"count"`
	TopFiles []string `json:"top_files"`
}

// HandleExploreSymbol orchestrates four LSP queries (hover, call hierarchy,
// document symbols, references) and returns a unified deep-dive result.
func HandleExploreSymbol(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	cleanPath, pathErr := ValidateFilePath(filePath, client.RootDir())
	if pathErr != nil {
		return types.ErrorResult(pathErr.Error()), nil
	}

	line, col, posErr := ExtractPositionWithPattern(args, cleanPath, client.RootDir())
	if posErr != nil {
		return types.ErrorResult(posErr.Error()), nil
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = "plaintext"
	}

	pos := types.Position{Line: line - 1, Character: col - 1}

	// 1. Hover info (type_info)
	typeInfo, wErr := WithDocument[string](ctx, client, cleanPath, languageID, func(fileURI string) (string, error) {
		return client.GetInfoOnLocation(ctx, fileURI, pos)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("explore_symbol (hover): %s", wErr)), nil
	}

	// 2. Call hierarchy incoming (callers)
	fileURI := CreateFileURI(cleanPath)
	var warnings []string
	var items []types.CallHierarchyItem
	if !client.AwaitCapability(ctx, "callHierarchyProvider") {
		warnings = append(warnings, "callers not checked: the language server does not support call hierarchy")
	} else if prepared, err := client.PrepareCallHierarchy(ctx, fileURI, pos); err != nil {
		warnings = append(warnings, "callers not checked: "+err.Error())
	} else {
		items = prepared
	}

	var callers []exploreCaller
	var testCallersCount int
	for _, item := range items {
		incoming, err := client.GetIncomingCalls(ctx, item)
		if err != nil {
			warnings = append(warnings, "callers incomplete: "+err.Error())
			continue
		}
		for _, call := range incoming {
			fp, fpErr := URIToFilePath(call.From.URI)
			if fpErr != nil {
				fp = call.From.URI
			}
			callers = append(callers, exploreCaller{
				Name: call.From.Name,
				File: fp,
				Line: call.From.Range.Start.Line + 1,
			})
			if isTestFile(fp) {
				testCallersCount++
			}
		}
	}
	callersCount := len(callers)
	// Limit callers to top 10
	if len(callers) > 10 {
		callers = callers[:10]
	}

	// 3. Document symbols + innermost symbol (source)
	var source *exploreSource
	symbols, symErr := client.GetDocumentSymbols(ctx, fileURI)
	if symErr == nil && len(symbols) > 0 {
		sym := findInnermostSymbol(symbols, line-1, col-1)
		if sym != nil {
			content, readErr := os.ReadFile(cleanPath)
			if readErr == nil {
				lines := strings.Split(string(content), "\n")
				start := sym.Range.Start.Line
				end := sym.Range.End.Line
				if start < 0 {
					start = 0
				}
				if end >= len(lines) {
					end = len(lines) - 1
				}
				src := strings.Join(lines[start:end+1], "\n")
				source = &exploreSource{
					SymbolName: sym.Name,
					StartLine:  start + 1,
					EndLine:    end + 1,
					Source:     src,
				}
			}
		}
	}

	// 4. References (count + top files)
	var locs []types.Location
	if !client.AwaitCapability(ctx, "referencesProvider") {
		warnings = append(warnings, "references not checked: the language server does not support find references")
	} else if found, err := client.GetReferences(ctx, fileURI, pos, false); err != nil {
		warnings = append(warnings, "references not checked: "+err.Error())
	} else {
		locs = found
	}
	refCount := len(locs)

	// Count references per file and collect top 5
	fileCounts := make(map[string]int)
	for _, loc := range locs {
		fp, fpErr := URIToFilePath(loc.URI)
		if fpErr != nil {
			continue
		}
		fileCounts[fp]++
		if isTestFile(fp) {
			testCallersCount++ // also count test references
		}
	}
	// Deduplicate: test callers already counted from call hierarchy, so
	// reset and recount just from references for accuracy.
	testCallersCount = 0
	for _, loc := range locs {
		fp, fpErr := URIToFilePath(loc.URI)
		if fpErr != nil {
			continue
		}
		if isTestFile(fp) {
			testCallersCount++
		}
	}

	// Sort files by reference count (simple selection of top 5)
	topFiles := topNFiles(fileCounts, 5)

	result := exploreResult{
		TypeInfo:         typeInfo,
		Source:           source,
		Callers:          callers,
		CallersCount:     callersCount,
		References:       exploreReferences{Count: refCount, TopFiles: topFiles},
		TestCallersCount: testCallersCount,
		Warnings:         warnings,
	}

	var encoded types.ToolResult
	var err error
	if OutputFormatFromContext(ctx) == "gcf" {
		encoded, err = EncodeResult(ctx, buildExplorePayload(result, cleanPath))
	} else {
		encoded, err = EncodeResult(ctx, result)
	}
	if err == nil && len(warnings) > 0 {
		// Also as a hint, which every output format carries.
		encoded = appendHint(encoded, "Not verified: "+strings.Join(warnings, "; ")+". A zero count here does not mean none.")
	}
	return encoded, err
}

// buildExplorePayload converts an exploreResult into a graph Payload.
func buildExplorePayload(result exploreResult, filePath string) *gcfgo.Payload {
	var symbols []gcfgo.Symbol
	var edges []gcfgo.Edge

	// Target symbol (distance 0) - use source symbol name if available
	targetName := "target"
	if result.Source != nil {
		targetName = result.Source.SymbolName
	}
	targetQN := gcf.QualifiedName(filePath, targetName)
	symbols = append(symbols, gcfgo.Symbol{
		QualifiedName: targetQN,
		Kind:          "function",
		Score:         1.0,
		Provenance:    "lsp_resolved",
		Distance:      0,
		Signature:     result.TypeInfo,
	})

	// Callers (distance 1)
	for i, c := range result.Callers {
		qn := gcf.QualifiedName(c.File, c.Name)
		score := max(0.1, 0.9-float64(i)*0.05)
		symbols = append(symbols, gcfgo.Symbol{
			QualifiedName: qn,
			Kind:          "function",
			Score:         score,
			Provenance:    "lsp_resolved",
			Distance:      1,
		})
		edges = append(edges, gcfgo.Edge{
			Source:   qn,
			Target:   targetQN,
			EdgeType: "calls",
		})
	}

	return gcf.BuildGraphPayload("explore_symbol", symbols, edges)
}

// topNFiles returns the top N files by reference count.
func topNFiles(fileCounts map[string]int, n int) []string {
	type fileCount struct {
		path  string
		count int
	}
	var sorted []fileCount
	for path, count := range fileCounts {
		sorted = append(sorted, fileCount{path, count})
	}
	// Simple selection sort for small N
	for i := 0; i < len(sorted) && i < n; i++ {
		maxIdx := i
		for j := i + 1; j < len(sorted); j++ {
			if sorted[j].count > sorted[maxIdx].count {
				maxIdx = j
			}
		}
		sorted[i], sorted[maxIdx] = sorted[maxIdx], sorted[i]
	}
	limit := n
	if limit > len(sorted) {
		limit = len(sorted)
	}
	result := make([]string, limit)
	for i := 0; i < limit; i++ {
		result[i] = sorted[i].path
	}
	return result
}
