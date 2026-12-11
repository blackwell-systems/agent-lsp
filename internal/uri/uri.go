package uri

import (
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// URIToPath converts a file:// URI to a local filesystem path,
// correctly decoding percent-encoded characters per RFC 3986.
//
// Windows handling — RFC 8089 says a Windows file URI looks like
// `file:///C:/foo/bar` (note the `///` and the drive letter UNDER the
// path). Go's url.URL parses this with `u.Path == "/C:/foo/bar"` — the
// drive letter sits under a leading slash that is *not* part of the
// path on disk. Returning u.Path verbatim produces invalid Windows
// paths that fail os.Stat and break every downstream string-compare
// against canonical paths (e.g. find_references aggregating callers
// across the workspace silently dropped any caller whose URI came
// back in this form).
//
// We also accept and recover the agent-lsp 0.11.2 malformed form
// `file://X:\foo\bar` that pyright sometimes emits on Windows — there
// the drive ends up under u.Host and the backslash-separated path
// under u.Path; we re-stitch them.
//
// Canonical implementation shared by internal/lsp and internal/session.
func URIToPath(uri string) string {
	u, err := url.Parse(uri)
	if err != nil {
		// Fallback: strip the scheme prefix manually.
		if strings.HasPrefix(uri, "file://") {
			return uri[len("file://"):]
		}
		return uri
	}
	if u.Path == "" && u.Host == "" {
		// Edge case: well-formed URI with no path component (e.g.
		// bare "file://"). Fall back to prefix-stripping to match the
		// historical contract (the pre-patch implementation returned
		// "" for this case).
		if strings.HasPrefix(uri, "file://") {
			return uri[len("file://"):]
		}
		return uri
	}
	return PathFromURL(u)
}

// PathFromURL returns the filesystem path a parsed file-style URI names
// (file://, and agent-lsp's lsp-hover:// and similar resource URIs). A
// Windows drive path comes back in native form, `C:\foo\bar`, with the
// drive letter upper-cased as filepath.Abs returns it. Language servers send
// `file:///c:/foo/bar`, and a path left as `c:/foo/bar` matched no path
// built with filepath, so rename's coverage check reported files it had
// renamed as missed.
func PathFromURL(u *url.URL) string {
	p := u.Path

	// Recover from the agent-lsp 0.11.2 malformed Windows URI form
	// where the drive letter landed under the authority (Host) field.
	// url.Parse("file://S:\\foo\\bar") yields u.Host="S:" and
	// u.Path="\\foo\\bar". Re-stitch into "S:\\foo\\bar".
	if u.Host != "" && len(u.Host) == 2 && u.Host[1] == ':' && isASCIILetter(u.Host[0]) {
		// Trim a trailing slash that pyright sometimes appends.
		p = strings.TrimSuffix(p, "/")
		return nativeDrivePath(u.Host + p)
	}

	// Canonical RFC 8089 Windows form: u.Path == "/X:/foo/bar".
	// Strip the leading slash so the drive letter sits at the path
	// root, where Windows expects it.
	if len(p) >= 3 && p[0] == '/' && p[2] == ':' && isASCIILetter(p[1]) {
		return nativeDrivePath(p[1:])
	}
	return p
}

// nativeDrivePath upper-cases the drive letter of a Windows path and uses
// the platform separator (a no-op off Windows, where separators stay as
// they are).
func nativeDrivePath(p string) string {
	return strings.ToUpper(p[:1]) + filepath.FromSlash(p[1:])
}

func isASCIILetter(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

// ValidatePath resolves path to a clean absolute path and, when rootDir is
// non-empty, verifies the result is within the workspace root. This prevents
// path traversal attacks (e.g. "../../etc/passwd" or an absolute path outside
// the workspace) from reaching a filesystem read or write.
//
// Symlinks are resolved before the boundary check so an in-workspace symlink
// cannot be used to point at an out-of-workspace target. EvalSymlinks errors
// on paths that don't exist yet (e.g. a file being created); in that case the
// lexical path is used so validation still works for not-yet-created files.
//
// Canonical implementation shared by internal/tools and internal/lsp — every
// site that turns a tool-supplied file_path or workspace-edit URI into an
// os.ReadFile/os.WriteFile/os.Rename/os.Remove call must go through this.
func ValidatePath(path, rootDir string) (string, error) {
	if path == "" {
		return "", errors.New("file_path is required")
	}
	clean, err := filepath.Abs(filepath.Clean(path))
	if err != nil {
		return "", fmt.Errorf("invalid file path: %w", err)
	}
	// Resolve symlinks before the boundary check. EvalSymlinks fails when the
	// leaf does not exist yet (a file being created); resolving only the full
	// path and otherwise falling back to the lexical path would let a create or
	// rename escape the root through a symlinked PARENT directory (e.g. a
	// malicious repo shipping "<root>/link -> /etc" and creating
	// "<root>/link/newfile"). resolveExistingAncestor closes that: it resolves
	// the deepest existing ancestor's symlinks and re-appends the not-yet-existing
	// tail, so a symlinked parent is followed to its real target.
	clean = resolveExistingAncestor(clean)
	if rootDir != "" {
		absRoot, _ := filepath.Abs(rootDir)
		if resolvedRoot, evalErr := filepath.EvalSymlinks(absRoot); evalErr == nil {
			absRoot = resolvedRoot
		}
		if clean != absRoot && !strings.HasPrefix(clean, absRoot+string(filepath.Separator)) {
			return "", fmt.Errorf("file path %q is outside workspace root %q", clean, absRoot)
		}
	}
	return clean, nil
}

// resolveExistingAncestor returns path with symlinks resolved. If path itself
// does not exist yet (e.g. a file about to be created), it resolves the deepest
// existing ancestor directory and re-joins the remaining, not-yet-existing
// components — so a symlinked parent directory is followed to its real target
// and cannot be used to escape a workspace-root boundary check. Falls back to
// the lexical path only if nothing along the chain resolves.
func resolveExistingAncestor(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	rest := ""
	dir := path
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached the filesystem root without resolving anything.
			return path
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		dir = parent
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, rest)
		}
	}
}

