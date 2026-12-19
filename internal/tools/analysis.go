// analysis.go implements MCP tool handlers for code analysis queries:
// get_diagnostics, inspect_symbol (hover), get_completions,
// get_signature_help, suggest_fixes, list_symbols, and
// find_symbol.
//
// get_diagnostics has special behavior: it reopens the document from disk
// before collecting diagnostics, ensuring results reflect the latest saved
// state rather than stale LSP cache. It waits up to 25 seconds for
// diagnostics to settle (cross-package analysis in Go can be slow).
//
// Push is tried first: any document that delivered a
// textDocument/publishDiagnostics notification is used as-is. For a document
// whose push channel is dead, get_diagnostics issues one LSP 3.17
// textDocument/diagnostic request when the server declared diagnosticProvider
// (a bounded, non-retrying pull), so pull-model servers that never push can
// still report diagnostics. (issue #43)
//
// suggest_fixes filters the returned actions to a concise summary:
// title, kind, and whether a command or workspace edit is attached.
// Full workspace edits are not inlined to keep responses compact.
package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/blackwell-systems/agent-lsp/internal/encoding/gcf"
	"github.com/blackwell-systems/agent-lsp/internal/logging"
	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
	gcfgo "github.com/blackwell-systems/gcf-go"
)

// HandleGetDiagnostics retrieves LSP diagnostics for a file or all open documents.
func HandleGetDiagnostics(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	filePath, _ := args["file_path"].(string)

	var diagMap map[string][]types.LSPDiagnostic
	// Mark before reopening: a publication racing didOpen must count as fresh,
	// while cached diagnostics for the previous version must not verify it.
	marks := make(map[string]lsp.DiagnosticsMark)
	var queriedURIs []string
	if filePath != "" {
		cleanPath, err := ValidateFilePath(filePath, client.RootDir())
		if err != nil {
			return types.ErrorResult(fmt.Sprintf("invalid file path: %s", err)), nil
		}
		uri := CreateFileURI(cleanPath)
		queriedURIs = []string{uri}
		marks[uri] = client.MarkDiagnostics(uri)
		if err := client.ReopenDocument(ctx, uri); err != nil {
			return types.ErrorResult(fmt.Sprintf("failed to reopen document: %s", err)), nil
		}
	} else {
		queriedURIs = client.GetOpenDocuments()
		for _, uri := range queriedURIs {
			marks[uri] = client.MarkDiagnostics(uri)
		}
		if err := client.ReopenAllDocuments(ctx); err != nil {
			return types.ErrorResult(fmt.Sprintf("failed to reopen documents: %s", err)), nil
		}
	}
	for _, uri := range queriedURIs {
		mark := marks[uri]
		mark.Version, _ = client.DocumentVersion(uri)
		marks[uri] = mark
	}
	settled, err := waitForDiagnostics(ctx, client, queriedURIs, marks)
	if err != nil {
		return types.ErrorResult(fmt.Sprintf("waiting for diagnostics: %s", err)), nil
	}
	if filePath != "" {
		uri := queriedURIs[0]
		diagMap = map[string][]types.LSPDiagnostic{uri: client.GetDiagnostics(uri)}
	} else {
		all := client.GetAllDiagnostics()
		diagMap = make(map[string][]types.LSPDiagnostic)
		for _, uri := range queriedURIs {
			if diags, ok := all[uri]; ok {
				diagMap[uri] = diags
			}
		}
	}

	// Push-first: a document that already received a publishDiagnostics
	// notification is never pulled. For a document whose push channel is dead,
	// issue one textDocument/diagnostic request when the server declared
	// diagnosticProvider, and merge the result into diagMap. (issue #43)
	hasProvider := client.SupportsPullDiagnostics()
	pulledLive, pullAttemptedURIs := pullDiagnosticsForDeadChannels(ctx, client, diagMap, queriedURIs, hasProvider)

	hasErrors := false
	for _, diags := range diagMap {
		if len(diags) > 0 {
			hasErrors = true
			break
		}
	}

	deadURIs, liveCount := classifyDiagnosticsChannel(client, queriedURIs, pulledLive)
	// Split the dead URIs by whether a pull was actually attempted for them:
	// only attempted-and-unanswered documents may be reported as "pull did not
	// respond". Documents skipped because the budget ran out (or because the
	// fallback is disabled) keep the generic wording, which claims no pull was
	// tried.
	attemptedSet := make(map[string]bool, len(pullAttemptedURIs))
	for _, uri := range pullAttemptedURIs {
		attemptedSet[uri] = true
	}
	var pullDead, pullSkipped []string
	for _, uri := range deadURIs {
		if attemptedSet[uri] {
			pullDead = append(pullDead, uri)
		} else {
			pullSkipped = append(pullSkipped, uri)
		}
	}

	hint := diagnosticsHint(hasErrors, deadURIs, liveCount, pullDead, pullSkipped)
	if !settled {
		var unverified []string
		for _, uri := range queriedURIs {
			if !pulledLive[uri] && !client.DiagnosticsCover(uri, marks[uri]) {
				unverified = append(unverified, uri)
			}
		}
		if len(unverified) > 0 {
			sort.Strings(unverified)
			hint = "Diagnostics did not settle for the current versions of: " + strings.Join(unverified, ", ") + ". Returned diagnostics are not confirmed current."
		} else if !hasErrors && !allPulled(queriedURIs, pulledLive) {
			// Every document has a publication for its current version, but
			// the wait ended with diagnostics still arriving, or with a type
			// check still pending (typescript-language-server publishes its
			// syntax pass first). "No errors" is not confirmed.
			hint = unsettledCleanHint
		}
	}

	// group_by=symbol: group diagnostics under their owning symbol.
	groupBy, _ := args["group_by"].(string)
	if groupBy == "symbol" && filePath != "" {
		result, gErr := groupDiagnosticsBySymbol(ctx, client, filePath, diagMap)
		if gErr == nil {
			encoded, _ := EncodeResult(ctx, result)
			return appendHint(encoded, hint), nil
		}
		// Fall through to ungrouped if symbol grouping fails.
	}

	encoded, _ := EncodeResult(ctx, diagMap)
	return appendHint(encoded, hint), nil
}

// allPulled reports whether every queried document was answered by a
// successful pull, which is a direct answer for its current version whatever
// the push wait did.
func allPulled(uris []string, pulledLive map[string]bool) bool {
	for _, u := range uris {
		if !pulledLive[u] {
			return false
		}
	}
	return len(uris) > 0
}

