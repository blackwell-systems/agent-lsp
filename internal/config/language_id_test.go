package config_test

import (
	"testing"

	"github.com/blackwell-systems/agent-lsp/internal/config"
	"github.com/blackwell-systems/agent-lsp/internal/lsp"
)

// Every source-code extension the built-in tables route to a server must be
// opened with that server's language. lsp.LanguageIDFromPath is a separate
// table, and an extension missing from it is sent to the right server as
// "plaintext": .mjs files came back with no symbols, and sourcekit-lsp
// answered "No language service" for every .swift file.
func TestBuiltinExtensionsHaveALanguageID(t *testing.T) {
	// Data formats stay "plaintext". Their servers go by the file name, and
	// detect_changes analyzes every file whose language is known as source.
	dataFormats := map[string]bool{"json": true, "yaml": true, "dockerfile": true, "css": true, "html": true}

	for lang, exts := range config.BuiltinExtensionsForTest() {
		for _, ext := range exts {
			want := lang
			if dataFormats[lang] {
				want = "plaintext"
			}
			if got := lsp.LanguageIDFromPath("file." + ext); got != want {
				t.Errorf("LanguageIDFromPath(%q) = %q, want %q: .%s files are routed to the %s server", "file."+ext, got, want, ext, lang)
			}
		}
	}
}
