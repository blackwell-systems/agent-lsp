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

// startLean starts Lean on a fresh copy of the fixture, which is not built
// unless build is set. It skips when Lake is not installed.
func startLean(t *testing.T, build bool) (ctx context.Context, client *lsp.LSPClient, dir string) {
	t.Helper()
	lake, err := exec.LookPath("lake")
	if err != nil {
		t.Skip("lake not found")
	}
	dir, _ = filepath.EvalSymlinks(t.TempDir())
	src := filepath.Join("..", "..", "test", "fixtures", "lean4")
	for _, f := range []string{"lakefile.toml", "lean-toolchain", "Fixture.lean", "Main.lean", "Fixture/Person.lean", "Fixture/Greeter.lean"} {
		b, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			t.Fatal(err)
		}
		writeLean(t, filepath.Join(dir, f), string(b))
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	t.Cleanup(cancel)
	if build {
		lakeBuild(t, ctx, dir)
	}
	client = lsp.NewLSPClient(lake, []string{"serve"})
	if err := client.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Shutdown(context.Background()) })
	if !client.IsLean() {
		name, _ := client.GetServerInfo()
		t.Fatalf("server %q is not recognized as Lean", name)
	}
	return ContextWithOutputFormat(ctx, "json"), client, dir
}

func writeLean(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func lakeBuild(t *testing.T, ctx context.Context, dir string) {
	t.Helper()
	r, err := RunBuild(ctx, dir, "lean4", "")
	if err != nil || !r.Success {
		t.Fatalf("lake build: %v\n%s", err, r.Raw)
	}
}

func allText(r types.ToolResult) string {
	var b strings.Builder
	for _, c := range r.Content {
		b.WriteString(c.Text + "\n")
	}
	return b.String()
}

// Lean publishes an empty list while a proof is still running. An error after
// it used to be missed, and the file reported clean.
func TestLean_DiagnosticsWaitForASlowProof(t *testing.T) {
	ctx, client, dir := startLean(t, true)
	file := filepath.Join(dir, "Slow.lean")
	writeLean(t, file, "#eval IO.sleep 2500\n\ndef broken : Nat := \"x\"\n")
	r, err := HandleGetDiagnostics(ctx, client, map[string]any{"file_path": file})
	if err != nil || r.IsError {
		t.Fatalf("%v %s", err, allText(r))
	}
	if got := allText(r); !strings.Contains(got, "Type mismatch") {
		t.Errorf("the error after the slow command is missing: %s", got)
	}
}

// In a project that is not built, Lean answers references and rename from the
// open file alone and does not say so.
func TestLean_UnbuiltProjectIsNotAnsweredAsComplete(t *testing.T) {
	ctx, client, dir := startLean(t, false)
	greeter := filepath.Join(dir, "Fixture", "Greeter.lean")
	at := func(extra map[string]any) map[string]any {
		args := map[string]any{"file_path": greeter, "line": 4, "column": 5}
		for k, v := range extra {
			args[k] = v
		}
		return args
	}

	r, err := HandleGetReferences(ctx, client, at(nil))
	if err != nil || r.IsError {
		t.Fatalf("%v %s", err, allText(r))
	}
	if got := allText(r); !strings.Contains(got, "INCOMPLETE") || !strings.Contains(got, "Main.lean") {
		t.Errorf("the missing uses in Main.lean are not mentioned: %s", got)
	}
	r, _ = HandleRenameSymbol(ctx, client, at(map[string]any{"new_name": "welcome"}))
	if !r.IsError || !strings.Contains(allText(r), "lake build") {
		t.Errorf("rename went ahead without Main.lean: %s", allText(r))
	}

	// After a build the running server has to learn of the new index.
	lakeBuild(t, ctx, dir)
	r, _ = HandleRenameSymbol(ctx, client, at(map[string]any{"new_name": "welcome"}))
	if r.IsError {
		t.Fatalf("rename after the build: %s", allText(r))
	}
	main, _ := os.ReadFile(filepath.Join(dir, "Main.lean"))
	if strings.Count(string(main), "welcome") != 2 {
		t.Errorf("Main.lean was not renamed:\n%s", main)
	}
}

// Lean loads a file's imports once, when it is opened.
func TestLean_OpenFileFollowsChangedImports(t *testing.T) {
	ctx, client, dir := startLean(t, true)
	main := filepath.Join(dir, "Main.lean")
	hover := func() string {
		r, err := HandleGetInfoOnLocation(ctx, client, map[string]any{"file_path": main, "line": 5, "column": 15})
		if err != nil || r.IsError {
			t.Fatalf("%v %s", err, allText(r))
		}
		return allText(r)
	}
	if got := hover(); !strings.Contains(got, "String") {
		t.Fatalf("hover before the change: %s", got)
	}
	// Main imports Greeter only through Fixture.lean.
	greeter := filepath.Join(dir, "Fixture", "Greeter.lean")
	src, _ := os.ReadFile(greeter)
	writeLean(t, greeter, strings.Replace(string(src), "/-- Greets a person by name. -/", "/-- Says hello politely. -/", 1))
	if got := hover(); !strings.Contains(got, "politely") {
		t.Errorf("hover still answers from the old import: %s", got)
	}
}

// Lean's hover does not include the goals, and answers "no goals" after a
// sorry as well as after a finished proof.
func TestLean_InspectSymbolShowsProofGoals(t *testing.T) {
	ctx, client, dir := startLean(t, true)
	file := filepath.Join(dir, "Goals.lean")
	writeLean(t, file, `theorem both (p q : Prop) (hp : p) (hq : q) : p ∧ q := by
  constructor
  · exact hp
  · sorry

theorem term (p : Prop) (hp : p) : p := sorry

def plain (n : Nat) : Nat := n + 1
`)
	for _, c := range []struct {
		where     string
		line, col int
		want      []string
		without   string
	}{
		{"before constructor", 2, 3, []string{"1 goal to prove", "⊢ p ∧ q", "hq : q"}, ""},
		{"after constructor", 2, 14, []string{"2 goals to prove", "case left", "case right"}, "⊢ p ∧ q"},
		{"after sorry", 4, 10, []string{"does not mean the theorem is proved"}, "to prove:"},
		{"term sorry", 6, 41, []string{"Expected here", "⊢ p", "hp : p"}, ""},
		{"outside a proof", 8, 30, []string{"n : Nat"}, "⊢"},
	} {
		r, err := HandleGetInfoOnLocation(ctx, client, map[string]any{"file_path": file, "line": c.line, "column": c.col})
		if err != nil || r.IsError {
			t.Fatalf("%s: %v %s", c.where, err, allText(r))
		}
		got := allText(r)
		for _, w := range c.want {
			if !strings.Contains(got, w) {
				t.Errorf("%s: %q is missing from:\n%s", c.where, w, got)
			}
		}
		if c.without != "" && strings.Contains(got, c.without) {
			t.Errorf("%s: unexpected %q in:\n%s", c.where, c.without, got)
		}
	}
}