// unsettledCleanHint answers a get_diagnostics call whose wait ended before
// the diagnostics settled, with no errors among those received.
const unsettledCleanHint = "No errors received, but the diagnostics did not settle within the wait (the server was still publishing, or its type check had not finished), so this is not confirmed clean. Call get_diagnostics again."

// noDocumentsHint answers a get_diagnostics call that had no documents to
// check.
const noDocumentsHint = "No documents are open on this language server, so nothing was checked. Pass file_path, or open the files first with open_document."

// diagnosticsHint builds the next-step hint for a get_diagnostics result.
//
// An empty result is ambiguous: the server may have analyzed the document and
// found nothing (a live, empty publish channel), it may have answered a pull
// request successfully (also verified), or its diagnostics channel may be dead
// (no push ever, and no successful pull). The hint must not claim the file is
// clean in the last case. deadURIs lists queried documents that are not
// verified by either a textDocument/publishDiagnostics notification or a
// successful pull; liveCount is how many queried documents are verified (a
// published empty array counts as live). pullDead lists the dead URIs for which
// a pull was attempted but did not respond; pullSkipped lists dead URIs that
// were never attempted (pull disabled, no provider, or the aggregate budget
// ran out), so the wording never claims a pull was tried for them.
// (issues #43, #44)
func diagnosticsHint(hasErrors bool, deadURIs []string, liveCount int, pullDead, pullSkipped []string) string {
	const (
		fixesHint = "Use suggest_fixes at each error location for quick fixes."
		safeHint  = "No errors. Safe to proceed."
	)
	if hasErrors {
		if len(deadURIs) == 0 {
			return fixesHint
		}
		// Errors elsewhere do not confirm the dead documents: report them too,
		// so an all-documents query with errors in one file still surfaces the
		// unverified ones.
		sorted := append([]string(nil), deadURIs...)
		sort.Strings(sorted)
		return fixesHint + " No diagnostics received for: " + strings.Join(sorted, ", ") + " — those files are not confirmed clean."
	}
	if len(deadURIs) == 0 && liveCount == 0 {
		// No document was queried at all (none open on this server): nothing
		// was checked, so this must not read as an all-clear (#90).
		return noDocumentsHint
	}
	if len(deadURIs) == 0 {
		// Every queried document is verified by a push or a successful pull.
		return safeHint
	}
	sorted := append([]string(nil), deadURIs...)
	sort.Strings(sorted)
	sort.Strings(pullDead)
	sort.Strings(pullSkipped)
	joined := strings.Join(sorted, ", ")
	pullDeadList := strings.Join(pullDead, ", ")
	pullSkippedList := strings.Join(pullSkipped, ", ")
	if liveCount == 0 {
		switch {
		case len(pullDead) == 0:
			// No pull was ever attempted for the dead documents (fallback
			// disabled, no provider, or budget exhausted before any pull).
			return "No diagnostics received — the server has not published any for this document; this does not confirm the file is clean."
		case len(pullSkipped) == 0:
			return "No diagnostics received — the server publishes none and its pull diagnostics did not respond; this does not confirm the file is clean."
		default:
			return fmt.Sprintf("No diagnostics received — pull did not respond for %s; no pull was attempted for %s (pull time budget); this does not confirm the file is clean.", pullDeadList, pullSkippedList)
		}
	}
	switch {
	case len(pullDead) == 0:
		return safeHint + " No diagnostics received for: " + joined + " — those files are not confirmed clean."
	case len(pullSkipped) == 0:
		return safeHint + " No diagnostics received for: " + joined + " — the server publishes none and its pull diagnostics did not respond; those files are not confirmed clean."
	default:
		return safeHint + " No diagnostics received for: " + joined + " — pull did not respond for " + pullDeadList + "; no pull was attempted for " + pullSkippedList + " (pull time budget); those files are not confirmed clean."
	}
}

// classifyDiagnosticsChannel splits queried URIs into those that are not
// verified by any diagnostics channel (dead) and a count of those that are
// (live). A URI is verified when it received a publishDiagnostics notification
// (including a published empty array) or when a pull request answered
// successfully (pullLive). A dead channel makes an empty result unverifiable.
// (issues #43, #44)
func classifyDiagnosticsChannel(client *lsp.LSPClient, uris []string, pullLive map[string]bool) (deadURIs []string, liveCount int) {
	for _, uri := range uris {
		if client.HasPublishedDiagnostics(uri) || pullLive[uri] {
			liveCount++
		} else {
			deadURIs = append(deadURIs, uri)
		}
	}
	return deadURIs, liveCount
}

// diagnosticsWaitMs bounds how long get_diagnostics waits for pushed
// diagnostics. pushGraceMs is how long it waits for a server that also answers
// pull requests to push anything at all for a document.
const (
	diagnosticsWaitMs = 25000
	pushGraceMs       = 5000
)

// waitForDiagnostics waits for pushed diagnostics for uris. A server that
// declares pull diagnostics may push nothing for a document and only answer
// textDocument/diagnostic (typescript-go publishes only for tsconfig.json,
// issue #88). Waiting the full timeout for such a document only delays the
// pull that follows, and a client that times out first never gets an answer.
// So when pull is available, a document that has received no publication at
// all within pushGraceMs is left to the pull fallback, and only documents the
// server does push for are waited on for the rest of the timeout.
func waitForDiagnostics(ctx context.Context, client *lsp.LSPClient, uris []string, marks map[string]lsp.DiagnosticsMark) (bool, error) {
	if !client.SupportsPullDiagnostics() || !pullDiagnosticsEnabled() {
		return lsp.WaitForDiagnosticsSettled(ctx, client, uris, marks, diagnosticsWaitMs)
	}
	start := time.Now()
	settled, err := lsp.WaitForDiagnosticsSettled(ctx, client, uris, marks, pushGraceMs)
	if err != nil || settled {
		return settled, err
	}
	var pushed []string
	for _, uri := range uris {
		if client.HasPublishedDiagnostics(uri) {
			pushed = append(pushed, uri)
		}
	}
	if len(pushed) == 0 {
		// Every document is left to the pull fallback, which reports any it
		// cannot verify.
		return true, nil
	}
	remaining := diagnosticsWaitMs - int(time.Since(start).Milliseconds())
	if remaining <= 0 {
		return false, nil
	}
	return lsp.WaitForDiagnosticsSettled(ctx, client, pushed, marks, remaining)
}

