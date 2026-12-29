package lsp

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// scopedDaemon scopes root to scope and hands the scope to a daemon that is
// registered, but whose process is gone, under the test's own home directory.
func scopedDaemon(t *testing.T, root, languageID, scope string) (dir string) {
	t.Helper()
	dir = DaemonDir(root, languageID)
	sc, err := GenerateScopeConfig(root, languageID, []string{scope})
	if err != nil {
		t.Fatal(err)
	}
	if err := recordDaemonScope(root, languageID, sc); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "daemon.pid"), "999999999")
	return dir
}

func setHome(t *testing.T) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // Windows
}

func wantGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s is still there (%v)", path, err)
	}
}

// TestDaemonScope_UndoneOnCleanup removes the state of a daemon that stopped,
// which puts the user's config back unless they replaced the generated one.
func TestDaemonScope_UndoneOnCleanup(t *testing.T) {
	t.Run("user config", func(t *testing.T) {
		setHome(t)
		root, configPath, userConfig := scopeFixture(t, "python")
		dir := scopedDaemon(t, root, "python", "a")
		CleanupStaleDaemons()
		if got := readFile(t, configPath); got != userConfig {
			t.Errorf("config = %s, want the user's %s", got, userConfig)
		}
		wantGone(t, configPath+".agent-lsp-backup")
		wantGone(t, dir)
	})
	t.Run("no user config", func(t *testing.T) {
		setHome(t)
		root := t.TempDir()
		scopedDaemon(t, root, "python", "a")
		CleanupStaleDaemons()
		wantGone(t, filepath.Join(root, "pyrightconfig.json"))
	})
	t.Run("replaced by the user", func(t *testing.T) {
		setHome(t)
		root, configPath, userConfig := scopeFixture(t, "python")
		scopedDaemon(t, root, "python", "a")
		const newer = `{"include": ["b"]}`
		writeFile(t, configPath, newer)
		CleanupStaleDaemons()
		if got := readFile(t, configPath); got != newer {
			t.Errorf("config = %s, want it untouched", got)
		}
		if got := readFile(t, configPath+".agent-lsp-backup"); got != userConfig {
			t.Errorf("backup = %s, want the user's original", got)
		}
	})
}

// TestDaemonScope_NextScopeUndoesIt scopes a project without a config of its
// own again while a daemon still holds the first scope. The first generated
// config was backed up as if it were the user's, and would have been "restored".
// TypeScript and JavaScript have a daemon each but share tsconfig.json.
func TestDaemonScope_NextScopeUndoesIt(t *testing.T) {
	for _, tt := range []struct{ first, second, config string }{
		{"python", "python", "pyrightconfig.json"},
		{"typescript", "javascript", "tsconfig.json"},
	} {
		t.Run(tt.first+" then "+tt.second, func(t *testing.T) {
			setHome(t)
			root := t.TempDir()
			configPath := filepath.Join(root, tt.config)
			scopedDaemon(t, root, tt.first, "a")
			scopedDaemon(t, root, tt.second, "b")
			if got := readFile(t, configPath); !strings.Contains(got, `"b`) {
				t.Errorf("config = %s, want it scoped to b", got)
			}
			wantGone(t, configPath+".agent-lsp-backup")
			CleanupStaleDaemons()
			wantGone(t, configPath)
		})
	}
}
