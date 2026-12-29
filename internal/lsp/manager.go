package lsp

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/config"
	"github.com/blackwell-systems/agent-lsp/internal/logging"
)

// brokerStartTimeout returns how long startOrConnectDaemon waits for a
// freshly spawned broker to register itself in the daemon registry.
//
// Reads AGENT_LSP_BROKER_TIMEOUT_MS from the environment when set (must
// be a positive integer in milliseconds). Defaults to 30s — the original
// 10s was too tight on Windows when agent-lsp is launched through a
// `.cmd` shim from an MCP host (cmd.exe startup latency alone can eat
// several seconds before the Go process even begins broker handshake).
func brokerStartTimeout() time.Duration {
	const defaultMs = 30000
	if raw := os.Getenv("AGENT_LSP_BROKER_TIMEOUT_MS"); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v > 0 {
			return time.Duration(v) * time.Millisecond
		}
	}
	return time.Duration(defaultMs) * time.Millisecond
}

// managedEntry holds one language server along with its routing metadata.
type managedEntry struct {
	client     *LSPClient
	extensions map[string]bool // lowercase, no dot; e.g. "go", "ts", "tsx"
	languageID string
	// preserved for StartAll
	command []string
	// settings and initOptions are handed to every client started for this
	// entry (see LSPClient.SetServerSettings).
	settings    map[string]any
	initOptions any
	// daemonLang is the language the entry's daemon is registered under,
	// set when its client connects to a daemon broker.
	daemonLang string
}

// newClient creates an unstarted client for e with its configured settings.
func (e *managedEntry) newClient() *LSPClient {
	c := NewLSPClient(e.command[0], e.command[1:])
	c.SetServerSettings(e.settings, e.initOptions)
	return c
}

// ServerManager implements ClientResolver and manages one or more LSP server
// instances. In single-server mode every file routes to the same client.
// In multi-server mode routing is based on file extension.
type ServerManager struct {
	mu      sync.RWMutex
	entries []*managedEntry
}

// NewSingleServerManager wraps a single *LSPClient to satisfy ClientResolver.
// Used for the legacy single-server invocation mode. The resulting manager
// has empty extensions, so ClientForFile always falls back to DefaultClient.
func NewSingleServerManager(client *LSPClient) *ServerManager {
	return &ServerManager{
		entries: []*managedEntry{
			{
				client:     client,
				extensions: map[string]bool{},
				languageID: "",
				command:    nil,
			},
		},
	}
}

// NewMultiServerManager creates a ServerManager from multiple ServerEntry
// configs. Does NOT start servers — deferred to StartAll.
func NewMultiServerManager(entries []config.ServerEntry) *ServerManager {
	managed := make([]*managedEntry, 0, len(entries))
	for _, e := range entries {
		exts := make(map[string]bool, len(e.Extensions))
		for _, ext := range e.Extensions {
			// Lowercase and strip leading dot if present.
			ext = strings.ToLower(ext)
			ext = strings.TrimPrefix(ext, ".")
			exts[ext] = true
		}

		langID := e.LanguageID
		if langID == "" {
			langID = inferLanguageID(e)
		}

		managed = append(managed, &managedEntry{
			client:      nil,
			extensions:  exts,
			languageID:  langID,
			command:     e.Command,
			settings:    e.Settings,
			initOptions: e.InitializationOptions,
		})
	}
	return &ServerManager{entries: managed}
}