// pullDiagnosticsEnabled reports whether the pull fallback is enabled. The
// default is ENABLED: the one server whose pull method hung and wedged the
// process (observed with mql-lsp-server v2.4.2, upstream
// davalillo/mql-language-server#91) fixed it in v2.5.0 — verified end-to-end
// (textDocument/diagnostic answers, the server survives subsequent requests,
// and the MQL Tier-2 harness passes with the fallback on) — and the CI pin now
// references that release. It can be forced off via
// AGENT_LSP_PULL_DIAGNOSTICS=0 (0/false/no/off) for servers whose pull
// implementation is still broken. (issue #43)
var pullDiagnosticsEnabled = func() bool {
	switch strings.ToLower(os.Getenv("AGENT_LSP_PULL_DIAGNOSTICS")) {
	case "0", "false", "no", "off":
		return false
	}
	return true
}

// shouldAttemptPull reports whether get_diagnostics should issue a
// textDocument/diagnostic request for one document. Pull is attempted only
// when the pull fallback is enabled, the server declared diagnosticProvider,
// and the push channel for that document is dead: push-first means a document
// that already received a publishDiagnostics notification is never pulled.
// (issue #43)
func shouldAttemptPull(hasProvider, pushLive bool) bool {
	return hasProvider && !pushLive && pullDiagnosticsEnabled()
}

// pullDiagnosticsForDeadChannels attempts a single textDocument/diagnostic
// request for each queried document whose push channel is dead, when the server
// declares diagnosticProvider. A successful pull replaces the (empty or absent)
// cached push entry in diagMap and is recorded in the returned set of
// pull-verified URIs. A pull that errors or times out leaves the channel dead;
// it is never retried and never run for a document that already received a
// push. (issue #43)
//
// pullBudget bounds the aggregate time spent pulling across documents: once
// exceeded, remaining dead documents are skipped for this query (left dead;
// the next query can pull them). Without it, an all-documents query against a
// server whose pull method hangs (davalillo/mql-language-server#91) with N
// open dead documents would block for N x 10s. (issue #43)
const pullTimeBudget = 15 * time.Second

func pullDiagnosticsForDeadChannels(ctx context.Context, client *lsp.LSPClient, diagMap map[string][]types.LSPDiagnostic, queriedURIs []string, hasProvider bool) (pulledLive map[string]bool, attemptedURIs []string) {
	pulledLive = make(map[string]bool)
	if !hasProvider {
		return pulledLive, nil
	}
	// Bound every pull by the remaining aggregate budget, not only by a
	// pre-check: a pull issued at 14.9s would otherwise still run for its full
	// 10s request timeout, overshooting the budget.
	budgetCtx, cancel := context.WithTimeout(ctx, pullTimeBudget)
	defer cancel()
	for _, uri := range queriedURIs {
		if !shouldAttemptPull(hasProvider, client.HasPublishedDiagnostics(uri)) {
			continue
		}
		if budgetCtx.Err() != nil {
			logging.Log(logging.LevelInfo, fmt.Sprintf("pull diagnostics: aggregate budget %s exhausted; skipping remaining dead documents", pullTimeBudget))
			break
		}
		attemptedURIs = append(attemptedURIs, uri)
		pulled, err := client.PullDiagnostics(budgetCtx, uri)
		if err != nil {
			// Timeout, protocol error, or no full report: the pull verified
			// nothing, and the caller never retries. But a publish may have
			// arrived while the pull was pending; the classifier then treats
			// the channel as live, so the result must carry those pushed
			// diagnostics rather than the empty entry collected before.
			if client.HasPublishedDiagnostics(uri) {
				diagMap[uri] = client.GetDiagnostics(uri)
			}
			continue
		}
		if client.HasPublishedDiagnostics(uri) {
			// A publish arrived while the pull was pending; the push is
			// authoritative for this document, so use it and do not count the
			// channel as pull-verified.
			diagMap[uri] = client.GetDiagnostics(uri)
			continue
		}
		diagMap[uri] = pulled
		pulledLive[uri] = true
	}
	return pulledLive, attemptedURIs
}

// symbolDiagGroup groups diagnostics under a named symbol.
type symbolDiagGroup struct {
	Name        string                `json:"name"`
	Kind        string                `json:"kind"`
	Line        int                   `json:"line"`
	Diagnostics []types.LSPDiagnostic `json:"diagnostics"`
}

// groupedDiagnostics is the response format for group_by=symbol.
type groupedDiagnostics struct {
	Symbols   []symbolDiagGroup     `json:"symbols"`
	Ungrouped []types.LSPDiagnostic `json:"ungrouped"`
}

// groupDiagnosticsBySymbol assigns each diagnostic to its owning symbol
// based on range containment. Diagnostics outside any symbol range go
// into the ungrouped list.
func groupDiagnosticsBySymbol(ctx context.Context, client *lsp.LSPClient, filePath string, diagMap map[string][]types.LSPDiagnostic) (*groupedDiagnostics, error) {
	fileURI := CreateFileURI(filePath)
	symbols, err := client.GetDocumentSymbols(ctx, fileURI)
	if err != nil {
		return nil, err
	}

	diags := diagMap[fileURI]
	if len(diags) == 0 {
		return &groupedDiagnostics{}, nil
	}

	// Build a flat list of symbols with their ranges for containment checks.
	type flatSymbol struct {
		name      string
		kind      string
		startLine int
		endLine   int
	}
	var flat []flatSymbol
	var flatten func(syms []types.DocumentSymbol, prefix string)
	flatten = func(syms []types.DocumentSymbol, prefix string) {
		for _, s := range syms {
			name := s.Name
			if prefix != "" {
				name = prefix + "." + name
			}
			flat = append(flat, flatSymbol{
				name:      name,
				kind:      symbolKindName(int(s.Kind)),
				startLine: s.Range.Start.Line,
				endLine:   s.Range.End.Line,
			})
			if len(s.Children) > 0 {
				flatten(s.Children, name)
			}
		}
	}
	flatten(symbols, "")

	// Assign each diagnostic to the innermost containing symbol.
	grouped := make(map[string]*symbolDiagGroup)
	var ungrouped []types.LSPDiagnostic

	for _, d := range diags {
		line := d.Range.Start.Line
		var bestMatch *flatSymbol
		for i := range flat {
			s := &flat[i]
			if line >= s.startLine && line <= s.endLine {
				if bestMatch == nil || (s.endLine-s.startLine) < (bestMatch.endLine-bestMatch.startLine) {
					bestMatch = s
				}
			}
		}
		if bestMatch != nil {
			g, ok := grouped[bestMatch.name]
			if !ok {
				g = &symbolDiagGroup{
					Name: bestMatch.name,
					Kind: bestMatch.kind,
					Line: bestMatch.startLine + 1,
				}
				grouped[bestMatch.name] = g
			}
			g.Diagnostics = append(g.Diagnostics, d)
		} else {
			ungrouped = append(ungrouped, d)
		}
	}

	result := &groupedDiagnostics{Ungrouped: ungrouped}
	for _, g := range grouped {
		result.Symbols = append(result.Symbols, *g)
	}
	return result, nil
}

