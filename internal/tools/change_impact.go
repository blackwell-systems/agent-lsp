// change_impact.go implements the blast_radius MCP tool for blast-radius
// analysis. Given a list of changed files, it:
//
//  1. Opens each file and retrieves its exported symbols (GetDocumentSymbols).
//  2. Warms the workspace with one blocking reference query.
//  3. Calls GetReferencesRaw for each exported symbol IN PARALLEL.
//  4. Partitions callers into test files vs non-test callers.
//  5. Extracts enclosing test function names for test references.
//
// The result tells the agent which code paths are affected by the change,
// enabling informed decisions about whether to proceed with an edit or halt
// due to excessive blast radius.
//
// Optionally, include_transitive follows one additional level of indirection:
// for each non-test caller, find its callers too.
package tools

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/config"
	gcf "github.com/blackwell-systems/agent-lsp/internal/encoding/gcf"
	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
	gcfgo "github.com/blackwell-systems/gcf-go"
)

// isTestFile returns true if the given path looks like a test file.
func isTestFile(path string) bool {
	if strings.HasSuffix(path, ".gleam") {
		if strings.HasSuffix(path, "_test.gleam") {
			return true
		}
		root, language, err := config.InferWorkspaceRoot(path)
		if err != nil || language != "gleam" {
			return false
		}
		relative, err := filepath.Rel(root, path)
		return err == nil && strings.HasPrefix(filepath.ToSlash(relative), "test/")
	}
	if ext := filepath.Ext(path); ext == ".hs" || ext == ".lhs" {
		if name := strings.TrimSuffix(filepath.Base(path), ext); strings.HasSuffix(name, "Spec") || strings.HasSuffix(name, "Test") {
			return true
		}
		root, _, err := config.InferWorkspaceRoot(path)
		if err != nil || root == "" {
			return false
		}
		relative, err := filepath.Rel(root, path)
		top, _, _ := strings.Cut(filepath.ToSlash(relative), "/")
		return err == nil && (top == "test" || top == "tests")
	}
	if strings.HasSuffix(path, "_test.go") {
		return true
	}
	if strings.Contains(path, ".test.") || strings.Contains(path, ".spec.") {
		return true
	}
	if strings.HasPrefix(filepath.Base(path), "test_") {
		return true
	}
	return false
}

// symbolRef is a reference to a named symbol at a file location.
type symbolRef struct {
	Name string `json:"name"`
	File string `json:"file"`
	Line int    `json:"line"`
}

// exportedSymbol holds a symbol and its position for batch reference queries.
type exportedSymbol struct {
	Name     string
	File     string
	LangID   string
	Position types.Position
	Line     int // 1-indexed for output
}

// symbolRefs holds the references found for a single symbol.
type symbolRefs struct {
	Symbol  exportedSymbol
	Locs    []types.Location
	Warning string
}

// maxConcurrentRefs is the worker pool size for parallel reference queries.
// 16 keeps the gopls request queue saturated without flooding it. gopls has
// limited internal concurrency, so values above ~24 show diminishing returns.
const maxConcurrentRefs = 16

// HandleGetChangeImpact enumerates exported symbols in each changed file via
// GetDocumentSymbols, calls GetReferencesRaw in parallel for each symbol,
// partitions results into test files vs non-test callers, and extracts
// enclosing test function names for test references.
// changeImpactTimeout caps the entire blast_radius operation. Prevents
// indefinite blocking when gopls is slow to index a new workspace.
const changeImpactTimeout = 90 * time.Second

func HandleGetChangeImpact(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	ci, errResult := analyzeChangeImpact(ctx, client, args)
	if errResult != nil {
		return *errResult, nil
	}
	return ci.encode(ctx)
}

// changeImpact is the result of analyzeChangeImpact, before encoding.
type changeImpact struct {
	changedSymbols []symbolRef
	symbols        []symbolWithCallers // each changed symbol with its own callers
	testFiles      []string
	testFunctions  []symbolRef
	nonTestCallers []symbolRef
	summary        string
	warnings       []string
}

func impactError(msg string) *types.ToolResult {
	r := types.ErrorResult(msg)
	return &r
}

