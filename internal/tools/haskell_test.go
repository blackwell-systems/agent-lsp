package tools

import (
	"path/filepath"
	"reflect"
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/types"
)

func TestParseGHCBuildErrors(t *testing.T) {
	out := `[2 of 2] Compiling Fixture.Greeter  ( src/Fixture/Greeter.hs, dist-newstyle/x.o )
src/Fixture/Greeter.hs:3:1: warning: [GHC-66111] [-Wunused-imports]
    The import of ‘Data.List’ is redundant

src/Fixture/Greeter.hs:21:29: error: [GHC-88464]
    Variable not in scope: peopl :: [Person]
    Suggested fix: Perhaps use ‘people’ (line 21)
   |
21 | greetAll people = map greet peopl
   |                             ^^^^^

app/Main.hs:(8,3)-(9,10): error: boom
Error: [Cabal-7125]
Failed to build fixture-0.1.0.0.
`
	want := []BuildError{
		{File: "src/Fixture/Greeter.hs", Line: 21, Column: 29, Message: "[GHC-88464]\nVariable not in scope: peopl :: [Person]\nSuggested fix: Perhaps use ‘people’ (line 21)"},
		{File: "app/Main.hs", Line: 8, Column: 3, Message: "boom"},
	}
	if got := parseBuildErrors("haskell", []byte(out)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

func TestHaskellHeaderEnd(t *testing.T) {
	for src, want := range map[string]int{
		"module A where\nx = 1 where\n":                      0,
		"-- | Doc\nmodule A\n  ( f\n  , g\n  ) where -- x\n": 4,
		"main = go\n  where\n    go = 1\n":                   -1,
	} {
		p := filepath.Join(t.TempDir(), "A.hs")
		writeLean(t, p, src)
		if got := haskellHeaderEnd(p); got != want {
			t.Errorf("%q: %d, want %d", src, got, want)
		}
	}
}

func TestHaskellBodyAndCommentStart(t *testing.T) {
	p := filepath.Join(t.TempDir(), "A.hs")
	writeLean(t, p, "module A where\n-- | Doc.\n-- More.\nf :: Int -> Int\nf 0 = 0\n\ndata T = T Int\n")
	at := func(line int) types.Position { return types.Position{Line: line} }
	f := &SymbolLocation{FilePath: p, Range: types.Range{Start: at(3)}, SelectionRange: types.Range{Start: at(4)}}
	typ := &SymbolLocation{FilePath: p, Range: types.Range{Start: at(6)}, SelectionRange: types.Range{Start: at(6)}}
	for _, c := range []struct {
		name, body string
		loc        *SymbolLocation
		want       int
		refused    bool
	}{
		{"f", "f n = n", f, 4, false},
		{"f", "f :: Int -> Int\nf n = n", f, 3, false},
		{"f", "n + 1", f, 0, true},
		{"T", "data T = U", typ, 6, false},
	} {
		got, reason := haskellBodyStart(c.name, c.body, c.loc)
		if (reason != "") != c.refused || !c.refused && got != at(c.want) {
			t.Errorf("%q: %v %q", c.body, got, reason)
		}
	}
	if got := haskellCommentStart(p, at(3)); got != at(1) {
		t.Errorf("comment starts at %v, want line 1", got)
	}
	if got := haskellCommentStart(p, at(6)); got != at(6) {
		t.Errorf("no comment above T, got %v", got)
	}
}

func TestIsTestFile_Haskell(t *testing.T) {
	root := t.TempDir()
	writeLean(t, filepath.Join(root, "pkg.cabal"), "")
	for file, want := range map[string]bool{"test/Main.hs": true, "tests/a/B.hs": true, "src/FooSpec.hs": true, "src/Test/Util.hs": false, "app/Main.hs": false} {
		p := filepath.Join(root, file)
		writeLean(t, p, "")
		if got := isTestFile(p); got != want {
			t.Errorf("%s: %v, want %v", file, got, want)
		}
	}
}
