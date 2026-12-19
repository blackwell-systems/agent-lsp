package config

import (
	"fmt"
	"os/exec"
	"sort"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
)

// ServerSpec describes a language server's binary name and default args.
type ServerSpec struct {
	Binary     string   // e.g. "gopls", "typescript-language-server"
	Args       []string // e.g. ["--stdio"] or nil for no args
	Extensions []string // e.g. ["go"] or ["ts", "tsx"]
	// Fallback is tried when Binary is not on PATH: a second server for the
	// same language, used only when the preferred one is absent.
	Fallback *ServerSpec
}

// knownServers maps language ID to server specification.
// Ordered by popularity (Go, TypeScript, Python first).
var knownServers = map[string]ServerSpec{
	"go":         {Binary: "gopls", Args: nil, Extensions: []string{"go"}},
	"typescript": {Binary: "typescript-language-server", Args: []string{"--stdio"}, Extensions: []string{"ts", "tsx", "mts", "cts"}},
	"javascript": {Binary: "typescript-language-server", Args: []string{"--stdio"}, Extensions: []string{"js", "jsx", "mjs", "cjs"}},
	// Python: Pyright, with Astral's ty as the fallback when Pyright is absent.
	"python": {Binary: "pyright-langserver", Args: []string{"--stdio"}, Extensions: []string{"py", "pyw", "pyi"},
		Fallback: &ServerSpec{Binary: "ty", Args: []string{"server"}, Extensions: []string{"py", "pyw", "pyi"}}},
	"rust":       {Binary: "rust-analyzer", Args: nil, Extensions: []string{"rs"}},
	"c":          {Binary: "clangd", Args: nil, Extensions: []string{"c", "h"}},
	"cpp":        {Binary: "clangd", Args: nil, Extensions: []string{"cpp", "cc", "cxx", "c++", "hpp", "hxx"}},
	"ruby":       {Binary: "solargraph", Args: []string{"stdio"}, Extensions: []string{"rb", "rake", "gemspec"}},
	"yaml":       {Binary: "yaml-language-server", Args: []string{"--stdio"}, Extensions: []string{"yaml", "yml"}},
	"json":       {Binary: "vscode-json-language-server", Args: []string{"--stdio"}, Extensions: []string{"json"}},
	"dockerfile": {Binary: "docker-langserver", Args: []string{"--stdio"}, Extensions: []string{"dockerfile"}},
	"csharp":     {Binary: "csharp-ls", Args: nil, Extensions: []string{"cs", "csx"}},
	// F# via FsAutoComplete (dotnet tool install -g fsautocomplete); agent-lsp
	// sends it AutomaticWorkspaceInit so it loads the projects itself.
	"fsharp": {Binary: "fsautocomplete", Args: nil, Extensions: []string{"fs", "fsi", "fsx"}},
	// Lean 4: Lake starts the server with the project's own toolchain and
	// dependencies.
	"lean4": {Binary: "lake", Args: []string{"serve"}, Extensions: []string{"lean"}},
	// Haskell: the wrapper starts the server built for the project's GHC.
	"haskell": {Binary: "haskell-language-server-wrapper", Args: []string{"--lsp"}, Extensions: []string{"hs", "lhs"}},
	"java":    {Binary: "jdtls", Args: nil, Extensions: []string{"java"}},
	"kotlin":  {Binary: "kotlin-language-server", Args: nil, Extensions: []string{"kt", "kts"}},
	"php":     {Binary: "intelephense", Args: []string{"--stdio"}, Extensions: []string{"php", "phtml"}},
	// MQL4/MQL5 via mql-language-server. LanguageID "mql" is intentionally not
	// "mql4"/"mql5": the server treats an unrecognized languageId as unknown and
	// resolves the dialect per file (extension, includer edges, content sniffing),
	// so one entry covers .mq4/.mq5/.mqh without misrouting .mqh headers.
	"mql": {Binary: "mql-lsp-server", Args: nil, Extensions: []string{"mq4", "mq5", "mqh"}},
	// SQL: Supabase's Postgres Language Server (Postgres's own parser, type
	// checking against the database when one is configured) is preferred;
	// sqls is the fallback for other databases.
	"sql": {Binary: "postgres-language-server", Args: []string{"lsp-proxy"}, Extensions: []string{"sql"},
		Fallback: &ServerSpec{Binary: "sqls", Args: nil, Extensions: []string{"sql"}}},
	"lisp": {Binary: "cl-lsp", Args: nil, Extensions: []string{"lisp", "cl", "asd"}},
}

// AutodetectServers scans PATH for known language server binaries
// and returns a Config struct with all discovered servers.
// Logs INFO for each found server and WARN for each missing server.
func AutodetectServers() (*Config, error) {
	var servers []ServerEntry

	// Extract and sort keys for deterministic iteration
	languages := make([]string, 0, len(knownServers))
	for lang := range knownServers {
		languages = append(languages, lang)
	}
	sort.Strings(languages)

	// Scan PATH for each known language server
	for _, lang := range languages {
		spec := knownServers[lang]
		path, err := exec.LookPath(spec.Binary)
		for err != nil && spec.Fallback != nil {
			spec = *spec.Fallback
			path, err = exec.LookPath(spec.Binary)
		}
		if err != nil {
			// Server not found in PATH
			logging.Log(logging.LevelWarning, fmt.Sprintf("language server not found: %s (for %s)", knownServers[lang].Binary, lang))
			continue
		}

		// Build command array: [binary, arg1, arg2, ...]
		command := []string{path}
		if spec.Args != nil {
			command = append(command, spec.Args...)
		}

		// Create ServerEntry
		entry := ServerEntry{
			Extensions: spec.Extensions,
			Command:    command,
			LanguageID: lang,
		}
		servers = append(servers, entry)

		logging.Log(logging.LevelInfo, fmt.Sprintf("auto-detected %s: %s", lang, spec.Binary))
	}

	// Return empty config if no servers were found — MCP server will still
	// start and register all tools; language servers can be added later via
	// start_lsp or by restarting with explicit args.
	if len(servers) == 0 {
		logging.Log(logging.LevelWarning, "no language servers found in PATH — starting with no servers configured")
		return &Config{Servers: nil}, nil
	}

	return &Config{Servers: servers}, nil
}
