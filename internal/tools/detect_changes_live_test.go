package tools

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/lsp"
)

// TestDetectChanges_RatesRiskFromRealCallers runs detect_changes on a git
// repository with gopls. The rating used to be looked up in a list that does
// not carry callers, so every symbol came out "low"; the test for it fed the
// lookup a hand-written payload of the wrong shape and passed.
func TestDetectChanges_RatesRiskFromRealCallers(t *testing.T) {
	gopls, err := exec.LookPath("gopls")
	if err != nil {
		t.Skip("gopls not found")
	}
	dir, _ := filepath.EvalSymlinks(t.TempDir())
	write := func(name, content string) {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) {
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	lib := "package lib\n\nfunc Across() int { return 1 }\n\nfunc Within() int { return 2 }\n\nfunc Unused() int { return 3 }\n"
	write("go.mod", "module x\n\ngo 1.21\n")
	write("lib/lib.go", lib)
	write("lib/use.go", "package lib\n\nvar V = Within()\n")
	write("cmd/main.go", "package main\n\nimport \"x/lib\"\n\nfunc main() { _ = lib.Across() }\n")
	git("init", "-q")
	git("add", "-A")
	git("commit", "-qm", "x")
	write("lib/lib.go", lib+"\n// changed\n")

	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	client := lsp.NewLSPClient(gopls, nil)
	if err := client.Initialize(ctx, dir); err != nil {
		t.Fatal(err)
	}
	defer client.Shutdown(context.Background())
	client.WaitForWorkspaceReadyTimeout(ctx, 30*time.Second)

	r, err := HandleDetectChanges(ContextWithOutputFormat(ctx, "json"), client, map[string]any{"workspace_root": dir})
	if err != nil || r.IsError {
		t.Fatalf("json: %v %s", err, resultText(r))
	}
	var got struct {
		ChangedSymbols []struct{ Name, Risk string } `json:"changed_symbols"`
	}
	if err := json.Unmarshal([]byte(r.Content[0].Text), &got); err != nil {
		t.Fatalf("json: %v\n%s", err, r.Content[0].Text)
	}
	risks := map[string]string{}
	for _, s := range got.ChangedSymbols {
		risks[s.Name] = s.Risk
	}
	for name, want := range map[string]string{"Across": "high", "Within": "medium", "Unused": "low"} {
		if risks[name] != want {
			t.Errorf("%s: risk %q, want %q (all: %v)", name, risks[name], want, risks)
		}
	}

	// The default output format must carry the ratings too.
	r, err = HandleDetectChanges(ContextWithOutputFormat(ctx, "gcf"), client, map[string]any{"workspace_root": dir})
	if err != nil || r.IsError {
		t.Fatalf("gcf: %v %s", err, resultText(r))
	}
	all := contentText(r)
	for _, want := range []string{"high: Across (", "medium: Within (", "low: 1 symbol(s)"} {
		if !strings.Contains(all, want) {
			t.Errorf("gcf output lacks %q:\n%s", want, all)
		}
	}
}

// A symbol whose reference query failed has an empty caller list that says
// nothing, so it must not be rated low.
func TestRateRisk_FailedQueryIsUnknown(t *testing.T) {
	ci := &changeImpact{symbols: []symbolWithCallers{
		{symbolRef: symbolRef{Name: "TimedOut", File: "/r/a.go", Line: 1}, Unverified: true},
		{symbolRef: symbolRef{Name: "Unused", File: "/r/a.go", Line: 2}},
	}}
	ci.rateRisk()
	if ci.symbols[0].Risk != "unknown" || ci.symbols[1].Risk != "low" {
		t.Fatalf("risks = %q, %q; want unknown, low", ci.symbols[0].Risk, ci.symbols[1].Risk)
	}
	if s := ci.riskSummary(); !strings.Contains(s, "unknown: TimedOut (/r/a.go:1)") {
		t.Fatalf("summary lacks the unknown symbol:\n%s", s)
	}
}