// analyzeChangeImpact finds the changed files' symbols and their callers. The
// second result is the error to return to the agent, nil on success.
func analyzeChangeImpact(ctx context.Context, client *lsp.LSPClient, args map[string]any) (*changeImpact, *types.ToolResult) {
	if err := CheckInitialized(client); err != nil {
		return nil, impactError(err.Error())
	}

	// Apply overall timeout so the tool never blocks indefinitely.
	ctx, cancel := context.WithTimeout(ctx, changeImpactTimeout)
	defer cancel()

	// Decode changed_files (arrives as []any from JSON).
	rawFiles, ok := args["changed_files"].([]any)
	if !ok || len(rawFiles) == 0 {
		return nil, impactError("changed_files is required")
	}
	changedFiles := make([]string, 0, len(rawFiles))
	for _, v := range rawFiles {
		s, ok := v.(string)
		if !ok || s == "" {
			continue
		}
		changedFiles = append(changedFiles, s)
	}
	if len(changedFiles) == 0 {
		return nil, impactError("changed_files is required")
	}

	includeTransitive := false
	if v, ok := args["include_transitive"].(bool); ok {
		includeTransitive = v
	}

	scope := "exported"
	if v, ok := args["scope"].(string); ok && v != "" {
		scope = v
	}

	filter := ""
	if v, ok := args["filter"].(string); ok && v != "" {
		filter = v
	}

	for _, required := range []string{"documentSymbolProvider", "referencesProvider"} {
		if !client.AwaitCapability(ctx, required) {
			return nil, impactError("blast_radius requires " + required + "; inspect get_server_capabilities for supported operations")
		}
	}

	// Phase 1: Collect all exported symbols from all changed files.
	// Only collects top-level exports (functions, types, variables, constants).
	// Struct fields are excluded: they aren't independently callable and their
	// references are noise that inflates the symbol count.
	var allExports []exportedSymbol
	var allDocSymbols []types.DocumentSymbol // retained for sync-guarded detection
	filesBySymbol := make(map[string]string) // symbol name -> file path
	var warnings []string
	analyzedFiles := 0

	for _, file := range changedFiles {
		langID := client.LanguageIDForFile(file)
		symbols, err := WithDocument[[]types.DocumentSymbol](ctx, client, file, langID, func(fURI string) ([]types.DocumentSymbol, error) {
			return client.GetDocumentSymbols(ctx, fURI)
		})
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("warning: could not get symbols for %s: %s", file, err))
			continue
		}
		analyzedFiles++
		allDocSymbols = append(allDocSymbols, symbols...)
		for _, sym := range symbols {
			filesBySymbol[sym.Name] = file
		}
		// Some servers report a FLAT documentSymbol list with parameters,
		// locals, and fields as top-level siblings carrying callable kinds
		// (observed with mql-lsp-server v2.5.0, which reports params/locals
		// as SymbolKind Function). Rebuild the hierarchy by range containment
		// so the depth-based nested-symbol filtering below can apply; for
		// servers that already nest children this is a no-op
		// (every child lies within its parent's range).
		nested := renestFlatSymbols(symbols)
		if scope == "all" {
			collectAllSymbols(nested, file, langID, &allExports, true)
		} else {
			collectExportedSymbols(nested, file, langID, &allExports, true, 0, 0)
		}
	}

	if analyzedFiles == 0 {
		return nil, impactError("Could not analyze any changed files. " + strings.Join(warnings, "; "))
	}

	coverageNote := ""
	if len(allExports) > 0 {
		names := make([]string, len(allExports))
		for i, e := range allExports {
			names[i] = e.Name
		}
		coverageNote = uncoveredUses(ctx, client, names...)
	}

	// Phase 1.5: Warmup. The first reference query on a cold workspace forces
	// the language server to complete its full package/module load. Subsequent
	// queries are fast. We do one blocking query (with full WaitForFileIndexed)
	// on the first symbol to absorb the cold-start cost. The result is kept
	// and used in Phase 2 so we don't re-query the same symbol.
	var warmupResult *symbolRefs
	if len(allExports) > 0 {
		first := allExports[0]
		locs, err := WithDocument[[]types.Location](ctx, client, first.File, first.LangID, func(fURI string) ([]types.Location, error) {
			return client.GetReferences(ctx, fURI, first.Position, false)
		})
		ref := symbolRefs{Symbol: first, Locs: locs}
		if err != nil {
			ref.Warning = fmt.Sprintf("warning: GetReferences failed for %s in %s: %s", first.Name, first.File, err)
		}
		warmupResult = &ref
	}

	// Phase 2: Query references for remaining symbols in parallel.
	// Skip the first symbol (already queried in warmup).
	remaining := allExports
	if len(remaining) > 0 {
		remaining = remaining[1:]
	}
	refResults := queryReferencesParallel(ctx, client, remaining)

	// Prepend the warmup result so all symbols are in order.
	if warmupResult != nil {
		refResults = append([]symbolRefs{*warmupResult}, refResults...)
	}

	// Phase 3: Partition results into test vs non-test callers.
	var changedSymbols []symbolRef
	testFilesSet := map[string]bool{}
	testFuncSet := map[string]bool{} // dedup key: "file:name"
	var testFunctions []symbolRef
	var nonTestCallers []symbolRef
	var refWarnings []string

	// Cache for test file symbols to avoid redundant GetDocumentSymbols calls.
	testSymbolCache := &sync.Map{}

	// Per-symbol caller partitioning: each changed symbol gets its own
	// test_callers and non_test_callers lists so agents know which tests
	// cover which specific function/method.
	var symbolsWithCallers []symbolWithCallers

	// Build a set of sync-guarded struct types by scanning the document symbols
	// already fetched in Phase 1. A struct is sync-guarded if it contains a
	// field whose type name includes "Mutex", "RWMutex", "Lock", "synchronized",
	// "Atomic", or "sync.". This is a heuristic across language families.
	syncGuardedTypes := buildSyncGuardedSet(allDocSymbols, filesBySymbol)

	for _, ref := range refResults {
		entry := symbolWithCallers{
			symbolRef: symbolRef{
				Name: ref.Symbol.Name,
				File: ref.Symbol.File,
				Line: ref.Symbol.Line,
			},
			SyncGuarded: isSyncGuardedSymbol(ref.Symbol.Name, syncGuardedTypes),
			Unverified:  ref.Warning != "",
		}

		if ref.Warning != "" {
			refWarnings = append(refWarnings, ref.Warning)
		}

		for _, loc := range ref.Locs {
			refPath, err := URIToFilePath(loc.URI)
			if err != nil {
				continue
			}
			if refPath == ref.Symbol.File && client.IsHaskell() && loc.Range.Start.Line <= haskellHeaderEnd(refPath) {
				continue // listed in its own module's exports, which is not a use
			}
			if isTestFile(refPath) {
				testFilesSet[refPath] = true
				enclosing := findEnclosingTestFunction(ctx, client, testSymbolCache, refPath, loc.Range.Start.Line)
				if enclosing != nil {
					key := fmt.Sprintf("%s:%s", refPath, enclosing.Name)
					if !testFuncSet[key] {
						testFuncSet[key] = true
						testRef := symbolRef{
							Name: enclosing.Name,
							File: refPath,
							Line: enclosing.SelectionRange.Start.Line + 1,
						}
						testFunctions = append(testFunctions, testRef)
						entry.TestCallers = append(entry.TestCallers, testRef)
					}
				}
			} else {
				// Attribute the caller to the enclosing callable in the caller
				// file — ref.Symbol.Name is the QUERIED symbol's name, and using
				// it as the caller name made every caller look like the target
				// itself (issue #53: misattributed callers + degenerate edges).
				callerName := ref.Symbol.Name
				if enc := findEnclosingCaller(ctx, client, testSymbolCache, refPath, loc.Range.Start); enc != nil {
					callerName = enc.Name
				}
				callerRef := symbolRef{
					Name: callerName,
					File: refPath,
					Line: loc.Range.Start.Line + 1,
				}
				nonTestCallers = append(nonTestCallers, callerRef)
				entry.NonTestCallers = append(entry.NonTestCallers, callerRef)
			}
		}

		changedSymbols = append(changedSymbols, symbolRef{
			Name: ref.Symbol.Name,
			File: ref.Symbol.File,
			Line: ref.Symbol.Line,
		})

		// Apply filter: "untested" keeps only symbols with non-test callers
		// but zero test callers (active in production, no test coverage).
		if filter == "untested" {
			if len(entry.NonTestCallers) == 0 || len(entry.TestCallers) > 0 {
				continue
			}
		}

		symbolsWithCallers = append(symbolsWithCallers, entry)
	}

	// Phase 3.5: Transitive references (if requested).
	// Batched and parallelized like Phase 2.
	if includeTransitive && len(nonTestCallers) > 0 {
		var transitiveSymbols []exportedSymbol
		for _, caller := range nonTestCallers {
			transitiveSymbols = append(transitiveSymbols, exportedSymbol{
				Name:   caller.Name,
				File:   caller.File,
				LangID: client.LanguageIDForFile(caller.File),
				Position: types.Position{
					Line:      caller.Line - 1, // convert back to 0-indexed
					Character: 0,
				},
				Line: caller.Line,
			})
		}
		transitiveResults := queryReferencesParallel(ctx, client, transitiveSymbols)
		for _, ref := range transitiveResults {
			for _, loc := range ref.Locs {
				tPath, tErr := URIToFilePath(loc.URI)
				if tErr != nil {
					continue
				}
				if isTestFile(tPath) {
					testFilesSet[tPath] = true
				}
			}
		}
	}

	// Build testFiles slice from the set.
	testFiles := make([]string, 0, len(testFilesSet))
	for f := range testFilesSet {
		testFiles = append(testFiles, f)
	}

	warnings = append(warnings, refWarnings...)
	if coverageNote != "" {
		warnings = append(warnings, "warning: "+coverageNote)
	}

	// Build summary.
	summary := fmt.Sprintf("Found %d changed symbols with %d test references across %d test files.",
		len(changedSymbols), len(testFunctions), len(testFiles))
	if len(warnings) > 0 {
		summary += " Warnings: " + strings.Join(warnings, "; ")
	}

	return &changeImpact{
		changedSymbols: changedSymbols,
		symbols:        symbolsWithCallers,
		testFiles:      testFiles,
		testFunctions:  testFunctions,
		nonTestCallers: nonTestCallers,
		summary:        summary,
		warnings:       warnings,
	}, nil
}

