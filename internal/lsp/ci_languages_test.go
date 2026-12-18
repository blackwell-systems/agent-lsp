package lsp

import (
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/config"
)

// Every language CI verifies must work without a language_id argument: CI
// passes one on every call, so it could not show that Elixir, Clojure, Nix and
// others were opened as "plaintext", nor that "elixir:elixir-ls" beside
// another server was routed only files named *.elixir.
func TestCILanguages_OpenAndRouteWithoutALanguageID(t *testing.T) {
	src, err := os.ReadFile("../../test/lang_configs_test.go")
	if err != nil {
		t.Fatal(err)
	}
	// The fields of one entry are on consecutive tab-indented lines.
	entry := regexp.MustCompile(`(?m)^\t\t\tname: +"([^"]+)",\n\t\t\tid: +"([^"]+)",\n(?:\t\t\t.*\n)*?\t\t\tfile: +filepath\.Join\(.*"([^"]+)"\),`)
	entries := entry.FindAllStringSubmatch(string(src), -1)
	if len(entries) < 30 {
		t.Fatalf("found %d language entries; has the file's layout changed?", len(entries))
	}
	for _, e := range entries {
		name, id, file := e[1], e[2], e[3]
		if filepath.Ext(file) == "" {
			continue // Dockerfile: routed and recognized by name
		}
		if name == "C++" {
			id = "c" // its fixture is a .h, which is the C entry's
		}
		if got := documentLanguageID(file, ""); got != id {
			t.Errorf("%s: %s is opened as %q without a language_id, want %q", name, file, got, id)
		}

		parsed, err := config.ParseArgs([]string{"other:other-ls", id + ":some-ls"})
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		m := NewMultiServerManager(parsed.Config.Servers)
		if !m.ServesFile(file) {
			t.Errorf("%s: %q on the command line does not route %s to its server", name, id+":some-ls", file)
		}
	}
}

func TestDocumentLanguageID_FormatsAndVariants(t *testing.T) {
	for file, want := range map[string]string{
		"a.scss": "scss", "a.less": "less", "a.css": "css", "a.htm": "html",
		"a.jsonc": "jsonc", "a.yml": "yaml", "a.tfvars": "terraform-vars",
		"a.tf": "terraform", "a.pyi": "python", "a.tsx": "typescriptreact",
		"a.unknown": "plaintext",
	} {
		if got := documentLanguageID(file, ""); got != want {
			t.Errorf("%s: %q, want %q", file, got, want)
		}
	}
	if got := documentLanguageID("a.scss", "css"); got != "css" {
		t.Errorf("an explicit language_id must be kept, got %q", got)
	}
}
