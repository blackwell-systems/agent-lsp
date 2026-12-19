package lsp

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseLeanImports(t *testing.T) {
	src := "module\n\npublic import Mathlib.Data.Nat\nimport all Foo.Bar\r\nmeta import Baz\nimport Qux -- why\ndef important := 1\n"
	want := []string{"Mathlib.Data.Nat", "Foo.Bar", "Baz", "Qux"}
	if got := parseLeanImports([]byte(src)); !reflect.DeepEqual(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestLeanImportsOutdated(t *testing.T) {
	root := t.TempDir()
	opened := time.Now()
	old := opened.Add(-time.Hour)
	write := func(name, content string, mod time.Time) string {
		p := filepath.Join(root, "src", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, mod, mod); err != nil {
			t.Fatal(err)
		}
		return p
	}
	base := write("Lib/Base.lean", "import Init\nimport Lib.Mid\n", old) // a cycle must end
	write("Lib/Mid.lean", "import Lib.Base\n", old)
	main := write("Main.lean", "import Lib.Mid\n", opened.Add(time.Hour)) // the file itself does not count

	c := NewLSPClient("lake", nil)
	c.rootDir = root
	meta := docMeta{filePath: main, openedAt: opened}
	uri := PathToFileURI(main)
	later := opened.Add(time.Minute)
	if err := os.Chtimes(base, later, later); err != nil {
		t.Fatal(err)
	}
	if c.leanImportsOutdated(uri, meta) {
		t.Error("applied to a server that is not Lean")
	}
	c.SetServerInfoForTest(leanServerName, "")
	if !c.leanImportsOutdated(uri, meta) {
		t.Error("a changed indirect import was missed")
	}
	meta.openedAt = later.Add(time.Minute)
	if c.leanImportsOutdated(uri, meta) {
		t.Error("outdated although opened after the change")
	}

	note := c.LeanImportersNote([]string{PathToFileURI(base)})
	if !strings.Contains(note, "1 file(s) import it") || !strings.Contains(note, "Mid.lean") {
		t.Errorf("note: %q", note)
	}
	if note := c.LeanImportersNote([]string{uri}); note != "" {
		t.Errorf("nothing imports Main: %q", note)
	}
}

func TestHasLeanProject(t *testing.T) {
	c := NewLSPClient("lake", nil)
	c.rootDir = t.TempDir()
	if c.hasLeanProject() {
		t.Error("an empty directory counts as a Lean project")
	}
	c.openDocs["file:///x/a.lean"] = docMeta{}
	if !c.hasLeanProject() {
		t.Error("an open Lean file does not count")
	}
	delete(c.openDocs, "file:///x/a.lean")
	if err := os.WriteFile(filepath.Join(c.rootDir, "lakefile.toml"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if !c.hasLeanProject() {
		t.Error("a lakefile does not count")
	}
}