// HandleGetInfoOnLocation retrieves hover information at a source location.
func HandleGetInfoOnLocation(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "hoverProvider", "hover"); !ok {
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

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = client.LanguageIDForFile(filePath)
	}

	goals := ""
	result, wErr := WithDocument[string](ctx, client, filePath, languageID, func(fileURI string) (string, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		info, err := client.GetInfoOnLocation(ctx, fileURI, pos)
		if err != nil || !client.IsLean() {
			return info, err
		}
		// What is left to prove is not part of Lean's hover.
		if g, gErr := client.GetLeanGoals(ctx, fileURI, pos); gErr != nil {
			goals = fmt.Sprintf("(The proof goals could not be read: %s)", gErr)
		} else if source, rErr := os.ReadFile(filePath); rErr == nil {
			goals = formatLeanGoals(g, string(source))
		}
		return info, nil
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("inspect_symbol: %s", wErr)), nil
	}
	if goals != "" {
		return appendHint(types.TextResult(strings.TrimSpace(goals+"\n\n"+result)), leanGoalsHint), nil
	}
	return appendHint(types.TextResult(result), "Use find_references to find all usages of this symbol."), nil
}

// HandleGetCompletions retrieves completion suggestions at a source location.
func HandleGetCompletions(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "completionProvider", "completions"); !ok {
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
		languageID = client.LanguageIDForFile(filePath)
	}

	result, wErr := WithDocument[types.CompletionList](ctx, client, filePath, languageID, func(fileURI string) (types.CompletionList, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetCompletion(ctx, fileURI, pos)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("get_completions: %s", wErr)), nil
	}

	return EncodeResult(ctx, result)
}

// HandleGetSignatureHelp retrieves signature help at a source location.
func HandleGetSignatureHelp(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "signatureHelpProvider", "signature help"); !ok {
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
		languageID = client.LanguageIDForFile(filePath)
	}

	result, wErr := WithDocument[any](ctx, client, filePath, languageID, func(fileURI string) (any, error) {
		pos := types.Position{Line: line - 1, Character: col - 1}
		return client.GetSignatureHelp(ctx, fileURI, pos)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("get_signature_help: %s", wErr)), nil
	}

	return EncodeResult(ctx, result)
}

// HandleGetCodeActions retrieves code actions for a range in a document.
func HandleGetCodeActions(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "codeActionProvider", "code actions"); !ok {
		return r, nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	rng, err := extractRange(args)
	if err != nil {
		return types.ErrorResult(err.Error()), nil
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = client.LanguageIDForFile(filePath)
	}

	result, wErr := WithDocument[[]types.CodeAction](ctx, client, filePath, languageID, func(fileURI string) ([]types.CodeAction, error) {
		return client.GetCodeActions(ctx, fileURI, rng)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("suggest_fixes: %s", wErr)), nil
	}

	encoded, _ := EncodeResult(ctx, result)
	return appendHint(encoded, "Use execute_command to apply a code action."), nil
}

// HandleGetDocumentSymbols retrieves the symbols defined in a document.
func HandleGetDocumentSymbols(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	if r, ok := requireCapability(ctx, client, "documentSymbolProvider", "document symbols"); !ok {
		return r, nil
	}

	filePath, ok := args["file_path"].(string)
	if !ok || filePath == "" {
		return types.ErrorResult("file_path is required"), nil
	}

	languageID, _ := args["language_id"].(string)
	if languageID == "" {
		languageID = client.LanguageIDForFile(filePath)
	}

	format, _ := args["format"].(string)

	result, wErr := WithDocument[[]types.DocumentSymbol](ctx, client, filePath, languageID, func(fileURI string) ([]types.DocumentSymbol, error) {
		return client.GetDocumentSymbols(ctx, fileURI)
	})
	if wErr != nil {
		return types.ErrorResult(fmt.Sprintf("list_symbols: %s", wErr)), nil
	}

	shifted := make([]types.DocumentSymbol, len(result))
	for i, s := range result {
		shifted[i] = shiftDocumentSymbol(s)
	}

	docSymbolHint := "Use blast_radius with this file to analyze blast radius."
	if format == "outline" {
		return AppendTokenMeta(appendHint(types.TextResult(renderOutline(shifted, 0)), docSymbolHint), filePath), nil
	}

	if OutputFormatFromContext(ctx) == "gcf" {
		payload := buildDocumentSymbolsPayload(shifted, filePath)
		encodedResult, eErr := EncodeResult(ctx, payload)
		if eErr != nil {
			return encodedResult, eErr
		}
		return AppendTokenMeta(appendHint(encodedResult, docSymbolHint), filePath), nil
	}
	encodedResult, eErr := EncodeResult(ctx, shifted)
	if eErr != nil {
		return encodedResult, eErr
	}
	return AppendTokenMeta(appendHint(encodedResult, docSymbolHint), filePath), nil
}

// workspaceSymbolEnriched is a SymbolInformation with an optional hover field.
type workspaceSymbolEnriched struct {
	types.SymbolInformation
	Hover string `json:"hover,omitempty"`
}

// workspaceSymbolsResponse is the structured response for find_symbol.
// symbols contains all matches (name/kind/location only). enriched contains
// the hover-enriched window defined by offset and limit. pagination describes
// the current window position.
type workspaceSymbolsResponse struct {
	Total      int                        `json:"total"`
	Symbols    []types.SymbolInformation  `json:"symbols"`
	Enriched   []workspaceSymbolEnriched  `json:"enriched,omitempty"`
	Pagination *workspaceSymbolPagination `json:"pagination,omitempty"`
}