// StartAll starts all configured LSP servers with the given root directory.
// Called from start_lsp tool handler in multi-server mode, or from main
// after initialization.
//
// A server already running at rootDir is kept: start_lsp is idempotent, and
// over HTTP another session may be using that server. A server at another
// root, or one whose process has exited, is replaced (multi-server) or
// restarted in place at rootDir (single-server). rootDir is checked before
// anything is shut down, so a bad root leaves the running servers alone.
func (m *ServerManager) StartAll(ctx context.Context, rootDir string) error {
	if err := checkRootDir(rootDir); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	var started []*LSPClient
	rollback := func() {
		for _, c := range started {
			if shutErr := c.Shutdown(ctx); shutErr != nil {
				logging.Log(logging.LevelDebug, fmt.Sprintf("StartAll rollback shutdown: %v", shutErr))
			}
		}
	}
	for _, e := range m.entries {
		if len(e.command) == 0 {
			// Single-server mode: the client was pre-created by NewSingleServerManager
			// with serverPath/serverArgs set. Start or re-root it in place.
			changed, err := startSingleLocked(ctx, e.client, rootDir)
			if err != nil {
				rollback()
				return err
			}
			if changed {
				started = append(started, e.client)
			}
			continue
		}
		if runningAt(e.client, rootDir) {
			continue
		}
		// A client already running (from an earlier start_lsp) is replaced:
		// nothing refers to it once e.client moves on, so left running it
		// would keep its whole workspace in memory until agent-lsp exits.
		if e.client != nil {
			if err := e.client.Shutdown(ctx); err != nil {
				logging.Log(logging.LevelDebug, fmt.Sprintf("StartAll: shutdown of previous %s: %v", e.command[0], err))
			}
			e.client = nil
		}
		client := e.newClient()
		logging.Log(logging.LevelDebug, fmt.Sprintf("ServerManager.StartAll: starting %s", e.command[0]))
		if err := client.Initialize(ctx, rootDir); err != nil {
			rollback()
			return fmt.Errorf("initialize server %s: %w", e.command[0], err)
		}
		e.client = client
		started = append(started, client)
	}
	return nil
}

// startSingleLocked brings the single-server mode client up at rootDir: it
// initializes a client that has not started, keeps one already running at
// rootDir, and restarts in place one at another root or whose process has
// exited (Restart re-opens its documents that are inside the new root). It
// reports whether the client was started or restarted.
func startSingleLocked(ctx context.Context, c *LSPClient, rootDir string) (bool, error) {
	if c == nil {
		return false, nil
	}
	if !c.IsInitialized() {
		logging.Log(logging.LevelDebug, fmt.Sprintf("ServerManager: initializing pre-created client %s", c.serverPath))
		if err := c.Initialize(ctx, rootDir); err != nil {
			return false, fmt.Errorf("initialize server: %w", err)
		}
		return true, nil
	}
	if runningAt(c, rootDir) {
		return false, nil
	}
	logging.Log(logging.LevelDebug, fmt.Sprintf("ServerManager: restarting %s at %s", c.serverPath, rootDir))
	if _, err := c.Restart(ctx, rootDir); err != nil {
		return false, fmt.Errorf("restart server at %s: %w", rootDir, err)
	}
	return true, nil
}

// runningAt reports whether c is initialized, its server is still running,
// and it is rooted at rootDir.
func runningAt(c *LSPClient, rootDir string) bool {
	return c != nil && c.serverRunning() && sameRoot(c.RootDir(), rootDir)
}

// sameRoot compares two workspace roots after making them absolute and
// resolving symlinks (on macOS /tmp is /private/tmp).
func sameRoot(a, b string) bool {
	return normalizeRoot(a) == normalizeRoot(b)
}

func normalizeRoot(p string) string {
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	}
	return filepath.Clean(p)
}

