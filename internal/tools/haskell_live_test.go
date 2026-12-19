package tools

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// These run haskell-language-server on a copy of the fixture, whose library,
// executable and test suite are separate components. They skip without it.
func startHaskell(t *testing.T) (ctx context.Context, client *lsp.LSPClient, dir string) {
	t.Helper()
	hls, err := exec.LookPath("haskell-language-server-wrapper")
	if err != nil {
		t.Skip("haskell-language-server-wrapper not found")
	}
	dir, _ = filepath.EvalSymlinks(t.TempDir())
	src := filepath.Join("..", "..", "test", "fixtures", "haskell")
	for _, f := range []string{"fixture.cabal", "src/Fixture/Person.hs", "src/Fixture/Greeter.hs", "app/Main.hs", "test/Spec.hs"} {
		b, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			t.Fatal(err)
		}
		writeLean(t, filepath.Join(dir, f), string(b))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	t.Cleanup(cancel)
	client = lsp.NewLSPClient(hls, []string{"--lsp"})
	if err := client.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })
	return ContextWithOutputFormat(ctx, "json"), client, dir
}

// The server publishes nothing for a clean file, and nothing again for a
// broken one that is closed and reopened.
func TestHaskell_DiagnosticsAreVerified(t *testing.T) {
	ctx, client, dir := startHaskell(t)
	file := filepath.Join(dir, "src", "Fixture", "Greeter.hs")
	good, _ := os.ReadFile(file)
	check := func(when string, wantError bool) {
		t.Helper()
		start := time.Now()
		r, err := HandleGetDiagnostics(ctx, client, map[string]any{"file_path": file})
		if err != nil || r.IsError {
			t.Fatalf("%s: %v %s", when, err, allText(r))
		}
		got := allText(r)
		if wantError != strings.Contains(got, "No instance for") || wantError == strings.Contains(got, "No errors. Safe to proceed") {
			t.Errorf("%s: %s", when, got)
		}
		if d := time.Since(start); d > 20*time.Second {
			t.Errorf("%s: took %s", when, d)
		}
	}
	check("clean file", false)
	writeLean(t, file, strings.Replace(string(good), `"Hello, " ++ name p`, "42 + name p", 1))
	check("type error", true)
	check("type error, asked again", true)
	if err := client.CloseDocument(ctx, lsp.PathToFileURI(file)); err != nil {
		t.Fatal(err)
	}
	check("type error, after a close", true)
	writeLean(t, file, string(good))
	check("fixed", false)
}

// Callers in other components are unknown to the server until their files
// are loaded.
func TestHaskell_RenameCoversEveryComponent(t *testing.T) {
	ctx, client, dir := startHaskell(t)
	greeter := filepath.Join(dir, "src", "Fixture", "Greeter.hs")
	r, err := HandleRenameSymbol(ctx, client, map[string]any{"file_path": greeter, "line": 17, "column": 1, "new_name": "welcome"})
	if err != nil || r.IsError {
		t.Fatalf("%v %s", err, allText(r))
	}
	for file, want := range map[string]int{"app/Main.hs": 3, "test/Spec.hs": 2, "src/Fixture/Greeter.hs": 5} {
		b, _ := os.ReadFile(filepath.Join(dir, file))
		if got := strings.Count(string(b), "welcome"); got != want {
			t.Errorf("%s: %d uses renamed, want %d:\n%s", file, got, want, b)
		}
	}
}

// The server counts a declaration as a use of itself, and wraps every symbol
// in its module.
func TestHaskell_SymbolEdits(t *testing.T) {
	ctx, client, dir := startHaskell(t)
	greeter := filepath.Join(dir, "src", "Fixture", "Greeter.hs")
	src, _ := os.ReadFile(greeter)
	writeLean(t, greeter, strings.Replace(string(src), "  , greetAll\n", "", 1)+"\nf :: Int -> Int\nf x = x\n\nk :: Int\nk = f 1\n")
	del := func(symbol string) types.ToolResult {
		r, err := HandleSafeDeleteSymbol(ctx, client, map[string]any{"file_path": greeter, "symbol_path": symbol})
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	for _, used := range []string{"greet", "f"} {
		if r := del(used); !r.IsError || !strings.Contains(allText(r), "cannot safely delete") {
			t.Errorf("%s is in use: %s", used, allText(r))
		}
	}
	if r := del("greetAll"); r.IsError {
		t.Errorf("greetAll is unused: %s", allText(r))
	}
	if b, _ := os.ReadFile(greeter); strings.Contains(string(b), "greetAll") {
		t.Errorf("the signature was left behind:\n%s", b)
	}

	// A position in the signature, where find_symbol points, belongs to the
	// function, and code inserted before it goes above the signature.
	person := filepath.Join(dir, "src", "Fixture", "Person.hs")
	r, err := HandleGetSymbolSource(ctx, client, map[string]any{"file_path": person, "line": 13, "column": 1})
	if err != nil || r.IsError || !strings.Contains(allText(r), "birthday p = p") {
		t.Errorf("source at the signature: %v %s", err, allText(r))
	}
	r, err = HandleReplaceSymbolBody(ctx, client, map[string]any{"file_path": person, "symbol_path": "birthday", "new_body": "birthday p = p { age = age p + 2 }"})
	if err != nil || r.IsError {
		t.Fatalf("%v %s", err, allText(r))
	}
	b, _ := os.ReadFile(person)
	if s := string(b); strings.Contains(s, "+ 1") || !strings.Contains(s, "birthday :: Person -> Person\nbirthday p = p { age = age p + 2 }") {
		t.Errorf("after the replacement:\n%s", s)
	}
}
