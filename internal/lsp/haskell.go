package lsp

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/blackwell-systems/agent-lsp/internal/types"
	uripkg "github.com/blackwell-systems/agent-lsp/internal/uri"
)

// haskellDebounce outlasts the 100ms haskell-language-server holds back a
// publication that clears a file's diagnostics.
const haskellDebounce = 300 * time.Millisecond

// IsHaskell reports whether the server is haskell-language-server. It sends no
// serverInfo, so a daemon client, which has no binary name, is recognized by
// the commands its ghcide core registers.
func (c *LSPClient) IsHaskell() bool {
	if c == nil {
		return false
	}
	if strings.HasPrefix(c.ServerBinary(), "haskell-language-server") {
		return true
	}
	provider, _ := c.getCapabilityRaw("executeCommandProvider").(map[string]any)
	commands, _ := provider["commands"].([]any)
	for _, cmd := range commands {
		if s, ok := cmd.(string); ok && strings.Contains(s, ":ghcide-") {
			return true
		}
	}
	return false
}

// awaitHaskellChecked blocks until haskell-language-server has type-checked
// the current text of every uri, and reports whether it did.
//
// It publishes diagnostics only when they differ from the last it sent for the
// file, so a clean file gets no publication at all and a broken one that is
// reopened gets none either: silence never said whether the check was over.
// Code lenses need the finished type check, and what it found is published
// before they are answered (a cleared list up to haskellDebounce later). An
// error answer is an end too: the file could not be loaded or parsed, which is
// published as a diagnostic.
func (c *LSPClient) awaitHaskellChecked(ctx context.Context, uris []string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, uri := range uris {
		_, err := c.sendRequest(ctx, "textDocument/codeLens", map[string]any{
			"textDocument": map[string]any{"uri": uri},
		})
		var rpcErr *RPCError
		if err != nil && !errors.As(err, &rpcErr) {
			return false
		}
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(haskellDebounce):
	}
	// Checked and nothing ever published: the file is clean.
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	for _, uri := range uris {
		if key := NormalizeFileURI(uri); c.diags[key] == nil {
			c.diags[key] = []types.LSPDiagnostic{}
		}
	}
	return true
}

// LoadHaskellFiles opens files and waits until the server has checked them.
//
// haskell-language-server knows the uses of a symbol only in files it has
// loaded: those in the component (library, executable, test suite) of an open
// file. References to a library function left out every caller in the
// executables and tests, and a rename left them broken. It returns the files
// that could not be loaded before timeout.
func (c *LSPClient) LoadHaskellFiles(ctx context.Context, files map[string]string, timeout time.Duration) (failed []string) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for path, text := range files {
		if err := c.OpenDocument(ctx, PathToFileURI(path), text, "haskell"); err != nil {
			failed = append(failed, path)
		}
	}
	for path := range files {
		if _, err := c.sendRequest(ctx, "textDocument/codeLens", map[string]any{
			"textDocument": map[string]any{"uri": PathToFileURI(path)},
		}); err != nil {
			failed = append(failed, path)
		}
	}
	return failed
}

