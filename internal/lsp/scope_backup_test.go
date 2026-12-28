package lsp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scopeFixture is a workspace with packages a and b and the user's own config
// for languageID.
func scopeFixture(t *testing.T, languageID string) (root, configPath, userConfig string) {
	t.Helper()
	root = t.TempDir()
	for _, pkg := range []string{"a", "b"} {
		if err := os.Mkdir(filepath.Join(root, pkg), 0o755); err != nil {
			t.Fatal(err)
		}
		for _, name := range []string{"__init__.py", "m.py"} {
			writeFile(t, filepath.Join(root, pkg, name), "")
		}
	}
	configPath = filepath.Join(root, map[string]string{"python": "pyrightconfig.json", "typescript": "tsconfig.json"}[languageID])
	userConfig = `{"include": ["a", "b"], "custom": true}`
	writeFile(t, configPath, userConfig)
	return root, configPath, userConfig
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// TestGenerateScopeConfig_KeepsEarlierBackup scopes twice without cleaning up
// in between, as after a kill or with a daemon. The second scope moved the
// first one's config over the backup, which held the only copy of the user's.
func TestGenerateScopeConfig_KeepsEarlierBackup(t *testing.T) {
	for _, languageID := range []string{"python", "typescript"} {
		t.Run(languageID, func(t *testing.T) {
			root, configPath, userConfig := scopeFixture(t, languageID)
			if _, err := GenerateScopeConfig(root, languageID, []string{"a"}); err != nil {
				t.Fatal(err)
			}
			sc, err := GenerateScopeConfig(root, languageID, []string{"b"})
			if err != nil {
				t.Fatal(err)
			}
			if got := readFile(t, configPath); !strings.Contains(got, `"b`) || strings.Contains(got, `"a`) {
				t.Errorf("config is not scoped to b: %s", got)
			}
			RemoveScopeConfig(sc)
			if got := readFile(t, configPath); got != userConfig {
				t.Errorf("restored config = %s, want the user's %s", got, userConfig)
			}
		})
	}
}

// TestGenerateScopeConfig_RefusesSecondUserConfig covers a backup next to a
// config agent-lsp did not write: neither file may be overwritten.
func TestGenerateScopeConfig_RefusesSecondUserConfig(t *testing.T) {
	root, configPath, userConfig := scopeFixture(t, "python")
	if _, err := GenerateScopeConfig(root, "python", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	const newer = `{"include": ["b"]}`
	writeFile(t, configPath, newer)
	if _, err := GenerateScopeConfig(root, "python", []string{"b"}); err == nil {
		t.Error("expected an error with two user configs in place")
	}
	if got := readFile(t, configPath); got != newer {
		t.Errorf("config = %s, want it untouched", got)
	}
	if got := readFile(t, configPath+".agent-lsp-backup"); got != userConfig {
		t.Errorf("backup = %s, want it untouched", got)
	}
}

// TestRemoveScopeConfig_KeepsReplacedConfig cleans up after something else took
// the generated config's place, with and without a backup of an earlier one.
func TestRemoveScopeConfig_KeepsReplacedConfig(t *testing.T) {
	for _, hadConfig := range []bool{true, false} {
		root, configPath, userConfig := scopeFixture(t, "python")
		if !hadConfig {
			if err := os.Remove(configPath); err != nil {
				t.Fatal(err)
			}
		}
		sc, err := GenerateScopeConfig(root, "python", []string{"a"})
		if err != nil {
			t.Fatal(err)
		}
		otherScope := strings.Replace(readFile(t, configPath), `"a"`, `"b"`, 1)
		for name, replaced := range map[string]string{"the user's": `{"include": ["b"]}`, "another session's scope": otherScope} {
			writeFile(t, configPath, replaced)
			RemoveScopeConfig(sc)
			if got := readFile(t, configPath); got != replaced {
				t.Errorf("had config %v: config = %s, want %s %s", hadConfig, got, name, replaced)
			}
		}
		if hadConfig {
			if got := readFile(t, configPath+".agent-lsp-backup"); got != userConfig {
				t.Errorf("backup = %s, want the user's original", got)
			}
		}
	}
}

// TestGenerateScopeConfig_Symlink covers a config that is a symlink: a dangling
// one is backed up and restored, and the file one points to is never written.
func TestGenerateScopeConfig_Symlink(t *testing.T) {
	link := func(t *testing.T, target, path string) {
		t.Helper()
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("symlinks unavailable: %v", err)
		}
	}
	t.Run("dangling", func(t *testing.T) {
		root, configPath, _ := scopeFixture(t, "python")
		target := filepath.Join(root, "missing", "shared.json")
		link(t, target, configPath)
		sc, err := GenerateScopeConfig(root, "python", []string{"a"})
		if err != nil {
			t.Fatal(err)
		}
		RemoveScopeConfig(sc)
		if got, err := os.Readlink(configPath); err != nil || got != target {
			t.Errorf("symlink = %q, %v; want it back, pointing to %s", got, err, target)
		}
	})
	t.Run("to a file outside the root", func(t *testing.T) {
		root, configPath, _ := scopeFixture(t, "python")
		if _, err := GenerateScopeConfig(root, "python", []string{"a"}); err != nil {
			t.Fatal(err)
		}
		outside := filepath.Join(t.TempDir(), "shared.json")
		content := readFile(t, configPath)
		writeFile(t, outside, content)
		link(t, outside, configPath)
		if _, err := GenerateScopeConfig(root, "python", []string{"b"}); err == nil {
			t.Error("expected an error with a backup and a symlink in place")
		}
		if got := readFile(t, outside); got != content {
			t.Errorf("the file outside the root was overwritten: %s", got)
		}
	})
}

// TestStartScoped_UnconfiguredLanguageKeepsScope asks for a language no server
// handles. TypeScript and JavaScript share tsconfig.json, and the running
// TypeScript server's scope was undone before the request was refused.
func TestStartScoped_UnconfiguredLanguageKeepsScope(t *testing.T) {
	root, configPath, _ := scopeFixture(t, "typescript")
	sc, err := GenerateScopeConfig(root, "typescript", []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	scoped := readFile(t, configPath)
	client := NewLSPClient("unused", nil)
	client.rootDir = root
	client.SetScopeConfig(sc)
	m := &ServerManager{entries: []*managedEntry{{client: client, languageID: "typescript", command: []string{"unused"}}}}
	if _, err := m.StartScoped(t.Context(), root, "javascript", []string{"b"}); err == nil {
		t.Fatal("expected an error for a language with no server")
	}
	if got := readFile(t, configPath); got != scoped {
		t.Errorf("config = %s, want the running server's scope", got)
	}
}

// TestUpdateAutoScope_OtherLanguageRestoresFirst moves an automatic scope to a
// file of another language, whose config is a different file.
func TestUpdateAutoScope_OtherLanguageRestoresFirst(t *testing.T) {
	root, configPath, userConfig := scopeFixture(t, "python")
	writeFile(t, filepath.Join(root, "package.json"), "{}")
	writeFile(t, filepath.Join(root, "b", "package.json"), "{}")
	writeFile(t, filepath.Join(root, "b", "m.ts"), "")
	c := NewLSPClient("unused", nil)
	c.rootDir = root
	UpdateAutoScope(c, filepath.Join(root, "a", "m.py"), "python")
	UpdateAutoScope(c, filepath.Join(root, "b", "m.ts"), "typescript")
	if _, err := os.Stat(filepath.Join(root, "tsconfig.json")); err != nil {
		t.Fatalf("no typescript scope was generated; this test covers nothing: %v", err)
	}
	if got := readFile(t, configPath); got != userConfig {
		t.Errorf("pyrightconfig.json = %s, want the user's %s", got, userConfig)
	}
}

// TestUpdateAutoScope_ShiftKeepsUserConfig moves an automatic scope from one
// package to the next. The old scope was cleaned up after the new config was
// written, which lost the user's config and left the old scope in place.
func TestUpdateAutoScope_ShiftKeepsUserConfig(t *testing.T) {
	root, configPath, userConfig := scopeFixture(t, "python")
	c := NewLSPClient("unused", nil)
	c.rootDir = root
	for _, pkg := range []string{"a", "b"} {
		UpdateAutoScope(c, filepath.Join(root, pkg, "m.py"), "python")
		if got := readFile(t, configPath); !strings.Contains(got, `"`+pkg+`"`) {
			t.Errorf("config is not scoped to %s: %s", pkg, got)
		}
	}
	RemoveScopeConfig(c.scopeConfig)
	if got := readFile(t, configPath); got != userConfig {
		t.Errorf("restored config = %s, want the user's %s", got, userConfig)
	}
}
