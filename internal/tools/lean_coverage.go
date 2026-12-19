package tools

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
)

// leanUnindexed lists the Lean files that mention one of symbols but whose
// uses of it the server cannot know: they are neither open nor covered by an
// up-to-date build. With no symbols it lists every file never built.
//
// Lean answers references, callers and rename from the open files plus the
// .ilean files "lake build" writes, and says nothing about the rest, so in a
// project that is not built a rename silently leaves every caller behind.
//
// A file changed since its build counts only if the index lacks the name.
// Timestamps alone do not settle it: Lake compares content, so a file that was
// merely touched (a fresh checkout) keeps its old index after a build.
func leanUnindexed(client *lsp.LSPClient, symbols ...string) []string {
	if !client.IsLean() {
		return nil
	}
	root := client.RootDir()
	var word *regexp.Regexp
	if len(symbols) > 0 {
		if word = wholeWord(symbols...); word == nil {
			return nil
		}
	}
	opened := openedDocumentPaths(client)
	libDir := lsp.LeanBuildLibDir(root)
	return sourceFilesMentioning(root, ".lean", word, func(path string) bool {
		if filepath.Base(path) == "lakefile.lean" || opened[canonicalizeIndexCoveragePath(path)] {
			return true
		}
		index := leanIndexFile(libDir, root, path)
		if index == "" {
			return false
		}
		if word == nil || !newerThan(path, index) {
			return true
		}
		b, err := os.ReadFile(index)
		return err == nil && word.Match(b)
	})
}

// leanIndexFile returns the .ilean file for source, or "". A library may keep
// its sources below the root (srcDir = "src"), which the build output leaves
// out, so leading directories are dropped until a file matches.
func leanIndexFile(libDir, root, source string) string {
	rel, err := filepath.Rel(root, source)
	if libDir == "" || err != nil {
		return ""
	}
	rel = strings.TrimSuffix(rel, ".lean") + ".ilean"
	for {
		if p := filepath.Join(libDir, rel); fileExists(p) {
			return p
		}
		_, rest, ok := strings.Cut(rel, string(filepath.Separator))
		if !ok {
			return ""
		}
		rel = rest
	}
}

func fileExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

func newerThan(a, b string) bool {
	ai, aErr := os.Stat(a)
	bi, bErr := os.Stat(b)
	return aErr == nil && bErr == nil && ai.ModTime().After(bi.ModTime())
}

// leanUnindexedNote words the result of leanUnindexed, or returns "".
func leanUnindexedNote(client *lsp.LSPClient, symbols ...string) string {
	files := leanUnindexed(client, symbols...)
	if len(files) == 0 {
		return ""
	}
	what := "have not been built"
	if len(symbols) == 1 {
		what = "mention " + lastNamePart(symbols[0]) + " but have no up-to-date build output"
	} else if len(symbols) > 1 {
		what = "mention these symbols but have no up-to-date build output"
	}
	return fmt.Sprintf("%d Lean file(s) %s, which is where Lean finds uses in files that are not open. Uses in these are missing: %s. Run `lake build` (run_build) and retry",
		len(files), what, shortList(files))
}