// dropHaskellDeclarations removes a symbol's own declaration from its
// references. haskell-language-server lists it whatever includeDeclaration
// says, so nothing ever looked unused. The declaration is the definition
// itself, the type signature, and for a top-level function the start of each
// equation, all of which begin their line at the definition's column.
func dropHaskellDeclarations(refs, defs []types.Location) []types.Location {
	for _, def := range defs {
		defKey := NormalizeFileURI(def.URI)
		var lines []string
		if b, err := os.ReadFile(uripkg.URIToPath(def.URI)); err == nil {
			lines = strings.Split(string(b), "\n")
		}
		// A type's definition is its whole declaration; its name is the
		// first reference on the first line of it.
		self := -1
		for i, r := range refs {
			if NormalizeFileURI(r.URI) != defKey || r.Range.Start.Line != def.Range.Start.Line || r.Range.Start.Character < def.Range.Start.Character {
				continue
			}
			if self < 0 || r.Range.Start.Character < refs[self].Range.Start.Character {
				self = i
			}
		}
		name := ""
		if self >= 0 {
			name = haskellNameAt(lines, refs[self].Range)
		}
		kept := make([]types.Location, 0, len(refs))
		for i, r := range refs {
			if i == self {
				continue
			}
			at := r.Range.Start
			if NormalizeFileURI(r.URI) == defKey && at.Character == def.Range.Start.Character &&
				(at.Character == 0 || isHaskellSignature(lines, r.Range)) {
				continue
			}
			// Code written by "deriving" uses the type at places that name
			// something else, such as its fields.
			if text := haskellNameAt(lines, r.Range); name != "" && text != "" && text != name && NormalizeFileURI(r.URI) == defKey {
				continue
			}
			kept = append(kept, r)
		}
		refs = kept
	}
	return refs
}

// haskellNameAt returns the unqualified name at r, or "" when r is not one
// plain name on one line.
func haskellNameAt(lines []string, r types.Range) string {
	if r.Start.Line >= len(lines) || r.Start.Line != r.End.Line {
		return ""
	}
	units := utf16.Encode([]rune(lines[r.Start.Line]))
	if r.Start.Character >= r.End.Character || r.End.Character > len(units) {
		return ""
	}
	text := string(utf16.Decode(units[r.Start.Character:r.End.Character]))
	if strings.ContainsAny(text, " ()`") {
		return ""
	}
	return text[strings.LastIndex(text, ".")+1:]
}

// isHaskellSignature reports whether the name at r is followed by "::".
// Columns are used as byte offsets: what precedes the name is indentation.
func isHaskellSignature(lines []string, r types.Range) bool {
	if r.Start.Line >= len(lines) || r.Start.Line != r.End.Line {
		return false
	}
	line := lines[r.Start.Line]
	return r.End.Character <= len(line) && strings.TrimSpace(line[:r.Start.Character]) == "" &&
		strings.HasPrefix(strings.TrimSpace(line[r.End.Character:]), "::")
}

// unwrapHaskellModule lifts a file's declarations out of the module symbol
// haskell-language-server puts around them and drops its "imports" group, so
// they are found by name like those of other languages.
func unwrapHaskellModule(syms []types.DocumentSymbol) []types.DocumentSymbol {
	const file, module = 1, 2 // LSP symbol kinds
	var out []types.DocumentSymbol
	for _, s := range syms {
		switch {
		case s.Kind == module && s.Name == "imports":
		case s.Kind == file || s.Kind == module:
			out = append(out, unwrapHaskellModule(s.Children)...)
		default:
			out = append(out, s)
		}
	}
	return out
}

// includeHaskellSignatures extends the range of each top-level function up
// over its type signature. The server's range covers only the equations, so a
// position in the signature, which is where workspace/symbol points, belonged
// to no symbol, and code inserted before the function split the two. The
// selection range still starts at the first equation.
func includeHaskellSignatures(syms []types.DocumentSymbol, lines []string) {
	for i := range syms {
		start := &syms[i].Range.Start
		if start.Character != 0 || start.Line >= len(lines) || !strings.HasPrefix(lines[start.Line], syms[i].Name) {
			continue // a type, class or instance: it starts with a keyword
		}
		sig := start.Line - 1
		for sig >= 0 && strings.HasPrefix(lines[sig], " ") && strings.TrimSpace(lines[sig]) != "" {
			sig-- // a signature continued over several lines
		}
		if sig < 0 {
			continue
		}
		// The "::" may be on the next line.
		rest, ok := strings.CutPrefix(lines[sig], syms[i].Name)
		if rest = strings.TrimSpace(rest); ok && (rest == "" || strings.HasPrefix(rest, "::")) {
			start.Line = sig
		}
	}
}