// encode renders the blast_radius result in the caller's output format.
func (ci *changeImpact) encode(ctx context.Context) (types.ToolResult, error) {
	response := map[string]any{
		"changed_symbols":  ci.changedSymbols,
		"affected_symbols": ci.symbols,
		"test_files":       ci.testFiles,
		"test_functions":   ci.testFunctions,
		"non_test_callers": ci.nonTestCallers,
		"summary":          ci.summary,
		"warnings":         ci.warnings,
	}

	impactHint := "Review high-callers symbols before making changes."
	if len(ci.warnings) > 0 {
		impactHint = fmt.Sprintf("%d warnings encountered during analysis. %s", len(ci.warnings), impactHint)
	}

	// Graph-profile: build a *gcf.Payload for structured graph output.
	if OutputFormatFromContext(ctx) == "gcf" {
		payload := buildChangeImpactPayload(ci.symbols, ci.testFunctions)
		result, err := EncodeResult(ctx, payload)
		if err != nil {
			return types.ErrorResult(fmt.Sprintf("encoding response: %s", err)), nil
		}
		if len(ci.warnings) > 0 {
			result.Content = append(result.Content, types.ContentItem{Type: "text", Text: strings.Join(ci.warnings, "\n")})
		}
		return appendHint(result, impactHint), nil
	}

	result, err := EncodeResult(ctx, response)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("encoding response: %s", err)), nil
	}
	return appendHint(result, impactHint), nil
}

// positionLE reports whether position a sorts at or before position b.
func positionLE(a, b types.Position) bool {
	if a.Line != b.Line {
		return a.Line < b.Line
	}
	return a.Character <= b.Character
}

// rangeContains reports whether outer fully encloses inner. Identical ranges
// do NOT count as containment (two symbols cannot be each other's parent).
func rangeContains(outer, inner types.Range) bool {
	if !positionLE(outer.Start, inner.Start) {
		return false
	}
	if !positionLE(inner.End, outer.End) {
		return false
	}
	return outer != inner
}