type workspaceSymbolPagination struct {
	Offset int  `json:"offset"`
	Limit  int  `json:"limit"`
	More   bool `json:"more"`
}

// encodeWorkspaceSymbolsResult encodes a find_symbol result honoring the
// active output format (GCF graph payload vs JSON).
func encodeWorkspaceSymbolsResult(ctx context.Context, symbols []types.SymbolInformation) (types.ToolResult, error) {
	if OutputFormatFromContext(ctx) == "gcf" {
		return EncodeResult(ctx, buildWorkspaceSymbolsPayload(symbols))
	}
	return EncodeResult(ctx, symbols)
}

// HandleGetWorkspaceSymbols searches for symbols across the workspace.
//
// detail_level controls enrichment:
//   - "basic" (or empty): returns all matching symbols with name/kind/location only.
//   - "hover" (default when limit/offset used): returns all symbols in symbols[],
//     plus hover-enriched results for the offset..offset+limit window in enriched[].
//
// limit (default 3) and offset (default 0) control the enrichment window.
// The AI can paginate: read symbols[] to see all results, use offset to step
// through enriched detail windows without re-running the workspace search.
func HandleGetWorkspaceSymbols(ctx context.Context, client *lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	if err := CheckInitialized(client); err != nil {
		return types.ErrorResult(err.Error()), nil
	}
	return HandleGetWorkspaceSymbolsMulti(ctx, []*lsp.LSPClient{client}, args)
}

// perServerQueryTimeout caps each server's workspace query in multi-server
// fan-out: one slow server must degrade to a "did not answer" note instead
// of stretching the aggregate by its full workspace-ready wait plus request
// timeout. A variable so tests can shorten it.
var perServerQueryTimeout = 30 * time.Second

// maxParallelServerQueries bounds the goroutines one fan-out issues, so a
// large connected-server set cannot stampede the process.
//
// The per-server cap starts when a server gets one of these slots, so with n
// servers that all hang the call can take about ceil(n/4) times
// perServerQueryTimeout (1 fast plus 5 hanging servers with a 1s cap took 2s).
const maxParallelServerQueries = 4

// isQueryCapExpiry reports whether err is a per-server query context
// expiring (as opposed to a genuine server error), so it can be reported as
// "did not answer" rather than as a failure.
func isQueryCapExpiry(err error) bool {
	return errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled)
}