// checkRootDir refuses a workspace root that is not an existing directory,
// before any running server is shut down for it.
func checkRootDir(rootDir string) error {
	if rootDir == "" {
		return fmt.Errorf("root_dir is required")
	}
	info, err := os.Stat(rootDir)
	if err != nil {
		if os.IsNotExist(err) {
			return fmt.Errorf("root_dir %s does not exist", rootDir)
		}
		return fmt.Errorf("root_dir %s: %w", rootDir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("root_dir %s is not a directory", rootDir)
	}
	return nil
}

// ClientForFile satisfies ClientResolver. Routes by filepath.Ext.
// Falls back to DefaultClient if extension is not mapped.
func (m *ServerManager) ClientForFile(filePath string) *LSPClient {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")

	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, e := range m.entries {
		if ext != "" && e.extensions[ext] {
			return e.client
		}
	}
	return m.defaultClientLocked()
}

// ServesFile reports whether a configured server's extension set includes
// filePath's extension. It is false for files that ClientForFile routes to
// the default client only as a fallback.
func (m *ServerManager) ServesFile(filePath string) bool {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
	if ext == "" {
		return false
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, e := range m.entries {
		if e.extensions[ext] {
			return true
		}
	}
	return false
}

// DefaultClient returns the primary (or only) LSPClient.
// Used for tools that are not file-specific (e.g. find_symbol).
func (m *ServerManager) DefaultClient() *LSPClient {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.defaultClientLocked()
}

// defaultClientLocked returns entries[0].client if len > 0, else nil.
// Caller must hold at least an RLock.
func (m *ServerManager) defaultClientLocked() *LSPClient {
	if len(m.entries) > 0 {
		return m.entries[0].client
	}
	return nil
}

// AllClients returns all non-nil clients from all entries.
func (m *ServerManager) AllClients() []*LSPClient {
	m.mu.RLock()
	defer m.mu.RUnlock()

	out := make([]*LSPClient, 0, len(m.entries))
	for _, e := range m.entries {
		if e.client != nil {
			out = append(out, e.client)
		}
	}
	return out
}

// StartForLanguage starts the server whose languageID or extension set
// matches languageID at rootDir and returns the client. A server already
// running at rootDir is kept, as in StartAll; use StartScoped to
// replace it anyway. Returns an error if no server is configured for that
// language. In single-server mode (no command set) the one pre-created client
// is used regardless of languageID: there is nothing else to choose from.
func (m *ServerManager) StartForLanguage(ctx context.Context, rootDir, languageID string) (*LSPClient, error) {
	return m.StartScoped(ctx, rootDir, languageID, nil)
}

// StartScoped is StartForLanguage with indexing limited to scopePaths (see
// GenerateScopeConfig). A server already running at rootDir is replaced too:
// it has not read the generated config. The user's config is put back when the
// server does not start. Without scopePaths it is StartForLanguage.
func (m *ServerManager) StartScoped(ctx context.Context, rootDir, languageID string, scopePaths []string) (*LSPClient, error) {
	if err := checkRootDir(rootDir); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()

	langLower := strings.ToLower(languageID)

	for _, e := range m.entries {
		// In single-server mode (command is nil) there is one entry, used
		// regardless of languageID. Otherwise match by languageID field or by
		// any extension in the set.
		if len(e.command) != 0 && strings.ToLower(e.languageID) != langLower && !e.extensions[langLower] {
			continue
		}
		if len(scopePaths) == 0 {
			return m.startEntryLocked(ctx, e, rootDir, languageID, false, nil)
		}
		// Undo the scope of the client being replaced before writing the next
		// one. At another root its scope is a different file.
		if e.client != nil && sameRoot(e.client.RootDir(), rootDir) {
			e.client.clearScope()
		}
		sc, err := GenerateScopeConfig(rootDir, languageID, scopePaths)
		if err != nil {
			return nil, fmt.Errorf("failed to generate scope config: %w", err)
		}
		client, err := m.startEntryLocked(ctx, e, rootDir, languageID, true, sc)
		if err != nil {
			undoFailedStart(rootDir, langLower, sc)
			return nil, err
		}
		if sc != nil && !client.IsDaemon() {
			client.SetScopeConfig(sc) // Shutdown cleans it up
		}
		return client, nil
	}
	return nil, fmt.Errorf("no server configured for language %q; check get_server_capabilities or reconfigure with the correct server binary", languageID)
}

// startEntryLocked starts e's server at rootDir, or keeps it if it already runs
// there and force is false. A daemon takes over sc, the scope generated for it.
// Caller must hold the write lock.
func (m *ServerManager) startEntryLocked(ctx context.Context, e *managedEntry, rootDir, languageID string, force bool, sc *ScopeConfig) (*LSPClient, error) {
	langLower := strings.ToLower(languageID)
	// Single-server mode: command is nil; use the pre-created client.
	if len(e.command) == 0 {
		if force && e.client != nil && e.client.IsInitialized() {
			if _, err := e.client.Restart(ctx, rootDir); err != nil {
				return nil, fmt.Errorf("restart server at %s: %w", rootDir, err)
			}
			return e.client, nil
		}
		if _, err := startSingleLocked(ctx, e.client, rootDir); err != nil {
			return nil, err
		}
		return e.client, nil
	}
	// Keep a server already running at rootDir in the mode this
	// start asks for. A language that runs in a daemon when started
	// by language_id moves into one even if a direct server (from
	// StartAll) runs at the same root.
	if !force && runningAt(e.client, rootDir) && e.client.IsDaemon() == NeedsDaemon(langLower) {
		return e.client, nil
	}
	// Daemon mode: for languages that need sustained indexing.
	if NeedsDaemon(langLower) {
		// Close previous daemon connection (socket only; daemon stays alive).
		if e.client != nil {
			_ = e.client.Shutdown(ctx)
		}
		client, err := m.startOrConnectDaemon(ctx, rootDir, langLower, e.command, e.settings, e.initOptions, sc)
		if err != nil {
			return nil, err
		}
		e.client = client
		e.daemonLang = langLower
		return client, nil
	}

	// Direct mode: replace the running server.
	if e.client != nil {
		_ = e.client.Shutdown(ctx)
	}
	client := e.newClient()
	if err := client.Initialize(ctx, rootDir); err != nil {
		return nil, fmt.Errorf("initialize server for %q: %w", languageID, err)
	}
	e.client = client
	return client, nil
}

// RestartDaemon restarts the language server behind a daemon client: it stops
// the daemon client is connected to and starts a new one at rootDir (the
// client's own root when empty). LSPClient.Restart cannot do this: a daemon
// client has no process of its own, so restart_lsp_server failed with "exec:
// no command" and left the session with no server until start_lsp.
func (m *ServerManager) RestartDaemon(ctx context.Context, client *LSPClient, rootDir string) (*LSPClient, error) {
	if rootDir == "" {
		rootDir = client.RootDir()
	}
	if err := checkRootDir(rootDir); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		if e.client != client || e.daemonLang == "" {
			continue
		}
		oldRoot := client.RootDir()
		// The new daemon keeps the scope, so the old one must not undo it.
		var sc *ScopeConfig
		if sameRoot(oldRoot, rootDir) {
			rootDir = oldRoot // daemons are found by the path as written
			var err error
			if sc, err = holdDaemonScope(oldRoot, e.daemonLang); err != nil {
				return nil, err
			}
		}
		_ = client.Shutdown(ctx)
		if err := StopDaemon(oldRoot, e.daemonLang); errors.Is(err, errDaemonStillRunning) {
			returnDaemonScope(rootDir, e.daemonLang, sc)
			e.client = nil
			return nil, err
		} else if err != nil {
			logging.Log(logging.LevelDebug, fmt.Sprintf("RestartDaemon: stop %s daemon at %s: %v", e.daemonLang, oldRoot, err))
		}
		fresh, err := m.startOrConnectDaemon(ctx, rootDir, e.daemonLang, e.command, e.settings, e.initOptions, sc)
		if err != nil {
			undoFailedStart(rootDir, e.daemonLang, sc)
			e.client = nil
			return nil, err
		}
		e.client = fresh
		return fresh, nil
	}
	return nil, fmt.Errorf("no configured daemon server owns this client; call start_lsp with language_id to start it again")
}

// startOrConnectDaemon checks for an existing daemon and connects, or spawns a new one.
//
// A daemon that is already running keeps the settings it was started with;
// stop it (agent-lsp daemon-stop) for changed settings to take effect.
//
// sc, if any, is recorded for the daemon, which keeps the scope after this
// session and undoes it when it stops. On an error the caller undoes it
// (undoFailedStart).
func (m *ServerManager) startOrConnectDaemon(ctx context.Context, rootDir, languageID string, command []string, settings map[string]any, initOptions any, sc *ScopeConfig) (*LSPClient, error) {
	// Remove state for daemons whose processes died without cleanup.
	_ = CleanupStaleDaemons()

	// Check for existing running daemon.
	info, err := FindRunningDaemon(rootDir, languageID)
	if err == nil && info != nil && info.Protocol != BrokerProtocol {
		// Started by an older agent-lsp: it lacks what this version relies on
		// (protocol 2 relays pushed diagnostics), so replace it.
		logging.Log(logging.LevelInfo, fmt.Sprintf("daemon: replacing %s daemon (PID %d) that speaks broker protocol %d, want %d", languageID, info.PID, info.Protocol, BrokerProtocol))
		if err := StopDaemon(rootDir, languageID); errors.Is(err, errDaemonStillRunning) {
			return nil, fmt.Errorf("daemon: replacing outdated daemon: %w", err)
		} else if err != nil {
			logging.Log(logging.LevelWarning, fmt.Sprintf("daemon: stopping outdated daemon: %v", err))
		}
		info, err = nil, nil
	}
	// Before the daemon starts: that can take a while, and nothing would undo
	// the scope if this process were killed meanwhile.
	if err := recordDaemonScope(rootDir, languageID, sc); err != nil {
		return nil, err
	}
	if err == nil && info != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("daemon: connecting to existing %s daemon (PID %d, ready=%v)", languageID, info.PID, info.Ready))
		client, err := NewDaemonClient(info)
		if err == nil {
			return client, nil
		}
		// Connection failed; daemon may be dead. Clean up and respawn.
		logging.Log(logging.LevelDebug, fmt.Sprintf("daemon: connection failed, respawning: %v", err))
	}

	// Spawn a new daemon broker.
	logging.Log(logging.LevelDebug, fmt.Sprintf("daemon: spawning new %s daemon for %s", languageID, rootDir))
	spawned, err := spawnDaemonProcess(rootDir, languageID, command, settings, initOptions)
	if err != nil {
		return nil, fmt.Errorf("daemon: failed to spawn broker: %w", err)
	}
	if sc != nil {
		// The broker writes this too, but only once it is up.
		_ = os.WriteFile(filepath.Join(DaemonDir(rootDir, languageID), "daemon.pid"), []byte(strconv.Itoa(spawned.pid)), 0o644)
	}

	// Wait for the daemon to start and create its socket. The timeout
	// is configurable via AGENT_LSP_BROKER_TIMEOUT_MS — see
	// brokerStartTimeout. Poll every 500ms (compromise between
	// responsiveness and CPU). A broker that exits first (its language
	// server failed to start) ends the wait at once, with the reason from
	// its log, instead of after the whole timeout.
	const pollInterval = 500 * time.Millisecond
	deadline := time.NewTimer(brokerStartTimeout())
	defer deadline.Stop()
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()
	var daemonInfo *DaemonInfo
	for daemonInfo == nil {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-spawned.exited:
			// It may have registered just before exiting; check once more.
			if info, _ := FindRunningDaemon(rootDir, languageID); info != nil && processAlive(info.PID) {
				daemonInfo = info
				continue
			}
			msg := fmt.Sprintf("daemon: the %s broker exited before it was ready", languageID)
			if tail := spawned.logTail(); tail != "" {
				msg += ": " + tail
			}
			if spawned.logPath != "" {
				msg += " (log: " + spawned.logPath + ")"
			}
			return nil, errors.New(msg)
		case <-deadline.C:
			return nil, fmt.Errorf("daemon: broker did not start within %s (override via AGENT_LSP_BROKER_TIMEOUT_MS)", brokerStartTimeout())
		case <-ticker.C:
			daemonInfo, _ = FindRunningDaemon(rootDir, languageID)
		}
	}

	client, err := NewDaemonClient(daemonInfo)
	if err != nil {
		return nil, fmt.Errorf("daemon: failed to connect to new broker: %w", err)
	}
	return client, nil
}

