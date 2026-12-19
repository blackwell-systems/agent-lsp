package tools

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// Limits for loading the files that mention a symbol. Each is type-checked and
// kept in memory by the server.
const (
	haskellLoadMax     = 50
	haskellLoadTimeout = 60 * time.Second
)

// loadHaskellUses makes haskell-language-server load the files that mention
// symbols, so that references, callers and rename cover them (see
// LSPClient.LoadHaskellFiles). It returns a note naming the files that could
// not be covered, or "". It does nothing for other servers.
func loadHaskellUses(ctx context.Context, client *lsp.LSPClient, symbols ...string) string {
	if !client.IsHaskell() {
		return ""
	}
	opened := openedDocumentPaths(client)
	skip := func(path string) bool { return opened[canonicalizeIndexCoveragePath(path)] }
	// With no readable name (an operator, say), every file is a candidate.
	word := wholeWord(symbols...)
	var mentioning []string
	for _, ext := range []string{".hs", ".lhs"} {
		mentioning = append(mentioning, sourceFilesMentioning(client.RootDir(), ext, word, skip)...)
	}
	var missing []string
	if len(mentioning) > haskellLoadMax {
		mentioning, missing = mentioning[:haskellLoadMax], mentioning[haskellLoadMax:]
	}
	load := make(map[string]string, len(mentioning))
	for _, path := range mentioning {
		if b, err := os.ReadFile(path); err == nil {
			load[path] = string(b)
		}
	}
	if len(load) > 0 {
		missing = append(missing, client.LoadHaskellFiles(ctx, load, haskellLoadTimeout)...)
	}
	if len(missing) == 0 {
		return ""
	}
	slices.Sort(missing)
	missing = slices.Compact(missing)
	return fmt.Sprintf("%d Haskell file(s) that may use it are not loaded in the language server, so uses there are missing from this result: %s. A file can be loaded when it belongs to a component of the .cabal file and the project builds; open it and check get_diagnostics for the reason", len(missing), shortList(missing))
}

// uncoveredUses returns a note naming files whose uses of symbols the server
// cannot report, for the servers that know only part of the workspace.
func uncoveredUses(ctx context.Context, client *lsp.LSPClient, symbols ...string) string {
	if note := loadHaskellUses(ctx, client, symbols...); note != "" {
		return note
	}
	return leanUnindexedNote(client, symbols...)
}

var (
	haskellModuleLine = regexp.MustCompile(`^module\s`)
	haskellWhere      = regexp.MustCompile(`(^|[\s)])where\s*(--.*)?$`)
)

// haskellHeaderEnd returns the 0-based last line of a file's module header,
// which holds the export list, or -1 when it has none.
func haskellHeaderEnd(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return -1
	}
	inHeader := false
	for i, line := range strings.Split(string(b), "\n") {
		line = strings.TrimRight(line, "\r")
		inHeader = inHeader || haskellModuleLine.MatchString(line)
		if inHeader && haskellWhere.MatchString(line) {
			return i
		}
	}
	return -1
}

// haskellBodyStart returns where replacing a symbol's body starts. A Haskell
// declaration has no separate body: a function is one or more equations, each
// beginning with its name, so new text must be complete equations. The
// signature above them stays unless the new text brings its own.
func haskellBodyStart(symbol, newBody string, loc *SymbolLocation) (at types.Position, reason string) {
	b, err := os.ReadFile(loc.FilePath)
	lines := strings.Split(string(b), "\n")
	first := loc.SelectionRange.Start
	if err != nil || first.Line >= len(lines) {
		return at, "the file could not be read"
	}
	if !strings.HasPrefix(strings.TrimLeft(lines[first.Line], " "), symbol) {
		return loc.Range.Start, "" // a type, class or instance: the text is the whole declaration
	}
	rest, ok := strings.CutPrefix(strings.TrimSpace(newBody), symbol)
	if !ok {
		return at, fmt.Sprintf("in Haskell pass the complete equations, each starting with the name, such as \"%s x = ...\"", symbol)
	}
	if strings.HasPrefix(strings.TrimSpace(rest), "::") {
		return loc.Range.Start, ""
	}
	return first, ""
}

// haskellCommentStart moves the start of a declaration up over the comment
// directly above it, which would otherwise end up documenting what follows.
func haskellCommentStart(path string, start types.Position) types.Position {
	b, err := os.ReadFile(path)
	lines := strings.Split(string(b), "\n")
	if err != nil || start.Character != 0 || start.Line >= len(lines) {
		return start
	}
	for start.Line > 0 && strings.HasPrefix(lines[start.Line-1], "--") {
		start.Line--
	}
	return start
}