// insertNested inserts sym into root's subtree when root's range encloses
// sym's range, choosing the innermost enclosing container. Returns the
// (possibly modified) root and whether the symbol was placed.
func insertNested(root *types.DocumentSymbol, sym types.DocumentSymbol) (types.DocumentSymbol, bool) {
	if !rangeContains(root.Range, sym.Range) {
		return *root, false
	}
	for i := range root.Children {
		if updated, ok := insertNested(&root.Children[i], sym); ok {
			root.Children[i] = updated
			return *root, true
		}
	}
	// Placement here is what "re-nesting" means: the symbol arrived as a
	// top-level sibling of a flat list and is being given a synthetic parent.
	// collectExportedSymbols and stripNonCallableSymbols use this mark to
	// keep parameter/local shapes from becoming blast-radius targets or
	// caller attributions.
	sym.Renested = true
	root.Children = append(root.Children, sym)
	return *root, true
}

// renestFlatSymbols rebuilds parent/child nesting for language servers that
// return a FLAT textDocument/documentSymbol list, publishing parameters,
// locals, and fields as top-level siblings with callable kinds (observed with
// mql-lsp-server v2.5.0: params/locals come back as SymbolKind Function
// siblings of the enclosing function). Nesting is recovered by range
// containment: a symbol whose range lies inside another symbol's range
// becomes a child of the innermost enclosing container. With the hierarchy
// restored, the depth-based nested-symbol filtering in collectExportedSymbols
// (#41/#49) applies to flat servers exactly as it does to nested ones.
//
// Trees that are already properly nested pass through structurally: every
// child lies within its parent's range, so containment re-insertion
// reproduces the original shape (with children sorted by position).
func renestFlatSymbols(syms []types.DocumentSymbol) []types.DocumentSymbol {
	if len(syms) < 2 {
		return syms
	}
	ordered := make([]types.DocumentSymbol, len(syms))
	copy(ordered, syms)
	// Sort by start position; break ties by longer (outer) range first so a
	// container is always inserted before anything it encloses.
	sort.SliceStable(ordered, func(i, j int) bool {
		a, b := ordered[i].Range.Start, ordered[j].Range.Start
		if a.Line != b.Line {
			return a.Line < b.Line
		}
		if a.Character != b.Character {
			return a.Character < b.Character
		}
		ae, be := ordered[i].Range.End, ordered[j].Range.End
		if ae.Line != be.Line {
			return ae.Line > be.Line
		}
		return ae.Character > be.Character
	})

	var roots []types.DocumentSymbol
	for _, sym := range ordered {
		placed := false
		for i := range roots {
			if updated, ok := insertNested(&roots[i], sym); ok {
				roots[i] = updated
				placed = true
				break
			}
		}
		if !placed {
			roots = append(roots, sym)
		}
	}
	return roots
}

// nestedCallableKinds is the set of LSP SymbolKind values that remain valid
// blast-radius targets when they appear NESTED (depth > 0) inside another
// symbol. Several language servers (observed with mql-lsp-server v2.4.2) nest
// parameters and local variables as children of functions in
// textDocument/documentSymbol, so scope=exported restricts nested symbols to
// container/callable kinds and leaves locals (13 Variable), fields (8 Field),
// properties (7 Property), enum members (22 EnumMember), and literal-ish kinds
// (15-21) out. Constants (14) are an exception: they only stay targetable when
// their parent is a container kind (see constantContainerKinds) — a constant
// declared inside a function is a local implementation detail.
// scope=all (collectAllSymbols) legitimately wants the excluded nested symbols
// (fields excepted, which stay excluded there too) for dead-code detection of
// internal helpers and is unaffected.
// 12 Function, 2 Module, 3 Namespace, 4 Package, 5 Class, 6 Method,
// 9 Constructor, 10 Enum, 11 Interface, 14 Constant, 23 Struct, 24 Event.
var nestedCallableKinds = map[types.SymbolKind]bool{
	2: true, 3: true, 4: true, 5: true, 6: true, 9: true,
	10: true, 11: true, 12: true, 14: true, 23: true, 24: true,
}

// paramLocalKinds are the SymbolKind shapes flat servers use when publishing
// parameters and locals as top-level entries: Function (12 — mql-lsp-server
// v2.5.0 reports params/locals as SymbolKind Function) and Variable (13).
// Combined with DocumentSymbol.Renested they identify re-nested parameter and
// local shapes so they neither become blast-radius targets nor win caller
// attribution, while genuinely nested functions (hierarchical servers,
// unmarked) keep the existing filtering.
var paramLocalKinds = map[types.SymbolKind]bool{12: true, 13: true}

// callableParentKinds are the parents a re-nested parameter/local shape can
// belong to: Method (6), Constructor (9), Function (12). A re-nested Function
// under a class, namespace, or module is a real member function, not a
// parameter, and must stay a target and a caller candidate.
var callableParentKinds = map[types.SymbolKind]bool{6: true, 9: true, 12: true}

// constantContainerKinds is the set of parent SymbolKinds inside which a
// nested Constant (14) stays a legitimate blast-radius target: class, struct,
// enum, namespace, module, package, interface, and event bodies. A constant
// declared inside a function or method is a local detail and is excluded from
// scope=exported.
var constantContainerKinds = map[types.SymbolKind]bool{
	2: true, 3: true, 4: true, 5: true, 10: true, 11: true, 23: true, 24: true,
}