// HandleGetWorkspaceSymbolsMulti is the multi-server fan-out of find_symbol
// (issue #55): server-less workspace queries must not be bound to the default
// server, which in auto-detect mode may not own the workspace's documents
// (e.g. clangd answering 0 for MQL symbols). The query runs against every
// initialized client; each symbol is tagged with the server that produced it
// ("server" field, empty when a single server answers). Single-client sets
// behave byte-identically to HandleGetWorkspaceSymbols in JSON and in basic
// GCF; hover-detail GCF gains an empty "Server" column in both its Enriched
// and Symbols sections on single-server output, because gcf-go's tabular
// encoder ignores omitempty (a gcf-go limitation, not reproduced by JSON or
// the basic graph encoding).
func HandleGetWorkspaceSymbolsMulti(ctx context.Context, clients []*lsp.LSPClient, args map[string]any) (types.ToolResult, error) {
	// At least one initialized client is required to run the query: a slice
	// of nil or fresh clients must produce the not-initialized error, not a
	// successful-looking "No matches" hint. (CodeRabbit #59 thread 2)
	hasInitialized := false
	for _, c := range clients {
		if c != nil && c.IsInitialized() {
			hasInitialized = true
			break
		}
	}
	if !hasInitialized {
		return types.ErrorResult(notInitializedMessage(clients...)), nil
	}

	query, _ := args["query"].(string)
	detailLevel, _ := args["detail_level"].(string)
	limit := 3
	if v, ok := toIntOpt(args, "limit"); ok && v > 0 {
		limit = v
	}
	offset := 0
	if v, ok := toIntOpt(args, "offset"); ok && v >= 0 {
		offset = v
	}

	// Fan out; tag each symbol with its producing server (stable order:
	// client list order, then server answer order — the client list is
	// default-first, so the default server's answers lead the merged list
	// no matter which server finishes first).
	type serverSymbol struct {
		sym    types.SymbolInformation
		client *lsp.LSPClient
	}

	// serverQueryOutcome records one initialized server's fan-out result:
	// its answers, its provenance tag, and how the query ended (answered,
	// errored, or did not answer within the per-server cap).
	type serverQueryOutcome struct {
		client   *lsp.LSPClient
		name     string
		syms     []types.SymbolInformation
		err      error
		timedOut bool
	}

	anyDeclared := false
	for _, client := range clients {
		if client != nil && client.IsInitialized() && client.HasCapability("workspaceSymbolProvider") {
			anyDeclared = true
			break
		}
	}

	serverTag := func(clientIdx int, client *lsp.LSPClient) string {
		name, _ := client.GetServerInfo()
		if name == "" {
			name = "server-" + itoa(clientIdx)
		}
		return name
	}

	outcomes := make([]*serverQueryOutcome, len(clients))
	if len(clients) == 1 {
		// Single-server set: query inline with no per-server cap, so the
		// single-server path stays byte-identical to the historical
		// HandleGetWorkspaceSymbols behavior.
		for clientIdx, client := range clients {
			if client == nil || !client.IsInitialized() {
				continue
			}
			syms, err := client.GetWorkspaceSymbols(ctx, query)
			outcomes[clientIdx] = &serverQueryOutcome{
				client: client,
				name:   serverTag(clientIdx, client),
				syms:   syms,
				err:    err,
			}
		}
	} else {
		// Multi-server fan-out queries concurrently under a per-server cap:
		// querying sequentially lets every connected server add its full
		// workspace-ready wait plus request timeout to the worst-case
		// latency, and one hanging server would stall the aggregate instead
		// of degrading to a "did not answer" note. (CodeRabbit #59 review
		// thread 5)
		var wg sync.WaitGroup
		sem := make(chan struct{}, maxParallelServerQueries)
		for clientIdx, client := range clients {
			if client == nil || !client.IsInitialized() {
				continue
			}
			wg.Add(1)
			go func(idx int, c *lsp.LSPClient) {
				defer wg.Done()
				sem <- struct{}{}
				defer func() { <-sem }()
				qctx, cancel := context.WithTimeout(ctx, perServerQueryTimeout)
				defer cancel()
				type queryResult struct {
					syms []types.SymbolInformation
					err  error
				}
				// GetWorkspaceSymbols honors qctx; the select additionally
				// keeps the bound if any client path ever blocks past it.
				done := make(chan queryResult, 1)
				go func() {
					syms, err := c.GetWorkspaceSymbols(qctx, query)
					done <- queryResult{syms, err}
				}()
				out := &serverQueryOutcome{client: c, name: serverTag(idx, c)}
				select {
				case r := <-done:
					out.syms, out.err = r.syms, r.err
				case <-qctx.Done():
					out.timedOut = true
				}
				outcomes[idx] = out
			}(clientIdx, client)
		}
		wg.Wait()
	}

	var merged []serverSymbol
	var firstErr error
	errored, timedOut := 0, 0
	var failedBy, unansweredBy []string

	// A cancelled or expired CALLER context is not a per-server cap expiry:
	// surface the caller's own error instead of the aggregate "did not answer
	// within <cap>" wording — the single-server path runs with no cap at all,
	// so any ctx error there is the caller's, and a caller deadline shorter
	// than the cap would otherwise be misreported as a cap timeout.
	if err := ctx.Err(); err != nil {
		return types.ErrorResult(fmt.Sprintf("find_symbol: %s", err)), nil
	}

	// Multi-server output mode counts INITIALIZED clients, not slice length:
	// one initialized plus one stale client is a single-server answer and
	// must not gain "server" tags, @server provenance, or multi-server
	// wording. (mirrors HandleGetServerCapabilities)
	initializedCount := countInitialized(clients)

	for _, out := range outcomes {
		if out == nil {
			continue
		}
		switch {
		case out.timedOut || isQueryCapExpiry(out.err):
			timedOut++
			unansweredBy = append(unansweredBy, out.name)
		case out.err != nil:
			errored++
			failedBy = append(failedBy, out.name+": "+out.err.Error())
			if firstErr == nil {
				firstErr = out.err
			}
		default:
			for _, s := range out.syms {
				if initializedCount > 1 {
					s.Server = out.name
				}
				merged = append(merged, serverSymbol{sym: s, client: out.client})
			}
		}
	}

	// The denominator counts only the clients that actually ran the query:
	// nil and uninitialized members are skipped and must not inflate the
	// server total. (CodeRabbit #59 re-review thread) It counts the outcomes,
	// not the clients initialized now: a server that died during the query
	// is no longer initialized, so counting afterwards made its failure
	// vanish and an empty success came back instead of the error.
	queriedServers := 0
	for _, out := range outcomes {
		if out != nil {
			queriedServers++
		}
	}
	if len(merged) == 0 && errored+timedOut == queriedServers && queriedServers > 0 {
		if firstErr != nil {
			return types.ErrorResult(fmt.Sprintf("find_symbol: %s", firstErr)), nil
		}
		return types.ErrorResult(fmt.Sprintf("find_symbol: all %d connected servers did not answer within %s", queriedServers, perServerQueryTimeout)), nil
	}

	// Deduplicate identical results across servers: the same symbol (name +
	// location) reported by more than one connected server is one symbol,
	// not two. The first occurrence wins — the client list is default-first,
	// so the default server's copy is kept. Duplicates reported by one and
	// the same server are that server's own answer and stay. Single-server
	// sets are untouched: every entry shares one contributor.
	// (CodeRabbit #59 review thread 6)
	if initializedCount > 1 {
		type symKey struct {
			name    string
			uri     string
			line    int
			char    int
			endLine int
			endChar int
		}
		firstBy := make(map[symKey]int, len(merged))
		var deduped []serverSymbol
		for _, ms := range merged {
			k := symKey{
				name:    ms.sym.Name,
				uri:     ms.sym.Location.URI,
				line:    ms.sym.Location.Range.Start.Line,
				char:    ms.sym.Location.Range.Start.Character,
				endLine: ms.sym.Location.Range.End.Line,
				endChar: ms.sym.Location.Range.End.Character,
			}
			if first, ok := firstBy[k]; ok {
				if deduped[first].client == ms.client {
					deduped = append(deduped, ms)
				}
				continue
			}
			firstBy[k] = len(deduped)
			deduped = append(deduped, ms)
		}
		merged = deduped
	}

	symbols := make([]types.SymbolInformation, len(merged))
	for i, ms := range merged {
		symbols[i] = ms.sym
	}

	// Server-failure provenance is built once and appended to EVERY
	// partial-result branch — basic, hover-enriched, and the empty-result
	// paths — so callers can never mistake an incomplete fan-out for a
	// complete answer. (CodeRabbit #59 thread 3) The note names the failing
	// servers: a bare count does not tell the caller which server to
	// restart or re-query. (CodeRabbit #59 review thread 6)
	failureNote := ""
	// Skipped servers are surfaced too: a crashed or uninitialized member
	// of the fan-out is silently dropped by the query loop, and an empty
	// aggregate over such a set would otherwise look like an authoritative
	// "not found" (the false empty result issue #55 reported).
	skipped, skippedBy := 0, []string(nil)
	for idx, client := range clients {
		if client == nil || !client.IsInitialized() {
			skipped++
			skippedBy = append(skippedBy, fmt.Sprintf("server-%d", idx))
		}
	}
	// Servers that answered without supporting workspace symbols answered
	// [] for everything; their files were not searched.
	var unsupportedBy []string
	if anyDeclared && len(clients) > 1 {
		for idx, c := range clients {
			if c != nil && c.IsInitialized() && !c.HasCapability("workspaceSymbolProvider") {
				unsupportedBy = append(unsupportedBy, serverTag(idx, c))
			}
		}
	}
	if len(clients) > 1 && (errored > 0 || timedOut > 0 || skipped > 0 || len(unsupportedBy) > 0) {
		var clauses []string
		if len(unsupportedBy) > 0 {
			if len(unsupportedBy) == 1 {
				clauses = append(clauses, fmt.Sprintf("%s does not support workspace symbol search, so its files were not searched", unsupportedBy[0]))
			} else {
				clauses = append(clauses, fmt.Sprintf("%s do not support workspace symbol search, so their files were not searched", strings.Join(unsupportedBy, ", ")))
			}
		}
		if errored > 0 {
			clauses = append(clauses, fmt.Sprintf("%d of %d servers failed the query (%s)", errored, queriedServers, strings.Join(failedBy, "; ")))
		}
		if timedOut > 0 {
			clauses = append(clauses, fmt.Sprintf("%s did not answer within %s", strings.Join(unansweredBy, ", "), perServerQueryTimeout))
		}
		if skipped > 0 {
			clauses = append(clauses, fmt.Sprintf("%d of %d connected servers were not initialized and were skipped (%s)", skipped, len(clients), strings.Join(skippedBy, ", ")))
		}
		failureNote = " Note: " + strings.Join(clauses, "; ") + "."
	}

	wsSymHint := "Use inspect_symbol on a symbol for type details."
	// An empty result has distinct causes; qualify it instead of presenting
	// it as an authoritative "not found". The cause note is appended AFTER
	// the detail-specific encoding below — not via an early return — so the
	// response keeps its established envelope (workspaceSymbolsResponse with
	// total/symbols for hover detail) even when empty. (issue #42;
	// CodeRabbit #51 thread 1)
	emptyCause := ""
	if len(symbols) == 0 {
		if !anyDeclared {
			emptyCause = "No matches. The server does not declare the workspaceSymbolProvider capability — workspace symbol search is unavailable for this language server."
			if initializedCount > 1 {
				emptyCause = "No matches. None of the connected servers declare the workspaceSymbolProvider capability — workspace symbol search is unavailable."
			}
		} else if note := noteIndexCoverageMulti(ctx, clients); note != "" {
			emptyCause = "No matches. Note: " + note + "."
		}
	}
	if detailLevel == "basic" || detailLevel == "" {
		encoded, _ := encodeWorkspaceSymbolsResult(ctx, symbols)
		return appendHint(encoded, emptyHint(emptyCause, wsSymHint)+failureNote), nil
	}

	// Enrich the offset..offset+limit window with hover info, using the
	// server that owns each symbol.
	resp := workspaceSymbolsResponse{
		Total:   len(symbols),
		Symbols: symbols,
	}

	if start, end, pg := symbolPaginationWindow(len(symbols), offset, limit); pg != nil {
		resp.Pagination = pg
		window := merged[start:end]
		enriched := make([]workspaceSymbolEnriched, len(window))
		for i, ms := range window {
			enriched[i] = workspaceSymbolEnriched{SymbolInformation: ms.sym}
			filePath, pErr := URIToFilePath(ms.sym.Location.URI)
			if pErr == nil {
				pos := types.Position{
					Line:      ms.sym.Location.Range.Start.Line + 1,
					Character: ms.sym.Location.Range.Start.Character + 1,
				}
				hoverText, hErr := WithDocument[string](ctx, ms.client, filePath, "", func(uri string) (string, error) {
					return ms.client.GetInfoOnLocation(ctx, uri, pos)
				})
				if hErr == nil && hoverText != "" {
					enriched[i].Hover = hoverText
				}
			}
		}
		resp.Enriched = enriched
	}

	encoded, _ := EncodeResult(ctx, resp)
	return appendHint(encoded, emptyHint(emptyCause, wsSymHint)+failureNote), nil
}

