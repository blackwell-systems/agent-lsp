// daemon.go manages persistent LSP daemon brokers for language servers that
// need sustained background indexing (pyright, tsserver). The daemon keeps the
// language server alive between agent sessions so the workspace stays indexed.
//
// Architecture:
//
//	agent-lsp (ephemeral MCP session)
//	    → connects via Unix socket
//	daemon-broker (persistent, one per root+language)
//	    → stdio pipes
//	pyright-langserver / tsserver (persistent)
package lsp

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
)

// DaemonInfo holds metadata about a running daemon broker.
type DaemonInfo struct {
	RootDir      string    `json:"root_dir"`
	LanguageID   string    `json:"language_id"`
	Command      []string  `json:"command"`
	SocketPath   string    `json:"socket_path"`
	PID          int       `json:"pid"`
	Ready        bool      `json:"ready"`
	StartTime    time.Time `json:"start_time"`
	LastActivity time.Time `json:"last_activity"`
	// Protocol is the broker protocol the daemon speaks (BrokerProtocol when
	// it was started). A daemon started by an older agent-lsp has 0.
	Protocol int `json:"protocol,omitempty"`
}

// BrokerProtocol is bumped whenever what a broker does for its clients
// changes, so a client never connects to a running broker that lacks it.
// 2: the broker relays the server's publishDiagnostics to its clients, and
// answers agentLsp/serverCapabilities with the server's capabilities.
// 3: the broker undoes the scope recorded for it when it stops.
const BrokerProtocol = 3

// daemonLanguages is the allowlist of languages that benefit from daemon mode.
// These servers need sustained indexing time before references work.
var daemonLanguages = map[string]bool{
	"python":          true,
	"typescript":      true,
	"typescriptreact": true,
	"javascript":      true,
	"javascriptreact": true,
}

// NeedsDaemon returns true if the given language benefits from persistent
// daemon mode due to slow workspace indexing.
func NeedsDaemon(languageID string) bool {
	return daemonLanguages[strings.ToLower(languageID)]
}

// DaemonDir returns the directory for a daemon's state files.
// Path: ~/.cache/agent-lsp/daemons/<hash>/
func DaemonDir(rootDir, languageID string) string {
	h := sha256.Sum256([]byte(rootDir + "\x00" + languageID))
	hash := hex.EncodeToString(h[:])[:12]
	return filepath.Join(daemonsRoot(), hash)
}

// daemonsRoot is the directory that holds every daemon's state directory.
func daemonsRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".cache", "agent-lsp", "daemons")
}

// FindRunningDaemon checks if a daemon is already running for the given workspace.
// Returns nil if no daemon exists or it's stale.
func FindRunningDaemon(rootDir, languageID string) (*DaemonInfo, error) {
	dir := DaemonDir(rootDir, languageID)
	infoPath := filepath.Join(dir, "daemon.json")

	data, err := os.ReadFile(infoPath)
	if err != nil {
		return nil, nil // no daemon
	}

	var info DaemonInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, nil // corrupt state, treat as no daemon
	}

	// Verify the process is still alive. Only this check warrants
	// wiping the registry — a dead PID can never come back, so cleanup
	// is safe. CleanupStaleDaemons performs the same check periodically.
	if !processAlive(info.PID) {
		logging.Log(logging.LevelDebug, fmt.Sprintf("daemon: stale PID %d for %s, cleaning up", info.PID, languageID))
		_ = cleanupDaemonDir(dir)
		return nil, nil
	}

	// Verify socket is reachable. A failure here can mean two things:
	//   (1) the broker is alive but its socket file is on a Windows
	//       filesystem path that AF_UNIX dial can't reach across the
	//       detached process group, or
	//   (2) the broker is actually wedged.
	// Either way, do NOT cleanup the registry — wiping daemon.json on
	// a still-alive broker leaks the broker process AND triggers a
	// fresh spawn that conflicts with the existing socket bind. If
	// (2) is the real cause, CleanupStaleDaemons (which only checks
	// processAlive) will catch it once the broker actually exits.
	conn, err := net.DialTimeout("unix", info.SocketPath, 2*time.Second)
	if err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("daemon: socket unreachable for live PID %d (%v); keeping registry, returning nil for now", info.PID, err))
		return nil, nil
	}
	conn.Close()

	return &info, nil
}

// WriteDaemonInfo writes the daemon metadata to disk.
func WriteDaemonInfo(info *DaemonInfo) error {
	dir := DaemonDir(info.RootDir, info.LanguageID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "daemon.json"), data, 0644)
}

// RefreshDaemonInfo re-reads daemon.json from disk to get the latest ready status.
func RefreshDaemonInfo(rootDir, languageID string) (*DaemonInfo, error) {
	dir := DaemonDir(rootDir, languageID)
	data, err := os.ReadFile(filepath.Join(dir, "daemon.json"))
	if err != nil {
		return nil, err
	}
	var info DaemonInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return nil, err
	}
	return &info, nil
}