// spawnedBroker is a broker process spawnDaemonProcess started.
type spawnedBroker struct {
	pid int
	// exited is closed once the broker process has exited and been reaped.
	exited <-chan struct{}
	// logPath is the spawn log its output goes to, and logStart the size
	// the log had before this spawn wrote to it.
	logPath  string
	logStart int64
}

// logTail returns the last lines this spawn wrote to its log, on one line.
func (b *spawnedBroker) logTail() string {
	if b.logPath == "" {
		return ""
	}
	data, err := os.ReadFile(b.logPath)
	if err != nil || int64(len(data)) <= b.logStart {
		return ""
	}
	data = data[b.logStart:]
	const maxTail = 1500
	if len(data) > maxTail {
		data = data[len(data)-maxTail:]
	}
	var lines []string
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "=== spawn ") {
			continue
		}
		lines = append(lines, line)
	}
	if len(lines) > 5 {
		lines = lines[len(lines)-5:]
	}
	return strings.Join(lines, " | ")
}

// spawnDaemonProcess launches the daemon-broker as a detached subprocess.
func spawnDaemonProcess(rootDir, languageID string, command []string, settings map[string]any, initOptions any) (*spawnedBroker, error) {
	// Find our own binary path.
	self, err := os.Executable()
	if err != nil {
		return nil, err
	}

	cmdStr := strings.Join(command, ",")
	args := []string{
		"daemon-broker",
		"--root-dir=" + rootDir,
		"--language=" + languageID,
		"--command=" + cmdStr,
	}
	settingsFile, err := writeBrokerSettings(rootDir, languageID, settings, initOptions)
	if err != nil {
		return nil, fmt.Errorf("writing server settings for the daemon: %w", err)
	}
	if settingsFile != "" {
		args = append(args, "--settings-file="+settingsFile)
	}

	cmd := exec.Command(self, args...)
	// Capture stderr to disk so spawn failures are diagnosable. The
	// daemon broker is detached and writes nothing meaningful to
	// stdout, but it logs info/warnings to stderr — without capture
	// the parent saw silent failures.
	spawned := &spawnedBroker{}
	home, _ := os.UserHomeDir()
	logDir := filepath.Join(home, ".cache", "agent-lsp", "spawn-logs")
	_ = os.MkdirAll(logDir, 0755)
	logPath := filepath.Join(logDir, fmt.Sprintf("%s.log", strings.ReplaceAll(languageID, string(os.PathSeparator), "_")))
	var logFile *os.File
	if f, ferr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); ferr == nil {
		logFile = f
		if info, serr := f.Stat(); serr == nil {
			spawned.logStart = info.Size()
		}
		spawned.logPath = logPath
		fmt.Fprintf(logFile, "\n=== spawn %s for %s @ %s ===\n", languageID, rootDir, time.Now().Format(time.RFC3339))
		cmd.Stderr = logFile
		cmd.Stdout = logFile
	} else {
		cmd.Stdout = nil
		cmd.Stderr = nil
	}
	// Detach: don't let the subprocess die with us.
	setSysProcAttr(cmd)

	err = cmd.Start()
	if logFile != nil {
		// The broker has its own copy of the descriptor.
		_ = logFile.Close()
	}
	if err != nil {
		return nil, err
	}
	// Reap the broker when it exits. Unreaped, a broker that died while
	// this agent-lsp ran stayed a zombie, which the signal-0 liveness check
	// counts as alive, so daemon-status listed it as ready.
	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	spawned.exited = exited
	spawned.pid = cmd.Process.Pid
	return spawned, nil
}

