package lsp

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/types"
)

func TestIsHaskell(t *testing.T) {
	if !NewLSPClient("/x/haskell-language-server-9.14.1", nil).IsHaskell() {
		t.Error("not recognized by its binary")
	}
	daemon := NewLSPClient("", nil)
	if daemon.IsHaskell() {
		t.Error("recognized without any sign of it")
	}
	daemon.SetCapabilityForTest("executeCommandProvider", map[string]any{"commands": []any{"42:ghcide-type-lenses:typesignature.add"}})
	if !daemon.IsHaskell() {
		t.Error("not recognized by its commands")
	}
}

func TestDropHaskellDeclarations(t *testing.T) {
	dir := t.TempDir()
	write := func(name, text string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
		return PathToFileURI(p)
	}
	a := write("A.hs", "module A (f) where\nf :: Int -> Int\nf 0 = 0\nf n = f (n - 1)\nclass C a where\n  op :: a -> a\ninstance C Int where\n  op = f\ndata T = T\n  { name :: Int }\n")
	b := write("B.hs", "f\n")
	loc := func(uri string, line, from, to int) types.Location {
		return types.Location{URI: uri, Range: types.Range{Start: types.Position{Line: line, Character: from}, End: types.Position{Line: line, Character: to}}}
	}
	for _, c := range []struct {
		name       string
		def        types.Location
		refs, want []types.Location
	}{
		{"function", loc(a, 2, 0, 1),
			[]types.Location{loc(a, 0, 10, 11), loc(a, 1, 0, 1), loc(a, 2, 0, 1), loc(a, 3, 0, 1), loc(a, 3, 6, 7), loc(a, 7, 7, 8), loc(b, 0, 0, 1)},
			[]types.Location{loc(a, 0, 10, 11), loc(a, 3, 6, 7), loc(a, 7, 7, 8), loc(b, 0, 0, 1)}},
		{"class method keeps its instances", loc(a, 5, 2, 4),
			[]types.Location{loc(a, 5, 2, 4), loc(a, 7, 2, 4)}, []types.Location{loc(a, 7, 2, 4)}},
		{"type, with derived uses at its fields", loc(a, 8, 0, 10),
			[]types.Location{loc(a, 8, 5, 6), loc(a, 9, 4, 8)}, []types.Location{}},
	} {
		if got := dropHaskellDeclarations(c.refs, []types.Location{c.def}); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: %v\nwant %v", c.name, got, c.want)
		}
	}
}

func TestUnwrapHaskellModule(t *testing.T) {
	syms := []types.DocumentSymbol{{Name: "A", Kind: 1, Children: []types.DocumentSymbol{
		{Name: "imports", Kind: 2, Children: []types.DocumentSymbol{{Name: "import B", Kind: 2}}},
		{Name: "f", Kind: 12},
		{Name: "T", Kind: 23, Children: []types.DocumentSymbol{{Name: "name", Kind: 8}}},
	}}}
	got := unwrapHaskellModule(syms)
	if len(got) != 2 || got[0].Name != "f" || got[1].Name != "T" || len(got[1].Children) != 1 {
		t.Errorf("got %+v", got)
	}
}

func TestIncludeHaskellSignatures(t *testing.T) {
	lines := []string{"f ::", "  Int ->", "  Int", "f 0 = 0", "", "bare x = x", "fg :: Int", "f2 = 1", "data T = T"}
	sym := func(name string, line int) types.DocumentSymbol {
		return types.DocumentSymbol{Name: name, Range: types.Range{Start: types.Position{Line: line}}}
	}
	syms := []types.DocumentSymbol{sym("f", 3), sym("bare", 5), sym("f2", 7), sym("T", 8)}
	includeHaskellSignatures(syms, lines)
	for i, want := range []int{0, 5, 7, 8} {
		if got := syms[i].Range.Start.Line; got != want {
			t.Errorf("%s starts at line %d, want %d", syms[i].Name, got, want)
		}
	}
}