// collectExportedSymbols walks a DocumentSymbol tree and appends exported symbols
// to the provided slice. For Go, only uppercase symbols are exported.
// If recurseIntoChildren is false, struct fields and method children are skipped
// to avoid inflating the symbol count with non-independently-callable members.
// depth is the current nesting level: top-level symbols (depth == 0) keep every
// kind except fields, while nested symbols (depth > 0) are restricted to
// nestedCallableKinds so parameters, locals, and other non-callable members do
// not become blast-radius targets.
func collectExportedSymbols(syms []types.DocumentSymbol, filePath, langID string, out *[]exportedSymbol, recurseIntoChildren bool, depth int, parentKind types.SymbolKind) {
	// Cache source lines for resolving symbol name positions.
	// gopls returns SelectionRange.Start pointing to the keyword (e.g., "func")
	// rather than the identifier name for functions and methods. We resolve the
	// actual column by finding the symbol name in the source line.
	var sourceLines []string
	if data, err := os.ReadFile(filePath); err == nil {
		sourceLines = strings.Split(string(data), "\n")
	}

	for _, sym := range syms {
		// Skip struct fields (kind 8): they're not independently callable and
		// inflate the symbol count without adding blast-radius value.
		if sym.Kind == 8 {
			continue
		}
		// Nested symbols are only legitimate blast-radius targets when they are
		// independently callable/container kinds. Skip excluded nested symbols
		// WITHOUT recursing: a parameter has no callable children, so descending
		// would only surface more noise.
		if depth > 0 && !nestedCallableKinds[sym.Kind] {
			continue
		}
		// A re-nested parameter/local shape (a flat server publishing them
		// with a callable kind) is not an independent blast-radius target.
		// Genuinely nested children carry no Renested mark and pass through.
		if depth > 0 && sym.Renested && paramLocalKinds[sym.Kind] && callableParentKinds[parentKind] {
			continue
		}
		// A nested constant stays a target only when its parent is a container
		// (class constant, enum member constant, ...); a function-local constant
		// is a local implementation detail. (issue #41 review follow-up)
		if depth > 0 && sym.Kind == 14 && !constantContainerKinds[parentKind] {
			continue
		}
		// For Go, check if the symbol is exported. Method names from gopls
		// include the receiver prefix (e.g., "(*Hub).SetSender"), so extract
		// the actual name after the last dot before checking case.
		exportName := sym.Name
		if dotIdx := strings.LastIndex(exportName, "."); dotIdx >= 0 {
			exportName = exportName[dotIdx+1:]
		}
		exported := langID != "go" || (len(exportName) > 0 && exportName[0] >= 'A' && exportName[0] <= 'Z')
		if exported {
			line := sym.SelectionRange.Start.Line
			char := sym.SelectionRange.Start.Character

			// Resolve actual column of the symbol name in the source line.
			// For methods, strip the receiver prefix (e.g., "(*LSPClient).Shutdown" -> "Shutdown").
			searchName := sym.Name
			if dotIdx := strings.LastIndex(searchName, "."); dotIdx >= 0 {
				searchName = searchName[dotIdx+1:]
			}
			if line < len(sourceLines) {
				if col := nameColumn(sourceLines[line], searchName); col >= 0 {
					char = utf16Offset(sourceLines[line], col) // LSP columns are UTF-16, not bytes
				}
			}

			*out = append(*out, exportedSymbol{
				Name:   sym.Name,
				File:   filePath,
				LangID: langID,
				Position: types.Position{
					Line:      line,
					Character: char,
				},
				Line: line + 1,
			})
		}
		if recurseIntoChildren {
			collectExportedSymbols(sym.Children, filePath, langID, out, true, depth+1, sym.Kind)
		}
	}
}

// nameColumn returns the byte offset of name in line, as a whole word when it
// occurs as one: in "def f (x)" the symbol f is not the last letter of def.
func nameColumn(line, name string) int {
	if word := wholeWord(name); word != nil {
		if m := word.FindStringSubmatchIndex(line); m != nil {
			return m[4]
		}
	}
	return strings.Index(line, name)
}

// collectAllSymbols walks a DocumentSymbol tree and appends ALL symbols
// (exported and unexported) to the provided slice. Used when scope="all"
// is requested for dead code detection of internal helpers.
// Struct fields (kind 8) are still excluded.
func collectAllSymbols(syms []types.DocumentSymbol, filePath, langID string, out *[]exportedSymbol, recurseIntoChildren bool) {
	var sourceLines []string
	if data, err := os.ReadFile(filePath); err == nil {
		sourceLines = strings.Split(string(data), "\n")
	}

	for _, sym := range syms {
		if sym.Kind == 8 {
			continue
		}
		line := sym.SelectionRange.Start.Line
		char := sym.SelectionRange.Start.Character

		searchName := sym.Name
		if dotIdx := strings.LastIndex(searchName, "."); dotIdx >= 0 {
			searchName = searchName[dotIdx+1:]
		}
		if line < len(sourceLines) {
			if col := nameColumn(sourceLines[line], searchName); col >= 0 {
				char = utf16Offset(sourceLines[line], col) // LSP columns are UTF-16, not bytes
			}
		}

		*out = append(*out, exportedSymbol{
			Name:   sym.Name,
			File:   filePath,
			LangID: langID,
			Position: types.Position{
				Line:      line,
				Character: char,
			},
			Line: line + 1,
		})
		if recurseIntoChildren {
			collectAllSymbols(sym.Children, filePath, langID, out, true)
		}
	}
}

// perSymbolTimeout caps how long a single reference query can take.
// Prevents one slow symbol from blocking the entire batch. Symbols that
// exceed this are skipped with a warning.
const perSymbolTimeout = 15 * time.Second