// Shutdown gracefully shuts down all managed LSP clients.
func (m *ServerManager) Shutdown(ctx context.Context) error {
	m.mu.RLock()
	defer m.mu.RUnlock()

	var errs []error
	for _, e := range m.entries {
		if e.client != nil {
			if err := e.client.Shutdown(ctx); err != nil {
				errs = append(errs, err)
			}
		}
	}
	return errors.Join(errs...)
}

// LanguageIDForEntry returns the language ID a server entry is routed and
// matched under: its LanguageID, else one inferred from its first extension.
func LanguageIDForEntry(entry config.ServerEntry) string {
	return inferLanguageID(entry)
}

// inferLanguageID returns a reasonable language ID from the server entry.
// If LanguageID is set, return it. Otherwise use Extensions[0] or "unknown".
// Mapping follows mcp-lsp-bridge convention.
func inferLanguageID(entry config.ServerEntry) string {
	if entry.LanguageID != "" {
		return entry.LanguageID
	}
	if len(entry.Extensions) == 0 {
		return "unknown"
	}
	ext := strings.ToLower(strings.TrimPrefix(entry.Extensions[0], "."))
	switch ext {
	case "ts", "tsx", "mts", "cts":
		return "typescript"
	case "js", "jsx", "mjs", "cjs":
		return "javascript"
	case "py":
		return "python"
	case "rs":
		return "rust"
	case "hs", "lhs":
		return "haskell"
	case "rb":
		return "ruby"
	case "cs":
		return "csharp"
	case "fs", "fsi", "fsx":
		return "fsharp"
	case "lean":
		return "lean4"
	case "kt", "kts":
		return "kotlin"
	case "ml", "mli":
		return "ocaml"
	case "cl", "asd":
		return "lisp"
	}
	if id := LanguageIDFromPath("x." + ext); id != "plaintext" {
		return id
	}
	return ext
}

