package lsp

import (
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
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

// TestDaemonScope_KeptWhileStarting runs the cleanup every start does while
// another session has recorded a scope but its broker is not up yet.
func TestDaemonScope_KeptWhileStarting(t *testing.T) {
	setHome(t)
	root, configPath, userConfig := scopeFixture(t, "python")
	sc, err := GenerateScopeConfig(root, "python", []string{"a"})
	if err != nil {
		t.Fatal(err)
	}
	if err := recordDaemonScope(root, "python", sc); err != nil {
		t.Fatal(err)
	}
	CleanupStaleDaemons()
	if got := readFile(t, configPath); got != string(sc.Content) {
		t.Errorf("config = %s, want it still scoped", got)
	}

	// The start fails. Its record must not undo a retry with the same scope.
	undoFailedStart(root, "python", sc)
	if got := readFile(t, configPath); got != userConfig {
		t.Errorf("config = %s, want the user's %s", got, userConfig)
	}
	wantGone(t, DaemonDir(root, "python"))
	if _, err := GenerateScopeConfig(root, "python", []string{"a"}); err != nil {
		t.Fatal(err)
	}
	CleanupStaleDaemons()
	if got := readFile(t, configPath); got != string(sc.Content) {
		t.Errorf("config after the retry = %s, want it scoped", got)
	}
}

// TestDaemonScope_HeldDuringRestart takes the scope of a daemon that is being
// replaced. It survives the old daemon's cleanup, but not the death of the
// session that restarts it.
func TestDaemonScope_HeldDuringRestart(t *testing.T) {
	for _, tt := range []struct {
		name   string
		finish func(t *testing.T, root string, sc *ScopeConfig)
	}{
		{"session dies", func(t *testing.T, root string, _ *ScopeConfig) {
			writeFile(t, filepath.Join(heldScopeDir(root, "python"), "daemon.pid"), "999999999")
		}},
		{"next daemon stops", func(t *testing.T, root string, sc *ScopeConfig) {
			if err := recordDaemonScope(root, "python", sc); err != nil {
				t.Fatal(err)
			}
			wantGone(t, heldScopeDir(root, "python"))
			writeFile(t, filepath.Join(DaemonDir(root, "python"), "daemon.pid"), "999999999")
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			setHome(t)
			root, configPath, userConfig := scopeFixture(t, "python")
			dir := scopedDaemon(t, root, "python", "a")
			sc, err := holdDaemonScope(root, "python")
			if err != nil || sc == nil {
				t.Fatalf("holdDaemonScope = %v, %v", sc, err)
			}
			CleanupStaleDaemons()
			wantGone(t, dir)
			if got := readFile(t, configPath); got != string(sc.Content) {
				t.Errorf("config = %s, want it still scoped", got)
			}
			tt.finish(t, root, sc)
			CleanupStaleDaemons()
			if got := readFile(t, configPath); got != userConfig {
				t.Errorf("config = %s, want the user's %s", got, userConfig)
			}
			wantGone(t, heldScopeDir(root, "python"))
		})
	}
}

// TestDaemonScope_FailedRestoreIsRetried makes the first restore fail: no
// platform renames a file whose name contains a NUL.
func TestDaemonScope_FailedRestoreIsRetried(t *testing.T) {
	setHome(t)
	root, configPath, userConfig := scopeFixture(t, "python")
	dir := scopedDaemon(t, root, "python", "a")
	sc := readDaemonScope(dir)
	backup := sc.BackedUpFiles[configPath]
	for _, tt := range []struct{ backup, want string }{
		{"\x00", string(sc.Content)},
		{backup, userConfig},
	} {
		sc.BackedUpFiles[configPath] = tt.backup
		if err := recordDaemonScope(root, "python", sc); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, "daemon.pid"), "999999999")
		CleanupStaleDaemons()
		if got := readFile(t, configPath); got != tt.want {
			t.Errorf("config = %s, want %s", got, tt.want)
		}
		if kept := readDaemonScope(dir) != nil; kept != (tt.backup != backup) {
			t.Errorf("backup %q: record kept = %v", tt.backup, kept)
		}
	}
	wantGone(t, dir)
}

// TestStopDaemon_KilledWhileWritingInfo stops a broker that does not clean up
// after itself, as on Windows, and leaves a truncated daemon.json.
func TestStopDaemon_KilledWhileWritingInfo(t *testing.T) {
	if os.Getenv("AGENT_LSP_TEST_BROKER") != "" {
		time.Sleep(time.Minute)
		return
	}
	setHome(t)
	root, configPath, userConfig := scopeFixture(t, "python")
	dir := scopedDaemon(t, root, "python", "a")

	broker := exec.Command(os.Args[0], "-test.run=^TestStopDaemon_KilledWhileWritingInfo$")
	broker.Env = append(os.Environ(), "AGENT_LSP_TEST_BROKER=1")
	if err := broker.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = broker.Wait() }()
	t.Cleanup(func() { _ = broker.Process.Kill() })

	sockDir, err := os.MkdirTemp("", "al") // t.TempDir is too long for a socket
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	socket := filepath.Join(sockDir, "s")
	listener, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	if err := WriteDaemonInfo(&DaemonInfo{RootDir: root, LanguageID: "python", SocketPath: socket, PID: broker.Process.Pid}); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "daemon.pid"), strconv.Itoa(broker.Process.Pid))
	truncated := make(chan struct{})
	go func() {
		defer close(truncated)
		// StopDaemon has read daemon.json when it connects.
		if conn, err := listener.Accept(); err == nil {
			_ = os.WriteFile(filepath.Join(dir, "daemon.json"), []byte("{"), 0o644)
			_ = conn.Close()
		}
	}()
	if err := StopDaemon(root, "python"); err != nil {
		t.Fatal(err)
	}
	<-truncated
	if got := readFile(t, configPath); got != userConfig {
		t.Errorf("config = %s, want the user's %s", got, userConfig)
	}
}