// queryReferencesParallel queries GetReferencesRaw for all symbols using a
// worker pool. Checks the persistent reference cache first; only queries the
// language server for cache misses. The caller must ensure the workspace is
// warm before calling (e.g. by doing one blocking GetReferences call first).
func queryReferencesParallel(ctx context.Context, client *lsp.LSPClient, symbols []exportedSymbol) []symbolRefs {
	results := make([]symbolRefs, len(symbols))
	cache := client.RefCache()
	var wg sync.WaitGroup
	sem := make(chan struct{}, maxConcurrentRefs)

	for i, sym := range symbols {
		wg.Add(1)
		go func(idx int, s exportedSymbol) {
			defer wg.Done()

			// Respect context cancellation.
			if ctx.Err() != nil {
				results[idx] = symbolRefs{Symbol: s, Warning: "context cancelled"}
				return
			}

			// Check cache first.
			if cached := cache.Get(s.File, s.Name, s.Line); cached != nil {
				results[idx] = symbolRefs{Symbol: s, Locs: cached.Locations}
				return
			}

			sem <- struct{}{}        // acquire
			defer func() { <-sem }() // release

			// Per-symbol timeout prevents one slow query from blocking the batch.
			symCtx, cancel := context.WithTimeout(ctx, perSymbolTimeout)
			defer cancel()

			locs, err := WithDocument[[]types.Location](symCtx, client, s.File, s.LangID, func(fURI string) ([]types.Location, error) {
				return client.GetReferencesRaw(symCtx, fURI, s.Position, false)
			})

			ref := symbolRefs{Symbol: s, Locs: locs}
			if err != nil {
				if symCtx.Err() == context.DeadlineExceeded {
					ref.Warning = fmt.Sprintf("warning: GetReferences timed out for %s in %s after %s", s.Name, s.File, perSymbolTimeout)
				} else {
					ref.Warning = fmt.Sprintf("warning: GetReferences failed for %s in %s: %s", s.Name, s.File, err)
				}
			} else if len(locs) > 0 {
				// Cache successful results. An empty one is not cached: on a
				// cold or partial index it is the likeliest to be wrong, and
				// cached it outlived the indexing that would have fixed it.
				cache.Put(s.File, s.Name, s.Line, locs)
			}
			results[idx] = ref
		}(i, sym)
	}

	wg.Wait()
	return results
}

// findEnclosingTestFunction finds the enclosing test function for a reference
// in a test file, with caching to avoid redundant GetDocumentSymbols calls.
func findEnclosingTestFunction(ctx context.Context, client *lsp.LSPClient, cache *sync.Map, refPath string, line int) *types.DocumentSymbol {
	// Check cache first.
	if cached, ok := cache.Load(refPath); ok {
		if syms, ok := cached.([]types.DocumentSymbol); ok {
			return findEnclosingSymbol(syms, line)
		}
		return nil
	}

	// Query and cache.
	syms, err := WithDocument[[]types.DocumentSymbol](ctx, client, refPath, client.LanguageIDForFile(refPath), func(fURI string) ([]types.DocumentSymbol, error) {
		return client.GetDocumentSymbols(ctx, fURI)
	})
	if err != nil {
		cache.Store(refPath, []types.DocumentSymbol{})
		return nil
	}
	cache.Store(refPath, syms)
	return findEnclosingSymbol(syms, line)
}

// stripNonCallableSymbols removes Variable (13), Field (8), and Constant (14)
// symbols at every depth, plus re-nested parameter/local shapes (flat servers
// publish params/locals carrying SymbolKind Function; renestFlatSymbols marks
// them). A reference sharing a line with a declaration would otherwise win
// the smallest-enclosing-symbol race against the containing function.
func stripNonCallableSymbols(syms []types.DocumentSymbol, parentKind types.SymbolKind) []types.DocumentSymbol {
	out := make([]types.DocumentSymbol, 0, len(syms))
	for _, s := range syms {
		if s.Kind == 8 || s.Kind == 13 || s.Kind == 14 || (s.Renested && paramLocalKinds[s.Kind] && callableParentKinds[parentKind]) {
			continue
		}
		s.Children = stripNonCallableSymbols(s.Children, s.Kind)
		out = append(out, s)
	}
	return out
}

// findEnclosingCaller resolves the enclosing callable symbol for a reference
// location in the caller file, so caller attribution names the function that
// contains the reference instead of repeating the queried symbol's name.
// Shares the caller-file document-symbol cache with the test-file path.
func findEnclosingCaller(ctx context.Context, client *lsp.LSPClient, cache *sync.Map, refPath string, pos types.Position) *types.DocumentSymbol {
	syms, ok := cache.Load(refPath)
	if !ok {
		got, err := WithDocument[[]types.DocumentSymbol](ctx, client, refPath, client.LanguageIDForFile(refPath), func(fURI string) ([]types.DocumentSymbol, error) {
			return client.GetDocumentSymbols(ctx, fURI)
		})
		if err != nil {
			cache.Store(refPath, []types.DocumentSymbol{})
			return nil
		}
		cache.Store(refPath, got)
		syms = got
	}
	list, _ := syms.([]types.DocumentSymbol)
	if len(list) == 0 {
		return nil
	}
	// Re-nest before stripping so flat-server params/locals published with a
	// callable kind (SymbolKind Function) are marked and cannot win the
	// smallest-enclosing-symbol race against the containing function.
	if sym := findEnclosingSymbolAt(callerSymbolCandidates(list), pos); sym != nil {
		return sym
	}
	// No callable encloses the reference. In TS/JS a function is often a
	// Variable or Constant (const App = () => {...}), which the callable
	// candidates strip; attribute the reference to that enclosing declaration
	// rather than to nothing, which fell back to the queried symbol's own name
	// and produced a fake self-edge. Parameter/local shapes stay excluded.
	return findEnclosingSymbolAt(declarationCandidates(renestFlatSymbols(list), 0), pos)
}

