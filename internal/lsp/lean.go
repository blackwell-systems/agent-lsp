package lsp

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/types"
	uripkg "github.com/blackwell-systems/agent-lsp/internal/uri"
)

// leanServerName is the name Lean 4's language server gives in serverInfo.
// The command line cannot identify it: it is started as "lake serve", and a
// daemon client has no binary name at all.
const leanServerName = "Lean 4 Server"

// leanIndexWait bounds the wait for Lean to load its reference index.
const leanIndexWait = 60 * time.Second

// leanImportScanMax bounds how many files are read to find importers.
const leanImportScanMax = 5000

// leanImportLine matches an import, with the module system's modifiers.
var leanImportLine = regexp.MustCompile(`(?m)^(?:public |private |meta )*import (?:all )?([^\s]+)`)

// leanBuildLibDirs are where Lake writes compiled modules, newest layout
// first (releases before 4.17 had no "lean" level).
var leanBuildLibDirs = []string{
	filepath.Join(".lake", "build", "lib", "lean"),
	filepath.Join(".lake", "build", "lib"),
}

// IsLean reports whether the server is Lean 4's.
func (c *LSPClient) IsLean() bool {
	if c == nil {
		return false
	}
	name, _ := c.GetServerInfo()
	return name == leanServerName
}

// hasLeanProject reports whether there is any Lean to search: a Lake project or
// an open Lean file. Auto-detection starts the server wherever Lean is
// installed, and it answers workspace/symbol with the standard library, which
// put Lean's own names among the results in a Go project.
func (c *LSPClient) hasLeanProject() bool {
	for _, marker := range []string{"lakefile.toml", "lakefile.lean", "lean-toolchain"} {
		if _, err := os.Stat(filepath.Join(c.RootDir(), marker)); err == nil {
			return true
		}
	}
	for _, uri := range c.GetOpenDocuments() {
		if strings.HasSuffix(uri, ".lean") {
			return true
		}
	}
	return false
}

// LeanBuildLibDir returns the directory holding root's compiled modules, or
// "" when the project has never been built.
func LeanBuildLibDir(root string) string {
	for _, d := range leanBuildLibDirs {
		if dir := filepath.Join(root, d); len(leanIndexFiles(dir)) > 0 {
			return dir
		}
	}
	return ""
}

// leanIndexFiles returns the modification time of every .ilean file (a
// module's reference index) under dir.
func leanIndexFiles(dir string) map[string]time.Time {
	out := map[string]time.Time{}
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".ilean" {
			return nil
		}
		if info, err := d.Info(); err == nil {
			out[path] = info.ModTime()
		}
		return nil
	})
	return out
}

// allOpen reports whether every uri is an open document.
func (c *LSPClient) allOpen(uris []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, uri := range uris {
		if _, open := c.openDocs[uri]; !open {
			return false
		}
	}
	return true
}

// awaitLeanChecked blocks until Lean has finished checking the current
// version of every open document in uris, and reports whether it did.
//
// Lean publishes a file's diagnostics while it is still checking it: an empty
// list first, then each error as its proof is reached. A proof that takes
// longer than the settle window left the empty list looking final, so a
// broken file was reported clean. textDocument/waitForDiagnostics is Lean's
// own request for this: it answers once the given version is fully checked,
// after publishing everything it found.
func (c *LSPClient) awaitLeanChecked(ctx context.Context, uris []string, timeout time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for _, uri := range uris {
		c.mu.Lock()
		meta, open := c.openDocs[uri]
		version := meta.version
		c.mu.Unlock()
		if !open {
			return false
		}
		if _, err := c.sendRequest(ctx, "textDocument/waitForDiagnostics", map[string]any{
			"uri": uri, "version": version,
		}); err != nil {
			return false
		}
	}
	return true
}

// recordLeanIndex remembers the index files present when the server starts;
// the server loads those itself.
func (c *LSPClient) recordLeanIndex(root string) {
	seen := leanIndexFiles(filepath.Join(root, leanBuildLibDirs[1]))
	c.leanIndexMu.Lock()
	c.leanIndexSeen = seen
	c.leanIndexMu.Unlock()
}