// LanguageIDForFile returns the LSP language ID for the given file path,
// consulting the server config's extensions field first. This allows custom
// language mappings (e.g. .luau -> "luau") configured via server_config.
// Falls back to the built-in LanguageIDFromPath mapping.
func (m *ServerManager) LanguageIDForFile(filePath string) string {
	ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(filePath)), ".")
	if ext == "" {
		return LanguageIDFromPath(filePath)
	}

	m.mu.RLock()
	defer m.mu.RUnlock()

	for _, e := range m.entries {
		if e.extensions[ext] {
			return e.languageID
		}
	}
	return LanguageIDFromPath(filePath)
}

// LanguageIDFromPath maps a file path's extension to an LSP language ID.
// Canonical implementation shared by internal/lsp and internal/tools (E5 deduplication).
// It must know every source-code extension the built-in server tables in
// internal/config route to a server: a routed file it does not know is opened
// as "plaintext", and servers such as sourcekit-lsp then answer that they have
// no language service for it. Markup and data formats (CSS, HTML, JSON, YAML)
// are left out on purpose: detect_changes treats every language known here as
// source code to analyze. Their documents get an ID from documentFormatIDs.
func LanguageIDFromPath(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".gleam":
		return "gleam"
	case ".go":
		return "go"
	case ".ts", ".tsx", ".mts", ".cts":
		return "typescript"
	case ".js", ".jsx", ".mjs", ".cjs":
		return "javascript"
	case ".py", ".pyw", ".pyi":
		return "python"
	case ".rs":
		return "rust"
	case ".cs", ".csx":
		return "csharp"
	case ".fs", ".fsi", ".fsx":
		return "fsharp"
	case ".lean":
		return "lean4"
	case ".hs", ".lhs":
		return "haskell"
	case ".rb", ".rake", ".gemspec":
		return "ruby"
	case ".kt", ".kts":
		return "kotlin"
	case ".ml", ".mli":
		return "ocaml"
	case ".c", ".h":
		return "c"
	case ".cpp", ".cc", ".cxx", ".c++", ".hpp", ".hxx":
		return "cpp"
	case ".java":
		return "java"
	case ".swift":
		return "swift"
	case ".php", ".phtml":
		return "php"
	case ".zig":
		return "zig"
	case ".scala", ".sc", ".sbt":
		return "scala"
	case ".mq4", ".mq5", ".mqh":
		return "mql"
	case ".luau":
		return "luau"
	case ".lua":
		return "lua"
	case ".sql":
		return "sql"
	case ".lisp", ".cl", ".asd":
		return "lisp"
	case ".ex", ".exs":
		return "elixir"
	case ".clj", ".cljs", ".cljc", ".edn":
		return "clojure"
	case ".nix":
		return "nix"
	case ".dart":
		return "dart"
	case ".tf", ".tfvars":
		return "terraform"
	case ".prisma":
		return "prisma"
	case ".mongodb":
		return "mongodb"
	default:
		return "plaintext"
	}
}