// declarationCandidates keeps every symbol except fields and re-nested
// parameter/local shapes: the fallback set for findEnclosingCaller when no
// callable symbol encloses a reference.
func declarationCandidates(syms []types.DocumentSymbol, parentKind types.SymbolKind) []types.DocumentSymbol {
	out := make([]types.DocumentSymbol, 0, len(syms))
	for _, s := range syms {
		if s.Kind == 8 || (s.Renested && paramLocalKinds[s.Kind] && callableParentKinds[parentKind]) {
			continue
		}
		s.Children = declarationCandidates(s.Children, s.Kind)
		out = append(out, s)
	}
	return out
}

// callerSymbolCandidates builds the candidate tree for caller attribution:
// flat lists are re-nested first (marking re-parented parameter/local
// shapes), then non-callable symbols are stripped. Kept as a helper so tests
// can exercise the exact findEnclosingCaller pipeline without a live client.
func callerSymbolCandidates(list []types.DocumentSymbol) []types.DocumentSymbol {
	return stripNonCallableSymbols(renestFlatSymbols(list), 0)
}

// findEnclosingSymbol walks a DocumentSymbol tree and returns the smallest symbol
// whose range contains lineNum (0-indexed). Returns nil if none found.
func findEnclosingSymbol(syms []types.DocumentSymbol, lineNum int) *types.DocumentSymbol {
	var best *types.DocumentSymbol
	for i := range syms {
		sym := &syms[i]
		if sym.Range.Start.Line <= lineNum && lineNum <= sym.Range.End.Line {
			size := sym.Range.End.Line - sym.Range.Start.Line
			if best == nil || size < (best.Range.End.Line-best.Range.Start.Line) {
				best = sym
			}
			if child := findEnclosingSymbol(sym.Children, lineNum); child != nil {
				childSize := child.Range.End.Line - child.Range.Start.Line
				if best == nil || childSize < (best.Range.End.Line-best.Range.Start.Line) {
					best = child
				}
			}
		}
	}
	return best
}

// positionInRange reports whether p lies within r. Per LSP, range start
// positions are inclusive and range end positions are exclusive: a position
// equal to r.End belongs to the *next* symbol, not to this one.
func positionInRange(p types.Position, r types.Range) bool {
	if p.Line < r.Start.Line || p.Line > r.End.Line {
		return false
	}
	if p.Line == r.Start.Line && p.Character < r.Start.Character {
		return false
	}
	if p.Line == r.End.Line && p.Character >= r.End.Character {
		return false
	}
	return true
}

// findEnclosingSymbolAt is the position-precise variant of
// findEnclosingSymbol used for caller attribution: two callable symbols can
// share a line (one-liner functions, a declaration and its initializer), and
// a line-only comparison then selects the first symbol for a reference that
// actually belongs to the second. Containment compares line AND character;
// among containing symbols the smallest span wins (lines first, characters
// as tie-break). (CodeRabbit #57 re-review thread)
func findEnclosingSymbolAt(syms []types.DocumentSymbol, pos types.Position) *types.DocumentSymbol {
	var best *types.DocumentSymbol
	better := func(cand *types.DocumentSymbol) bool {
		if best == nil {
			return true
		}
		candLines := cand.Range.End.Line - cand.Range.Start.Line
		bestLines := best.Range.End.Line - best.Range.Start.Line
		if candLines != bestLines {
			return candLines < bestLines
		}
		candChars := cand.Range.End.Character - cand.Range.Start.Character
		bestChars := best.Range.End.Character - best.Range.Start.Character
		return candChars < bestChars
	}
	for i := range syms {
		sym := &syms[i]
		if !positionInRange(pos, sym.Range) {
			continue
		}
		if better(sym) {
			best = sym
		}
		if child := findEnclosingSymbolAt(sym.Children, pos); child != nil && better(child) {
			best = child
		}
	}
	return best
}

// syncFieldPatterns contains substrings that indicate a field provides
// synchronization. Language-agnostic: covers Go (sync.Mutex, sync.RWMutex),
// Java/Kotlin (ReentrantLock, synchronized), Rust (Mutex), Python (Lock),
// C/C++ (pthread_mutex, std::mutex), and atomic types.
var syncFieldPatterns = []string{
	"Mutex", "RWMutex", "Lock", "Semaphore",
	"atomic", "Atomic",
	"sync.", "pthread_mutex", "std::mutex",
}

// buildSyncGuardedSet scans document symbols and returns a set of type names
// (structs, classes) that contain at least one synchronization field.
// Uses two strategies: (1) check document symbol children if the LSP provides
// them (TypeScript, Java), (2) read the struct's source lines and pattern-match
// for sync primitives (Go/gopls doesn't nest fields as children).
func buildSyncGuardedSet(symbols []types.DocumentSymbol, filesBySymbol map[string]string) map[string]bool {
	guarded := make(map[string]bool)
	for _, sym := range symbols {
		// Check structs/classes (kind 23=struct, 5=class)
		if sym.Kind == 23 || sym.Kind == 5 {
			// Strategy 1: check children (works for TSServer, jdtls, etc.)
			for _, child := range sym.Children {
				if child.Kind == 8 || child.Kind == 7 {
					for _, pattern := range syncFieldPatterns {
						if strings.Contains(child.Name, pattern) || strings.Contains(child.Detail, pattern) {
							guarded[sym.Name] = true
							break
						}
					}
				}
				if guarded[sym.Name] {
					break
				}
			}

			// Strategy 2: read source lines of the struct (for gopls which
			// doesn't nest fields as children).
			if !guarded[sym.Name] {
				if filePath, ok := filesBySymbol[sym.Name]; ok {
					if data, err := os.ReadFile(filePath); err == nil {
						lines := strings.Split(string(data), "\n")
						start := sym.Range.Start.Line
						end := sym.Range.End.Line
						if end >= len(lines) {
							end = len(lines) - 1
						}
						for i := start; i <= end; i++ {
							for _, pattern := range syncFieldPatterns {
								if strings.Contains(lines[i], pattern) {
									guarded[sym.Name] = true
									break
								}
							}
							if guarded[sym.Name] {
								break
							}
						}
					}
				}
			}
		}
		// Recurse into children (nested types)
		for k, v := range buildSyncGuardedSet(sym.Children, filesBySymbol) {
			if v {
				guarded[k] = true
			}
		}
	}
	return guarded
}

