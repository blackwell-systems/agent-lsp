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
	configPath = scopeConfigPath(root, languageID)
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

// TestRemoveScopeConfig_KeepsReplacedConfig cleans up after the user replaced
// the generated config: the backup must not be restored over their new file.
func TestRemoveScopeConfig_KeepsReplacedConfig(t *testing.T) {
	root, configPath, userConfig := scopeFixture(t, "python")
	sc, err := GenerateScopeConfig(root, "python", []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	const newer = `{"include": ["b"]}`
	writeFile(t, configPath, newer)
	RemoveScopeConfig(sc)
	if got := readFile(t, configPath); got != newer {
		t.Errorf("config = %s, want the user's newer %s", got, newer)
	}
	if got := readFile(t, configPath+".agent-lsp-backup"); got != userConfig {
		t.Errorf("backup = %s, want the user's original", got)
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
	if _, err := os.Stat(scopeConfigPath(root, "typescript")); err != nil {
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