// daemonDirs returns the state directory of every registered daemon.
func daemonDirs() []string {
	entries, err := os.ReadDir(daemonsRoot())
	if err != nil {
		return nil
	}
	var dirs []string
	for _, entry := range entries {
		if entry.IsDir() {
			dirs = append(dirs, filepath.Join(daemonsRoot(), entry.Name()))
		}
	}
	return dirs
}

// CleanupStaleDaemons removes daemon state for processes that are no longer running.
// It returns an error for the scopes that could not be undone.
func CleanupStaleDaemons() error {
	var errs []error
	for _, dir := range daemonDirs() {
		if !daemonDirInUse(dir) {
			errs = append(errs, cleanupDaemonDir(dir))
		}
	}
	return errors.Join(errs...)
}

// daemonDirOwner returns the PID in a state directory: the broker's or, until
// that has started, that of the process starting it (see claimDaemonDir).
func daemonDirOwner(dir string) (int, error) {
	data, err := os.ReadFile(filepath.Join(dir, "daemon.pid"))
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(strings.TrimSpace(string(data)))
}

func daemonDirInUse(dir string) bool {
	pid, err := daemonDirOwner(dir)
	return err == nil && processAlive(pid)
}

// claimDaemonDir makes this process the owner of a state directory, so that
// other sessions do not take it for a dead daemon's.
func claimDaemonDir(dir string) error {
	return os.WriteFile(filepath.Join(dir, "daemon.pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
}

// errDaemonStillRunning is the error of StopDaemon when the daemon did not exit.
var errDaemonStillRunning = errors.New("still running")

// daemonStopTimeout is how long StopDaemon waits for a daemon to exit.
const daemonStopTimeout = 10 * time.Second

// StopDaemon asks the platform's process-termination mechanism to stop
// the daemon broker — SIGTERM on POSIX, TerminateProcess on Windows.
// The previous implementation always sent syscall.SIGTERM which Go's
// Windows runtime rejects ("not supported by windows"), making the
// `agent-lsp daemon-stop` CLI a no-op on Windows.
//
// It returns once the daemon has exited and its state is cleaned up, so the
// user's config is back in place by then, or an error says that it is not.
func StopDaemon(rootDir, languageID string) error {
	info, err := FindRunningDaemon(rootDir, languageID)
	if err != nil || info == nil {
		return fmt.Errorf("no running daemon found for %s at %s", languageID, rootDir)
	}
	if err := terminateProcess(info.PID); err != nil && processAlive(info.PID) {
		return fmt.Errorf("terminating daemon PID %d, which is %w: %w", info.PID, errDaemonStillRunning, err)
	}
	for deadline := time.Now().Add(daemonStopTimeout); processAlive(info.PID); time.Sleep(100 * time.Millisecond) {
		if time.Now().After(deadline) {
			return fmt.Errorf("daemon PID %d was told to stop but is %w after %s; try again in a moment", info.PID, errDaemonStillRunning, daemonStopTimeout)
		}
	}
	// On Windows the broker is killed before it can clean up; this does it. Not
	// through daemon.json, which the broker may have been writing just then.
	dir := DaemonDir(rootDir, languageID)
	if pid, err := daemonDirOwner(dir); err == nil && pid == info.PID {
		_ = cleanupDaemonDir(dir)
	}
	if sc := readDaemonScope(dir); sc != nil && !daemonDirInUse(dir) {
		return fmt.Errorf("daemon PID %d has stopped, but %w", info.PID, scopeNotUndone(sc))
	}
	return nil
}

// ListDaemons returns info about all currently running daemons.
func ListDaemons() []*DaemonInfo {
	var result []*DaemonInfo
	for _, dir := range daemonDirs() {
		data, err := os.ReadFile(filepath.Join(dir, "daemon.json"))
		if err != nil {
			continue
		}
		var info DaemonInfo
		if err := json.Unmarshal(data, &info); err != nil {
			continue
		}
		if processAlive(info.PID) {
			result = append(result, &info)
		}
	}
	return result
}

// processAlive checks if a process with the given PID exists.
// processAlive is split into platform-specific files. The signal(0)
// idiom works on POSIX but is rejected on Windows ("not supported by
// windows"), which made every poll falsely conclude the daemon was
// dead and wipe its registry. See process_alive_*.go.

// cleanupDaemonDir removes the state directory of a daemon that has stopped.
// The scope is undone first: once the directory is gone, others take the daemon
// for stopped and may start the next one. When that fails, the record stays for
// the next CleanupStaleDaemons to try again.
func cleanupDaemonDir(dir string) error {
	sc := readDaemonScope(dir)
	if RemoveScopeConfig(sc) {
		os.RemoveAll(dir)
		return nil
	}
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if entry.Name() != daemonScopeFile {
			os.RemoveAll(filepath.Join(dir, entry.Name()))
		}
	}
	return scopeNotUndone(sc)
}

func scopeNotUndone(sc *ScopeConfig) error {
	return fmt.Errorf("the scope could not be undone: %s is still the generated config; agent-lsp daemon-stop --all tries again", strings.Join(sc.GeneratedFiles, ", "))
}
