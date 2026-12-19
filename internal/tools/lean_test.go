package tools

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

func TestParseLeanBuildErrors(t *testing.T) {
	out := `✖ [4/17] Building Fixture.Person (1.4s)
trace: .> LEAN_PATH=/x lean /x/Fixture/Person.lean
warning: Fixture/Person.lean:3:0: declaration uses 'sorry'
error: Fixture/Person.lean:9:18: Type mismatch
  "x"
has type
  String
error: Fixture/Person.lean:12:2: unsolved goals

p : Person
⊢ p.birthday.age = p.age + 1
Some required targets logged failures:
- Fixture.Person
error: build failed
`
	want := []BuildError{
		{File: "Fixture/Person.lean", Line: 9, Column: 19, Message: "Type mismatch\n  \"x\"\nhas type\n  String"},
		{File: "Fixture/Person.lean", Line: 12, Column: 3, Message: "unsolved goals\n\np : Person\n⊢ p.birthday.age = p.age + 1"},
	}
	if got := parseBuildErrors("lean4", []byte(out)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %#v\nwant %#v", got, want)
	}
}

func TestLeanUnindexed(t *testing.T) {
	root, _ := filepath.EvalSymlinks(t.TempDir())
	old, recent := time.Now().Add(-time.Hour), time.Now()
	write := func(name, content string, mod time.Time) {
		p := filepath.Join(root, name)
		writeLean(t, p, content)
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	lib := ".lake/build/lib/lean/"
	write("lakefile.lean", "-- greet", recent)
	write("src/Built.lean", "def a := greet", old) // below a srcDir
	write(lib+"Built.ilean", `{"greet":1}`, recent)
	write("Touched.lean", "def b := greet", recent)
	write(lib+"Touched.ilean", `{"greet":1}`, old)
	write("Edited.lean", "def c := greet", recent)
	write(lib+"Edited.ilean", `{"other":1}`, old)
	write("Never.lean", "def d := greet", old)
	write("Unrelated.lean", "def e := greeting", old)

	client := lsp.NewLSPClient("lake", nil)
	client.SetRootDirForTest(root)
	if got := leanUnindexed(client, "greet"); got != nil {
		t.Errorf("a server that is not Lean: %v", got)
	}
	client.SetServerInfoForTest("Lean 4 Server", "0.3.0")
	names := func(files []string) (out []string) {
		for _, f := range files {
			out = append(out, filepath.Base(f))
		}
		return out
	}
	if got, want := names(leanUnindexed(client, "Ns.greet")), []string{"Edited.lean", "Never.lean"}; !reflect.DeepEqual(got, want) {
		t.Errorf("files mentioning greet: %v, want %v", got, want)
	}
	if got, want := names(leanUnindexed(client)), []string{"Never.lean", "Unrelated.lean"}; !reflect.DeepEqual(got, want) {
		t.Errorf("files never built: %v, want %v", got, want)
	}
}

func TestNameColumn_PrefersAWholeWord(t *testing.T) {
	for _, c := range []struct {
		line, name string
		want       int
	}{
		{"def f (x : Nat) := x", "f", 4},
		{"func (h *Hub) c() {", "c", 14},
		{"theorem Person.birthday_age", "birthday_age", 15},
		{"def foobar", "oob", 5}, // no whole word: first occurrence
		{"def x", "y", -1},
	} {
		if got := nameColumn(c.line, c.name); got != c.want {
			t.Errorf("nameColumn(%q, %q) = %d, want %d", c.line, c.name, got, c.want)
		}
	}
}

func TestFormatLeanGoals(t *testing.T) {
	at := func(from, to int) types.Range {
		return types.Range{Start: types.Position{Character: from}, End: types.Position{Character: to}}
	}
	// 𝓝 is two UTF-16 units, which is how Lean counts columns.
	source := "def 𝓝 : Nat := _ + x"
	for _, c := range []struct {
		name string
		g    lsp.LeanGoals
		want string // "" means nothing is shown
	}{
		{"no goal and no term", lsp.LeanGoals{}, ""},
		{"one", lsp.LeanGoals{InProof: true, Goals: []string{"⊢ p"}}, "1 goal to prove:**\n```lean\n⊢ p\n```"},
		{"two", lsp.LeanGoals{InProof: true, Goals: []string{"⊢ p", "⊢ q"}}, "2 goals to prove"},
		{"closed", lsp.LeanGoals{InProof: true}, "does not mean the theorem is proved"},
		{"hole", lsp.LeanGoals{Expected: "⊢ Nat", ExpectedRange: at(16, 17)}, "Expected here:**\n```lean\n⊢ Nat"},
		{"finished term", lsp.LeanGoals{Expected: "⊢ Nat", ExpectedRange: at(20, 21)}, ""},
		{"range outside the text", lsp.LeanGoals{Expected: "⊢ Nat", ExpectedRange: at(90, 91)}, ""},
	} {
		got := formatLeanGoals(c.g, source)
		if c.want == "" && got != "" || !strings.Contains(got, c.want) {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
}