// emptyHint picks the hint for a (possibly empty) result: the empty-cause
// note wins when present, otherwise the generic next-step hint.
func emptyHint(cause, fallback string) string {
	if cause != "" {
		return cause
	}
	return fallback
}

// countInitialized counts non-nil initialized clients in the set.
func countInitialized(clients []*lsp.LSPClient) int {
	n := 0
	for _, c := range clients {
		if c != nil && c.IsInitialized() {
			n++
		}
	}
	return n
}

// itoa is a minimal integer formatter for server-N labels.
func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b []byte
	for i > 0 {
		b = append([]byte{byte('0' + i%10)}, b...)
		i /= 10
	}
	return string(b)
}

// toIntOpt reads an integer argument without error — returns (value, true) if present and valid.
func toIntOpt(args map[string]any, key string) (int, bool) {
	v, err := toInt(args, key)
	return v, err == nil
}

// symbolPaginationWindow computes the enrichment window [start, end) and pagination
// metadata for a result set of size total. Returns nil pagination when offset is
// out of bounds. Extracted for testing.
func symbolPaginationWindow(total, offset, limit int) (start, end int, p *workspaceSymbolPagination) {
	if offset >= total || total == 0 {
		return 0, 0, nil
	}
	end = offset + limit
	if end > total {
		end = total
	}
	return offset, end, &workspaceSymbolPagination{
		Offset: offset,
		Limit:  limit,
		More:   end < total,
	}
}

// extractPosition reads line and column from args, validates 1-indexed.
func extractPosition(args map[string]any) (line, col int, err error) {
	line, err = toInt(args, "line")
	if err != nil {
		return 0, 0, fmt.Errorf("line: %w", err)
	}
	if line < 1 {
		return 0, 0, fmt.Errorf("line must be >= 1, got %d", line)
	}

	col, err = toInt(args, "column")
	if err != nil {
		return 0, 0, fmt.Errorf("column: %w", err)
	}
	if col < 1 {
		return 0, 0, fmt.Errorf("column must be >= 1, got %d", col)
	}

	return line, col, nil
}

// extractRange reads start/end line and column from args, validates 1-indexed and ordering.
func extractRange(args map[string]any) (types.Range, error) {
	startLine, err := toInt(args, "start_line")
	if err != nil {
		return types.Range{}, fmt.Errorf("start_line: %w", err)
	}
	if startLine < 1 {
		return types.Range{}, fmt.Errorf("start_line must be >= 1, got %d", startLine)
	}

	startCol, err := toInt(args, "start_column")
	if err != nil {
		return types.Range{}, fmt.Errorf("start_column: %w", err)
	}
	if startCol < 1 {
		return types.Range{}, fmt.Errorf("start_column must be >= 1, got %d", startCol)
	}

	endLine, err := toInt(args, "end_line")
	if err != nil {
		return types.Range{}, fmt.Errorf("end_line: %w", err)
	}
	if endLine < 1 {
		return types.Range{}, fmt.Errorf("end_line must be >= 1, got %d", endLine)
	}

	endCol, err := toInt(args, "end_column")
	if err != nil {
		return types.Range{}, fmt.Errorf("end_column: %w", err)
	}
	if endCol < 1 {
		return types.Range{}, fmt.Errorf("end_column must be >= 1, got %d", endCol)
	}

	// start must not be after end
	if startLine > endLine || (startLine == endLine && startCol > endCol) {
		return types.Range{}, fmt.Errorf("start position (%d:%d) must not be after end position (%d:%d)",
			startLine, startCol, endLine, endCol)
	}

	return types.Range{
		Start: types.Position{Line: startLine - 1, Character: startCol - 1},
		End:   types.Position{Line: endLine - 1, Character: endCol - 1},
	}, nil
}