// syncLeanIndex makes Lean's workspace-wide answers (references, callers,
// rename, workspace symbols) current before they are asked for.
//
// Lean knows the uses in files that are not open only from the .ilean files a
// build writes, and learns about new ones only from the client. They live in
// .lake, which the file watcher does not cover, so after a build the server
// kept answering from the old index. This reports the ones that changed, then
// waits until the server has loaded its index. uri may be empty when the query
// has no document.
func (c *LSPClient) syncLeanIndex(ctx context.Context, uri string) {
	if !c.IsLean() {
		return
	}
	now := leanIndexFiles(filepath.Join(c.RootDir(), leanBuildLibDirs[1]))
	c.leanIndexMu.Lock()
	var changes []map[string]any
	for path, mod := range now {
		old, had := c.leanIndexSeen[path]
		if had && old.Equal(mod) {
			continue
		}
		kind := 1 // created
		if had {
			kind = 2 // changed
		}
		changes = append(changes, map[string]any{"uri": PathToFileURI(path), "type": kind})
	}
	for path := range c.leanIndexSeen {
		if _, still := now[path]; !still {
			changes = append(changes, map[string]any{"uri": PathToFileURI(path), "type": 3})
		}
	}
	c.leanIndexSeen = now
	c.leanIndexMu.Unlock()
	if len(changes) > 0 {
		_ = c.sendNotification("workspace/didChangeWatchedFiles", map[string]any{"changes": changes})
	}

	c.mu.Lock()
	meta, open := c.openDocs[uri]
	if !open {
		for u, m := range c.openDocs {
			if strings.HasSuffix(u, ".lean") {
				uri, meta, open = u, m, true
				break
			}
		}
	}
	version := meta.version
	c.mu.Unlock()
	if !open {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, leanIndexWait)
	defer cancel()
	// Older releases do not have this request; their answer is an error.
	_, _ = c.sendRequest(ctx, "$/lean/waitForILeans", map[string]any{"uri": uri, "version": version})
}

// leanFileImports caches the modules a file imports, as of modTime.
type leanFileImports struct {
	modTime time.Time
	modules []string
}

// leanImportsOutdated reports whether something the open document imports,
// directly or through another project file, changed on disk after it was
// opened.
//
// Lean loads a file's imports once, when it is opened, and afterwards only
// marks the file ("Imports are out of date"). Until it is reopened, hover,
// definitions and diagnostics in it are answered against the old imports: a
// type renamed in one file left every query in its importers resolving to
// nothing. Its notice arrives some time after the change, so the files are
// checked directly as well.
func (c *LSPClient) leanImportsOutdated(uri string, meta docMeta) bool {
	if !c.IsLean() || meta.openedAt.IsZero() {
		return false
	}
	for _, d := range c.GetDiagnostics(uri) {
		if strings.HasPrefix(d.Message, "Imports are out of date") {
			return true
		}
	}
	root := filepath.Clean(c.RootDir())
	seen := map[string]bool{filepath.Clean(meta.filePath): true}
	pending := []string{filepath.Clean(meta.filePath)}
	for len(pending) > 0 && len(seen) < leanImportScanMax {
		file := pending[len(pending)-1]
		pending = pending[:len(pending)-1]
		for _, module := range c.leanImportsOf(file) {
			dep, mod := leanModuleSource(root, file, module)
			if dep == "" || seen[dep] {
				continue
			}
			if mod.After(meta.openedAt) {
				return true
			}
			seen[dep] = true
			pending = append(pending, dep)
		}
	}
	return false
}

// leanImportsOf returns the modules file imports.
func (c *LSPClient) leanImportsOf(file string) []string {
	info, err := os.Stat(file)
	if err != nil {
		return nil
	}
	c.leanIndexMu.Lock()
	defer c.leanIndexMu.Unlock()
	if cached, ok := c.leanImports[file]; ok && cached.modTime.Equal(info.ModTime()) {
		return cached.modules
	}
	src, err := os.ReadFile(file)
	if err != nil {
		return nil
	}
	if c.leanImports == nil {
		c.leanImports = map[string]leanFileImports{}
	}
	modules := parseLeanImports(src)
	c.leanImports[file] = leanFileImports{modTime: info.ModTime(), modules: modules}
	return modules
}

func parseLeanImports(src []byte) []string {
	var modules []string
	for _, m := range leanImportLine.FindAllSubmatch(src, -1) {
		modules = append(modules, string(m[1]))
	}
	return modules
}

