// runner.go defines the types and dispatch table for the run_build and run_tests
// tools. The languageRunner struct maps a language ID to its build and test
// commands with template arguments. The runners map is the dispatch table
// consulted by RunBuild and RunTests in build.go.
//
// Types defined here (BuildResult, TestResult, TestFileResult) are the
// structured JSON responses returned to MCP clients. TestFailure.Location
// uses LSP-normalized locations so failure sites can be navigated with
// go_to_definition or find_references.
package tools

import (
	"sync"

	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// BuildError is a single compilation error or diagnostic returned by run_build.
type BuildError struct {
	File    string `json:"file"`
	Line    int    `json:"line"`
	Column  int    `json:"column"`
	Message string `json:"message"`
}

// BuildResult is the structured output of run_build.
type BuildResult struct {
	Success bool         `json:"success"`
	Errors  []BuildError `json:"errors"`
	Raw     string       `json:"raw"`
}

// TestFailure is a single test failure entry returned by run_tests.
// Location is an LSP-normalized location (file URI + range) for interop
// with go_to_definition, find_references, and other LSP tools.
type TestFailure struct {
	File     string          `json:"file"`
	Line     int             `json:"line"`
	TestName string          `json:"test_name"`
	Message  string          `json:"message"`
	Location *types.Location `json:"location,omitempty"`
}

// TestResult is the structured output of run_tests.
type TestResult struct {
	Passed   bool          `json:"passed"`
	Failures []TestFailure `json:"failures"`
	Raw      string        `json:"raw"`
}

// TestFileResult is the structured output of get_tests_for_file.
type TestFileResult struct {
	SourceFile string   `json:"source_file"`
	TestFiles  []string `json:"test_files"`
	// Unsupported is set when there is no test-file lookup for the
	// language: the empty TestFiles means not searched.
	Unsupported bool `json:"unsupported,omitempty"`
}

// languageRunner maps a language ID to its build and test commands.
type languageRunner struct {
	buildCmd  string
	buildArgs []string // template args; "{path}" is replaced at runtime
	testCmd   string
	testArgs  []string // template args; "{path}" is replaced at runtime
	// buildConfigured and testConfigured mark a command that came from the
	// server config (build_command / test_command). Such a command receives
	// only the path the caller gave, never a built-in default such as "./...".
	buildConfigured bool
	testConfigured  bool
}

// runners is the dispatch table for language-specific build and test commands.
var runners = map[string]languageRunner{
	"go": {
		buildCmd:  "go",
		buildArgs: []string{"build", "{path}"},
		testCmd:   "go",
		testArgs:  []string{"test", "-json", "{path}"},
	},
	"typescript": {
		buildCmd:  "tsc",
		buildArgs: []string{"--noEmit"},
		testCmd:   "npm",
		testArgs:  []string{"test"},
	},
	"javascript": {
		buildCmd:  "eslint",
		buildArgs: []string{"."},
		testCmd:   "npm",
		testArgs:  []string{"test"},
	},
	"python": {
		buildCmd:  "mypy",
		buildArgs: []string{"{path}"},
		testCmd:   "pytest",
		testArgs:  []string{"--tb=json", "-q", "{path}"},
	},
	"rust": {
		buildCmd:  "cargo",
		buildArgs: []string{"build"},
		testCmd:   "cargo",
		testArgs:  []string{"test", "--message-format=json"},
	},
	"csharp": {
		buildCmd:  "dotnet",
		buildArgs: []string{"build"},
		testCmd:   "dotnet",
		testArgs:  []string{"test", "--logger", "console;verbosity=detailed"},
	},
	"fsharp": {
		buildCmd:  "dotnet",
		buildArgs: []string{"build"},
		testCmd:   "dotnet",
		testArgs:  []string{"test", "--logger", "console;verbosity=detailed"},
	},
	"haskell": {
		buildCmd:  "cabal",
		buildArgs: []string{"build", "all"},
		testCmd:   "cabal",
		testArgs:  []string{"test", "all"},
	},
	"lean4": {
		buildCmd:  "lake",
		buildArgs: []string{"build"},
		testCmd:   "lake",
		testArgs:  []string{"test"},
	},
	"swift": {
		buildCmd:  "swift",
		buildArgs: []string{"build"},
		testCmd:   "swift",
		testArgs:  []string{"test"},
	},
	"zig": {
		buildCmd:  "zig",
		buildArgs: []string{"build"},
		testCmd:   "zig",
		testArgs:  []string{"build", "test"},
	},
	"kotlin": {
		buildCmd:  "gradle",
		buildArgs: []string{"build", "--quiet"},
		testCmd:   "gradle",
		testArgs:  []string{"test", "--quiet"},
	},
}

// runnerOverrides holds the build and test commands a server config gives for
// a language (build_command / test_command), which replace the built-in ones.
var (
	runnerOverridesMu sync.RWMutex
	runnerOverrides   = map[string]languageRunner{}
)

// SetRunCommands replaces the run_build and/or run_tests command for
// languageID. Each command is [binary, arg1, ...] with an optional "{path}"
// argument; an empty command keeps that half of the built-in runner (or leaves
// it unset for a language with none).
func SetRunCommands(languageID string, build, test []string) {
	if languageID == "" || (len(build) == 0 && len(test) == 0) {
		return
	}
	runnerOverridesMu.Lock()
	defer runnerOverridesMu.Unlock()
	r := runners[languageID]
	if o, ok := runnerOverrides[languageID]; ok {
		r = o
	}
	if len(build) > 0 {
		r.buildCmd, r.buildArgs = build[0], append([]string(nil), build[1:]...)
		r.buildConfigured = true
	}
	if len(test) > 0 {
		r.testCmd, r.testArgs = test[0], append([]string(nil), test[1:]...)
		r.testConfigured = true
	}
	runnerOverrides[languageID] = r
}

// runnerFor returns the build and test commands for lang: a configured
// override, else the built-in runner.
func runnerFor(lang string) (languageRunner, bool) {
	runnerOverridesMu.RLock()
	o, ok := runnerOverrides[lang]
	runnerOverridesMu.RUnlock()
	if ok {
		return o, true
	}
	r, ok := runners[lang]
	return r, ok
}
