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
func (m *ServerManager) StartAll(ctx context.Context, rootDir string) error {
	m.mu.Lock()
	defer m.mu.Unlock()

	var started []*LSPClient
	for _, e := range m.entries {
		if len(e.command) == 0 {
			// Single-server mode: the client was pre-created by NewSingleServerManager
			// with serverPath/serverArgs set. Initialize it in-place.
			if e.client != nil && !e.client.IsInitialized() {
				logging.Log(logging.LevelDebug, fmt.Sprintf("ServerManager.StartAll: initializing pre-created client %s", e.client.serverPath))
				if err := e.client.Initialize(ctx, rootDir); err != nil {
					for _, c := range started {
						if shutErr := c.Shutdown(ctx); shutErr != nil {
							logging.Log(logging.LevelDebug, fmt.Sprintf("StartAll rollback shutdown: %v", shutErr))
						}
					}
					return fmt.Errorf("initialize pre-created client: %w", err)
				}
				started = append(started, e.client)
			}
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
			for _, c := range started {
				if shutErr := c.Shutdown(ctx); shutErr != nil {
					logging.Log(logging.LevelDebug, fmt.Sprintf("StartAll rollback shutdown: %v", shutErr))
				}
			}
			return fmt.Errorf("initialize server %s: %w", e.command[0], err)
		}
		e.client = client
		started = append(started, client)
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

// StartForLanguage starts (or restarts) the server whose languageID or extension
// set matches languageID, initialises it at rootDir, and returns the client.
// Returns an error if no server is configured for that language.
// In single-server mode (no command set) the one pre-created client is returned
// regardless of languageID — there is nothing else to choose from.
func (m *ServerManager) StartForLanguage(ctx context.Context, rootDir, languageID string) (*LSPClient, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	langLower := strings.ToLower(languageID)

	for _, e := range m.entries {
		// Single-server mode: command is nil; return the pre-created client.
		if len(e.command) == 0 {
			if e.client != nil && !e.client.IsInitialized() {
				if err := e.client.Initialize(ctx, rootDir); err != nil {
					return nil, fmt.Errorf("initialize server: %w", err)
				}
			}
			return e.client, nil
		}
		// Match by languageID field or by any extension in the set.
		if strings.ToLower(e.languageID) == langLower || e.extensions[langLower] {
			// Daemon mode: for languages that need sustained indexing.
			if NeedsDaemon(langLower) {
				// Close previous daemon connection (socket only; daemon stays alive).
				if e.client != nil {
					_ = e.client.Shutdown(ctx)
				}
				client, err := m.startOrConnectDaemon(ctx, rootDir, langLower, e.command, e.settings, e.initOptions)
				if err != nil {
					return nil, err
				}
				e.client = client
				return client, nil
			}

			// Direct mode: restart if already running.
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
	}
	return nil, fmt.Errorf("no server configured for language %q; check get_server_capabilities or reconfigure with the correct server binary", languageID)
}

// startOrConnectDaemon checks for an existing daemon and connects, or spawns a new one.
//
// A daemon that is already running keeps the settings it was started with;
// stop it (agent-lsp daemon-stop) for changed settings to take effect.
func (m *ServerManager) startOrConnectDaemon(ctx context.Context, rootDir, languageID string, command []string, settings map[string]any, initOptions any) (*LSPClient, error) {
	// Remove state for daemons whose processes died without cleanup.
	CleanupStaleDaemons()

	// Check for existing running daemon.
	info, err := FindRunningDaemon(rootDir, languageID)
	if err == nil && info != nil && info.Protocol != BrokerProtocol {
		// Started by an older agent-lsp: it lacks what this version relies on
		// (protocol 2 relays pushed diagnostics), so replace it.
		logging.Log(logging.LevelInfo, fmt.Sprintf("daemon: replacing %s daemon (PID %d) that speaks broker protocol %d, want %d", languageID, info.PID, info.Protocol, BrokerProtocol))
		if err := StopDaemon(rootDir, languageID); err != nil {
			logging.Log(logging.LevelWarning, fmt.Sprintf("daemon: stopping outdated daemon: %v", err))
		}
		waitForDaemonGone(rootDir, languageID, 5*time.Second)
		info, err = nil, nil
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
	if err := spawnDaemonProcess(rootDir, languageID, command, settings, initOptions); err != nil {
		return nil, fmt.Errorf("daemon: failed to spawn broker: %w", err)
	}

	// Wait for the daemon to start and create its socket. The timeout
	// is configurable via AGENT_LSP_BROKER_TIMEOUT_MS — see
	// brokerStartTimeout. Poll every 500ms (compromise between
	// responsiveness and CPU).
	const pollInterval = 500 * time.Millisecond
	deadline := time.Now().Add(brokerStartTimeout())
	var daemonInfo *DaemonInfo
	for time.Now().Before(deadline) {
		time.Sleep(pollInterval)
		daemonInfo, _ = FindRunningDaemon(rootDir, languageID)
		if daemonInfo != nil {
			break
		}
	}
	if daemonInfo == nil {
		return nil, fmt.Errorf("daemon: broker did not start within %s (override via AGENT_LSP_BROKER_TIMEOUT_MS)", brokerStartTimeout())
	}

	client, err := NewDaemonClient(daemonInfo)
	if err != nil {
		return nil, fmt.Errorf("daemon: failed to connect to new broker: %w", err)
	}
	return client, nil
}

// spawnDaemonProcess launches the daemon-broker as a detached subprocess.
// waitForDaemonGone waits until no daemon is registered for rootDir and
// languageID, or timeout passes.
func waitForDaemonGone(rootDir, languageID string, timeout time.Duration) {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if info, _ := FindRunningDaemon(rootDir, languageID); info == nil {
			return
		}
	}
}

func spawnDaemonProcess(rootDir, languageID string, command []string, settings map[string]any, initOptions any) error {
	// Find our own binary path.
	self, err := os.Executable()
	if err != nil {
		return err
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
		return fmt.Errorf("writing server settings for the daemon: %w", err)
	}
	if settingsFile != "" {
		args = append(args, "--settings-file="+settingsFile)
	}

	cmd := exec.Command(self, args...)
	// Capture stderr to disk so spawn failures are diagnosable. The
	// daemon broker is detached and writes nothing meaningful to
	// stdout, but it logs info/warnings to stderr — without capture
	// the parent saw silent failures.
	home, _ := os.UserHomeDir()
	logDir := filepath.Join(home, ".cache", "agent-lsp", "spawn-logs")
	_ = os.MkdirAll(logDir, 0755)
	logPath := filepath.Join(logDir, fmt.Sprintf("%s.log", strings.ReplaceAll(languageID, string(os.PathSeparator), "_")))
	if logFile, ferr := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644); ferr == nil {
		fmt.Fprintf(logFile, "\n=== spawn %s for %s @ %s ===\n", languageID, rootDir, time.Now().Format(time.RFC3339))
		cmd.Stderr = logFile
		cmd.Stdout = logFile
	} else {
		cmd.Stdout = nil
		cmd.Stderr = nil
	}
	// Detach: don't let the subprocess die with us.
	setSysProcAttr(cmd)

	return cmd.Start()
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
	case "ts", "tsx":
		return "typescript"
	case "js", "jsx":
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
	case "kt", "kts":
		return "kotlin"
	case "ml", "mli":
		return "ocaml"
	case "cl", "asd":
		return "lisp"
	default:
		return ext
	}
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
// Covers Go, TypeScript, JavaScript, Python, Rust, and common language server languages.
func LanguageIDFromPath(path string) string {
	ext := strings.ToLower(filepath.Ext(path))
	switch ext {
	case ".gleam":
		return "gleam"
	case ".go":
		return "go"
	case ".ts", ".tsx":
		return "typescript"
	case ".js", ".jsx":
		return "javascript"
	case ".py":
		return "python"
	case ".rs":
		return "rust"
	case ".cs":
		return "csharp"
	case ".hs", ".lhs":
		return "haskell"
	case ".rb":
		return "ruby"
	case ".kt", ".kts":
		return "kotlin"
	case ".ml", ".mli":
		return "ocaml"
	case ".c":
		return "c"
	case ".cpp", ".cc", ".cxx":
		return "cpp"
	case ".java":
		return "java"
	case ".luau":
		return "luau"
	case ".lua":
		return "lua"
	case ".sql":
		return "sql"
	case ".lisp", ".cl", ".asd":
		return "lisp"
	default:
		return "plaintext"
	}
}