// leanModuleSource finds the project file defining module, looking from the
// importing file's directory up to root so a library's srcDir is covered. It
// returns "" for modules outside the project (Init, Mathlib).
func leanModuleSource(root, importer, module string) (string, time.Time) {
	rel := strings.ReplaceAll(module, ".", string(filepath.Separator)) + ".lean"
	for dir := filepath.Dir(importer); ; dir = filepath.Dir(dir) {
		if info, err := os.Stat(filepath.Join(dir, rel)); err == nil {
			return filepath.Join(dir, rel), info.ModTime()
		}
		if dir == root || len(dir) <= len(root) {
			return "", time.Time{}
		}
	}
}

// restartLeanFile closes and reopens an open document with text, so Lean
// loads its imports again (rebuilding the changed ones).
func (c *LSPClient) restartLeanFile(uri, text string, fromDisk bool) error {
	if err := c.sendNotification("textDocument/didClose", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	}); err != nil {
		return err
	}
	c.ResetDiagnostics(uri)
	c.mu.Lock()
	meta := c.openDocs[uri]
	meta.version++
	meta.sentHash = sha256.Sum256([]byte(text))
	meta.fromDisk = fromDisk
	meta.openedAt = time.Now()
	c.openDocs[uri] = meta
	c.mu.Unlock()
	return c.sendNotification("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": meta.languageID,
			"version":    meta.version,
			"text":       text,
		},
	})
}

// LeanImportersNote says which files import the edited ones, or returns "".
//
// Lean checks an importing file against the compiled module, never against
// unsaved text, so an edit that breaks every caller still evaluates as clean:
// the errors appear only once the edit is on disk and the importers are built.
func (c *LSPClient) LeanImportersNote(uris []string) string {
	root := c.RootDir()
	edited := map[string]bool{}
	var paths []string
	for _, uri := range uris {
		p := filepath.Clean(uripkg.URIToPath(uri))
		edited[p] = true
		paths = append(paths, p)
	}
	var importers []string
	visited := 0
	_ = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if path != root && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if filepath.Ext(path) != ".lean" || edited[path] {
			return nil
		}
		if visited++; visited > leanImportScanMax {
			return filepath.SkipAll
		}
		src, err := os.ReadFile(path)
		if err != nil {
			return nil
		}
		for _, module := range parseLeanImports(src) {
			suffix := string(filepath.Separator) + strings.ReplaceAll(module, ".", string(filepath.Separator)) + ".lean"
			for _, p := range paths {
				if strings.HasSuffix(p, suffix) {
					importers = append(importers, path)
					return nil
				}
			}
		}
		return nil
	})
	if len(importers) == 0 {
		return ""
	}
	shown, more := importers, ""
	if len(shown) > 5 {
		shown, more = shown[:5], fmt.Sprintf(" and %d more", len(importers)-5)
	}
	return fmt.Sprintf("Only the edited file was checked. %d file(s) import it (%s%s), and Lean checks those against the last compiled version, so errors this edit causes there are not shown. Run run_build after applying it.",
		len(importers), strings.Join(shown, ", "), more)
}

// LeanGoals is what Lean has left to prove at a position.
type LeanGoals struct {
	// InProof is true inside a tactic proof; Goals are then the goals open at
	// the position, none when all are closed.
	InProof bool
	Goals   []string
	// Expected is the type wanted of the term at ExpectedRange, outside a
	// tactic proof. Lean gives it for every term, not only for holes.
	Expected      string
	ExpectedRange types.Range
}

// GetLeanGoals asks Lean for the goals at a position. At the start of a tactic
// they are the goals before it runs, at its end those after it.
func (c *LSPClient) GetLeanGoals(ctx context.Context, uri string, pos types.Position) (LeanGoals, error) {
	var out LeanGoals
	params := map[string]any{"textDocument": map[string]any{"uri": uri}, "position": pos}
	raw, err := c.sendRequest(ctx, "$/lean/plainGoal", params)
	if err != nil {
		return out, err
	}
	var tactic *struct {
		Goals []string `json:"goals"`
	}
	if err := json.Unmarshal(raw, &tactic); err != nil {
		return out, err
	}
	if tactic != nil {
		out.InProof, out.Goals = true, tactic.Goals
		return out, nil
	}
	if raw, err = c.sendRequest(ctx, "$/lean/plainTermGoal", params); err != nil {
		return out, err
	}
	var term *struct {
		Goal  string      `json:"goal"`
		Range types.Range `json:"range"`
	}
	if err := json.Unmarshal(raw, &term); err != nil {
		return out, err
	}
	if term != nil {
		out.Expected, out.ExpectedRange = term.Goal, term.Range
	}
	return out, nil
}