// isSyncGuardedSymbol checks if a symbol name refers to a method on a
// sync-guarded type. Go methods from gopls include the receiver prefix
// (e.g., "(*Hub).SetSender"); this extracts the type name and checks
// against the guarded set.
func isSyncGuardedSymbol(name string, guardedTypes map[string]bool) bool {
	// Direct match (the symbol IS a guarded type)
	if guardedTypes[name] {
		return true
	}
	// Method receiver: "(*TypeName).Method" or "TypeName.Method"
	if dotIdx := strings.LastIndex(name, "."); dotIdx >= 0 {
		receiver := name[:dotIdx]
		// Strip pointer receiver syntax: "(*TypeName)" -> "TypeName"
		receiver = strings.TrimPrefix(receiver, "(*")
		receiver = strings.TrimPrefix(receiver, "(")
		receiver = strings.TrimSuffix(receiver, ")")
		if guardedTypes[receiver] {
			return true
		}
	}
	return false
}

// Per-symbol caller partitioning: each changed symbol gets its own
// test_callers and non_test_callers lists so agents know which tests
// cover which specific function/method.
type symbolWithCallers struct {
	symbolRef
	TestCallers    []symbolRef `json:"test_callers"`
	NonTestCallers []symbolRef `json:"non_test_callers"`
	SyncGuarded    bool        `json:"sync_guarded,omitempty"`
	// Unverified is set when the reference query failed or timed out, so
	// empty caller lists mean "not known" rather than "none".
	Unverified bool `json:"unverified,omitempty"`
	// Risk is set by detect_changes only.
	Risk string `json:"risk,omitempty"`
}

// buildChangeImpactPayload constructs a *gcfgo.Payload for graph-encoded
// blast_radius output. Target symbols are distance 0, non-test callers
// distance 1 with decaying score, test functions distance 1 with score 0.7.
//
// Edges are caller -> target: each edge links a non-test caller to the
// changed symbol it calls, taken from the per-symbol NonTestCallers lists.
// The previous implementation derived edges from the flat caller list and
// set BOTH endpoints to the caller's qualified name, producing degenerate
// self-edges (@N<@N calls) that carried no caller information.
func buildChangeImpactPayload(symbolsWithCallers []symbolWithCallers, testFuncs []symbolRef) *gcfgo.Payload {
	var symbols []gcfgo.Symbol
	var edges []gcfgo.Edge

	seen := map[string]bool{}
	edgeSeen := map[string]bool{}

	// Every changed symbol first (distance 0, score 1.0). Adding targets and
	// callers in one pass let a changed symbol that also calls another changed
	// symbol be recorded as a distance-1 caller when its caller entry came
	// first, losing its target status.
	for _, entry := range symbolsWithCallers {
		targetQN := gcf.QualifiedName(entry.File, entry.Name)
		if !seen[targetQN] {
			seen[targetQN] = true
			symbols = append(symbols, gcfgo.Symbol{
				QualifiedName: targetQN,
				Kind:          "function",
				Score:         1.0,
				Provenance:    "lsp_resolved",
				Distance:      0,
			})
		}
	}

	// Then callers (distance 1) and caller -> changed-symbol edges.
	for _, entry := range symbolsWithCallers {
		targetQN := gcf.QualifiedName(entry.File, entry.Name)
		for _, c := range entry.NonTestCallers {
			qn := gcf.QualifiedName(c.File, c.Name)
			if !seen[qn] {
				seen[qn] = true
				// Direct callers share one distance-1 score; their order in
				// the caller list carries no ranking information.
				symbols = append(symbols, gcfgo.Symbol{
					QualifiedName: qn,
					Kind:          "function",
					Score:         0.9,
					Provenance:    "lsp_resolved",
					Distance:      1,
				})
			}
			// Edge: caller -> changed symbol. Skip degenerate self-edges.
			if qn == targetQN {
				continue
			}
			key := qn + "->" + targetQN
			if !edgeSeen[key] {
				edgeSeen[key] = true
				edges = append(edges, gcfgo.Edge{
					Source:   qn,
					Target:   targetQN,
					EdgeType: "calls",
				})
			}
		}
	}

	// Test functions (distance 1, score 0.7)
	for _, t := range testFuncs {
		qn := gcf.QualifiedName(t.File, t.Name)
		if seen[qn] {
			continue
		}
		seen[qn] = true
		symbols = append(symbols, gcfgo.Symbol{
			QualifiedName: qn,
			Kind:          "function",
			Score:         0.7,
			Provenance:    "lsp_resolved",
			Distance:      1,
		})
	}

	return gcf.BuildGraphPayload("blast_radius", symbols, edges)
}