// utf16Length returns the number of UTF-16 code units needed to encode s.
// Runes above U+FFFF (astral plane: CJK extension, emoji, …) take two
// UTF-16 code units (a surrogate pair); everything else takes one.
func utf16Length(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xFFFF {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// utf16ToByteOffset converts a UTF-16 code-unit offset (the LSP position
// encoding) into a byte offset within the UTF-8 string s, clamped to the
// boundaries of s. Offsets that land in the middle of a surrogate pair are
// resolved to the start of that rune, matching the behaviour of spec-
// compliant servers, which never emit such positions for whole-run edits.
// Invalid UTF-8 bytes are treated as one unit/one byte each so that
// non-UTF-8 file content cannot panic or misalign the walk.
func utf16ToByteOffset(s string, units int) int {
	if units <= 0 {
		return 0
	}
	acc := 0
	off := 0
	for off < len(s) {
		r, size := utf8.DecodeRuneInString(s[off:])
		w := 1
		if r > 0xFFFF {
			w = 2
		}
		if acc+w > units {
			return off
		}
		acc += w
		off += size
		if acc == units {
			return off
		}
	}
	return len(s)
}

// ApplyRangeEdit applies a single range edit to content in-memory and
// returns the new content string. Canonical implementation shared by
// internal/lsp and internal/session (L5 deduplication).
//
// Range positions follow the LSP spec: `character` is a UTF-16 code-unit
// offset, not a byte offset. Both offsets are converted to byte offsets
// per line before slicing — treating UTF-16 units as byte indexes silently
// corrupts every line containing multi-byte characters (BOM, accented
// Latin, CJK, emoji) before the edit point.
func ApplyRangeEdit(content string, rng types.Range, newText string) string {
	lines := strings.Split(content, "\n")

	startLine := rng.Start.Line
	startChar := rng.Start.Character
	endLine := rng.End.Line
	endChar := rng.End.Character

	if startLine >= len(lines) {
		startLine = len(lines) - 1
	}
	if endLine >= len(lines) {
		endLine = len(lines) - 1
	}

	before := ""
	if startLine >= 0 && startLine < len(lines) {
		l := lines[startLine]
		before = l[:utf16ToByteOffset(l, startChar)]
	}

	after := ""
	if endLine >= 0 && endLine < len(lines) {
		l := lines[endLine]
		after = l[utf16ToByteOffset(l, endChar):]
	}

	newLines := strings.Split(newText, "\n")
	newLines[0] = before + newLines[0]
	newLines[len(newLines)-1] += after

	result := make([]string, 0, len(lines)-(endLine-startLine)+len(newLines))
	result = append(result, lines[:startLine]...)
	result = append(result, newLines...)
	result = append(result, lines[endLine+1:]...)

	return strings.Join(result, "\n")
}

// RangeText returns the exact text in content covered by an LSP range.
// Character offsets are UTF-16 code units, as in ApplyRangeEdit. Lines past
// the end of content are clamped, so a range that runs past EOF reads to EOF.
func RangeText(content string, rng types.Range) string {
	lines := strings.Split(content, "\n")
	startLine := rng.Start.Line
	endLine := rng.End.Line
	if startLine >= len(lines) {
		startLine = len(lines) - 1
	}
	if endLine >= len(lines) {
		endLine = len(lines) - 1
	}
	if startLine < 0 || endLine < 0 || endLine < startLine {
		return ""
	}
	if startLine == endLine {
		l := lines[startLine]
		start := utf16ToByteOffset(l, rng.Start.Character)
		end := utf16ToByteOffset(l, rng.End.Character)
		if end < start {
			return ""
		}
		return l[start:end]
	}
	var sb strings.Builder
	first := lines[startLine]
	sb.WriteString(first[utf16ToByteOffset(first, rng.Start.Character):])
	for i := startLine + 1; i < endLine; i++ {
		sb.WriteByte('\n')
		sb.WriteString(lines[i])
	}
	sb.WriteByte('\n')
	last := lines[endLine]
	sb.WriteString(last[:utf16ToByteOffset(last, rng.End.Character)])
	return sb.String()
}