// shiftDocumentSymbol converts all positions in a DocumentSymbol (and its children)
// from 0-based LSP convention to 1-based for MCP tool output.
func shiftDocumentSymbol(s types.DocumentSymbol) types.DocumentSymbol {
	s.Range = shiftRange(s.Range)
	s.SelectionRange = shiftRange(s.SelectionRange)
	for i, c := range s.Children {
		s.Children[i] = shiftDocumentSymbol(c)
	}
	return s
}

func shiftRange(r types.Range) types.Range {
	return types.Range{
		Start: types.Position{Line: r.Start.Line + 1, Character: r.Start.Character + 1},
		End:   types.Position{Line: r.End.Line + 1, Character: r.End.Character + 1},
	}
}

// renderOutline renders a DocumentSymbol tree as compact markdown for LLM consumption.
// Each symbol appears as "name [Kind] :line", indented two spaces per depth level.
// Children are rendered recursively beneath their parent.
func renderOutline(symbols []types.DocumentSymbol, depth int) string {
	var b strings.Builder
	indent := strings.Repeat("  ", depth)
	for _, s := range symbols {
		fmt.Fprintf(&b, "%s%s [%s] :%d\n", indent, s.Name, symbolKindName(int(s.Kind)), s.Range.Start.Line)
		if len(s.Children) > 0 {
			b.WriteString(renderOutline(s.Children, depth+1))
		}
	}
	return b.String()
}

// symbolKindName maps LSP SymbolKind integers to readable names.
func symbolKindName(kind int) string {
	names := map[int]string{
		1: "File", 2: "Module", 3: "Namespace", 4: "Package", 5: "Class",
		6: "Method", 7: "Property", 8: "Field", 9: "Constructor", 10: "Enum",
		11: "Interface", 12: "Function", 13: "Variable", 14: "Constant",
		22: "EnumMember", 23: "Struct", 26: "TypeParameter",
	}
	if n, ok := names[kind]; ok {
		return n
	}
	return fmt.Sprintf("Kind%d", kind)
}

// toInt extracts an integer from args[key]. Handles float64 (JSON default) and int.
func toInt(args map[string]any, key string) (int, error) {
	v, ok := args[key]
	if !ok {
		return 0, fmt.Errorf("missing required argument %q", key)
	}
	switch n := v.(type) {
	case float64:
		return int(n), nil
	case int:
		return n, nil
	case int64:
		return int(n), nil
	default:
		return 0, fmt.Errorf("argument %q must be a number, got %T", key, v)
	}
}

// buildDocumentSymbolsPayload converts document symbols into a flat graph Payload.
func buildDocumentSymbolsPayload(symbols []types.DocumentSymbol, filePath string) *gcfgo.Payload {
	var gcfSymbols []gcfgo.Symbol
	for i, sym := range symbols {
		score := max(0.1, 1.0-float64(i)*0.02)
		gcfSymbols = append(gcfSymbols, gcfgo.Symbol{
			QualifiedName: gcf.QualifiedName(filePath, sym.Name),
			Kind:          gcf.MapSymbolKind(sym.Kind),
			Score:         score,
			Provenance:    "lsp_resolved",
			Distance:      0,
		})
	}
	return gcf.BuildGraphPayload("list_symbols", gcfSymbols, nil)
}

// sanitizeServerForProvenance makes a server name safe for the GCF wire
// format: the GCF decoder splits symbol lines on whitespace
// (strings.Fields), so a name like "MQL Language Server" would decode as
// provenance "lsp_resolved@MQL" with the trailing words corrupting the
// line. Whitespace and the '@' source/instance separator used by the
// lsp_resolved@<server> convention become underscores. (CodeRabbit #59
// thread 1, review thread 5)
func sanitizeServerForProvenance(name string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsSpace(r) || r == '@' {
			return '_'
		}
		return r
	}, name)
}

// buildWorkspaceSymbolsPayload converts workspace symbols into a flat graph Payload.
func buildWorkspaceSymbolsPayload(symbols []types.SymbolInformation) *gcfgo.Payload {
	var gcfSymbols []gcfgo.Symbol
	// Score decay is per server, not per merged-list position: decaying by
	// global position always ranks every non-default server's results below
	// the default server's, however well they matched. Each server's answers
	// decay from 1.0 by their rank within that server, so equal servers
	// compete on equal footing while a single-server payload (one decay
	// sequence) stays byte-identical. (CodeRabbit #59 review thread 6)
	posByServer := make(map[string]int, len(symbols))
	for _, sym := range symbols {
		pos := posByServer[sym.Server]
		posByServer[sym.Server] = pos + 1
		fp, _ := URIToFilePath(sym.Location.URI)
		score := max(0.1, 1.0-float64(pos)*0.02)
		// Multi-server fan-out: the GCF wire format has no server field, so
		// the producing server rides in provenance as "lsp_resolved@<server>"
		// (an empty Server — single-server mode — keeps the plain token, so
		// single-client wire bytes are unchanged). A dedicated source field
		// belongs upstream in gcf-go. The name is sanitized for the
		// whitespace-delimited GCF decoder. (CodeRabbit #59 thread 1)
		prov := "lsp_resolved"
		if sym.Server != "" {
			prov += "@" + sanitizeServerForProvenance(sym.Server)
		}
		gcfSymbols = append(gcfSymbols, gcfgo.Symbol{
			QualifiedName: gcf.QualifiedName(fp, sym.Name),
			Kind:          gcf.MapSymbolKind(sym.Kind),
			Score:         score,
			Provenance:    prov,
			Distance:      0,
		})
	}
	return gcf.BuildGraphPayload("find_symbol", gcfSymbols, nil)
}
