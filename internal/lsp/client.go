// client.go is the core LSP subprocess client. It manages the full lifecycle
// of a language server process: spawning, JSON-RPC 2.0 framing, request/response
// correlation via integer IDs, server-initiated request handling, diagnostic
// caching with subscriber notifications, workspace progress tracking ($/progress),
// and automatic file watching via fsnotify.
//
// The client is thread-safe. All public methods may be called concurrently.
// Internal state is protected by fine-grained mutexes (mu for process state,
// pendingMu for in-flight requests, diagMu for diagnostics, etc.).
//
// Lifecycle:
//  1. NewLSPClient creates an unstarted client.
//  2. Initialize spawns the subprocess, performs the LSP handshake,
//     stores server capabilities, and starts the auto-watcher.
//  3. Tool handlers call methods like GetReferences, GetDefinition, etc.
//  4. Shutdown sends shutdown+exit and stops the watcher.
//  5. Restart combines Shutdown + Initialize for server recovery.
//
// The readLoop goroutine dispatches all incoming messages: responses are
// matched to pending requests by ID; notifications (diagnostics, progress)
// are handled inline; server-initiated requests (workspace/configuration,
// workspace/applyEdit) are responded to immediately.
package lsp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
	"github.com/blackwell-systems/agent-lsp/internal/types"
	uripkg "github.com/blackwell-systems/agent-lsp/internal/uri"
	"github.com/fsnotify/fsnotify"
)

// Per-method request timeouts. Mirrors the TypeScript REQUEST_TIMEOUTS table
// in src/lspClient.ts for parity. References require full workspace indexing;
// initialize can be slow on cold-start JVM-based servers.
var requestTimeouts = map[string]time.Duration{
	"initialize":              300 * time.Second,
	"textDocument/references": 120 * time.Second,
	"textDocument/hover":      30 * time.Second,
	// The caller bounds these three; see haskell.go and lean.go.
	"textDocument/codeLens":             300 * time.Second,
	"textDocument/waitForDiagnostics":   300 * time.Second,
	"$/lean/waitForILeans":              leanIndexWait,
	"textDocument/completion":           30 * time.Second,
	"textDocument/codeAction":           30 * time.Second,
	"textDocument/definition":           30 * time.Second,
	"textDocument/documentSymbol":       30 * time.Second,
	"workspace/symbol":                  30 * time.Second,
	"textDocument/signatureHelp":        30 * time.Second,
	"textDocument/formatting":           30 * time.Second,
	"textDocument/rename":               30 * time.Second,
	"workspace/executeCommand":          30 * time.Second,
	"textDocument/declaration":          30 * time.Second,
	"textDocument/prepareRename":        30 * time.Second,
	"textDocument/prepareCallHierarchy": 30 * time.Second,
	"callHierarchy/incomingCalls":       60 * time.Second,
	"callHierarchy/outgoingCalls":       60 * time.Second,
	"textDocument/prepareTypeHierarchy": 30 * time.Second,
	"typeHierarchy/supertypes":          60 * time.Second,
	"typeHierarchy/subtypes":            60 * time.Second,
	"textDocument/inlayHint":            30 * time.Second,
	"textDocument/documentHighlight":    10 * time.Second,
	"textDocument/semanticTokens/range": 30 * time.Second,
	"textDocument/semanticTokens/full":  30 * time.Second,
	// Pull diagnostics get a deliberately short timeout: at least one server's
	// textDocument/diagnostic implementation currently hangs and can wedge the
	// server process itself (davalillo/mql-language-server#91), so the client
	// bounds the blast radius and treats a timeout as "no pull results". The
	// caller must never retry in a loop. (issue #43)
	"textDocument/diagnostic": 10 * time.Second,
}

const defaultTimeout = 30 * time.Second

func timeoutFor(method string) time.Duration {
	if d, ok := requestTimeouts[method]; ok {
		return d
	}
	return defaultTimeout
}

// jsonrpcMsg is a generic JSON-RPC 2.0 message.
// ID is json.RawMessage so it accepts both integer and string IDs per the
// JSON-RPC 2.0 spec (some servers, e.g. prisma-language-server, use strings).
type jsonrpcMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *jsonrpcError   `json:"error,omitempty"`
}

type jsonrpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// RPCError is a JSON-RPC error response returned by the server for an
// outstanding request. The Error() text is unchanged from the historical
// format, but the typed code lets callers distinguish specific server
// answers (for example a missing method) from transport failures.
type RPCError struct {
	Code    int
	Message string
}

func (e *RPCError) Error() string {
	return fmt.Sprintf("lsp error %d: %s", e.Code, e.Message)
}

// IsMethodNotFound reports whether err is the server's JSON-RPC -32601
// (method not found) response. A server may advertise a capability in
// initialize or via client/registerCapability without implementing the
// corresponding method; callers use this to fall back to an honest
// "unsupported" answer instead of failing the tool call.
func IsMethodNotFound(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == -32601
}

// pendingRequest holds the reply channel for an outgoing request.
type pendingRequest struct {
	ch  chan json.RawMessage
	err chan error
}

// docMeta holds per-document metadata needed for reopening.
type docMeta struct {
	filePath   string
	languageID string
	version    int
	// sentHash is the sha256 of the text last sent for the document, and
	// fromDisk whether that text matched the file on disk when it was sent.
	// A document whose text came from disk follows later changes to the
	// file (resyncOpenDocsFromDisk); one holding in-memory text (a
	// speculative session's edit) is left alone.
	sentHash [32]byte
	fromDisk bool
	// openedAt is when didOpen was last sent; Lean reads a file's imports then.
	openedAt time.Time
}

// LSPClient is the core LSP subprocess client. It spawns the LSP binary, handles
// Content-Length framing, request/response correlation, server-initiated requests,
// and workspace progress tracking. Thread-safe.
type LSPClient struct {
	// constructor params
	serverPath string
	serverArgs []string

	// workspace root (set during Initialize)
	rootDir string

	// settings answers workspace/configuration by section and initOptions is
	// sent as initializationOptions; both come from the server's config entry
	// (SetServerSettings) and are read-only once the client starts.
	settings    map[string]any
	initOptions any

	mu          sync.Mutex // guards cmd, initialized, socketConn, and other state
	writeMu     sync.Mutex // guards stdin writes only; separate from mu to prevent deadlock on pipe backpressure
	cmd         *exec.Cmd
	stdin       io.WriteCloser
	frameReader *FrameReader
	nextID      atomic.Int64

	// procDone is closed by the current subprocess's exit monitor once that
	// process has exited and the monitor has finished updating client state.
	// It is the only way to wait for the process: the monitor is the sole
	// caller of cmd.Wait (exec.Cmd.Wait must not be called concurrently).
	// Guarded by c.mu; replaced on every start().
	procDone chan struct{}

	initialized bool

	// exited is set to true by the process-exit monitor goroutine once the
	// subprocess has exited. Guarded by c.mu. Distinguishes an exited client
	// (stdin nulled because the process died) from one that was never started.
	// Reset by start() so a restarted client does not inherit it.
	exited bool
	// exitErr is why the subprocess exited, including the tail of its stderr;
	// requests sent after the exit return it. Guarded by c.mu.
	exitErr error

	// daemon mode fields
	isDaemon   bool        // true if connected to a daemon broker (not a direct subprocess)
	daemonInfo *DaemonInfo // metadata about the connected daemon
	socketConn net.Conn    // socket connection (Unix for daemon, TCP for passive; nil for subprocess)

	// passive mode: connected to an externally-managed language server via TCP
	isPassive bool

	// pending RPC requests
	pendingMu sync.Mutex
	pending   map[int]*pendingRequest

	// open documents
	openDocs map[string]docMeta // uri -> meta

	// diagnostics
	diagMu sync.RWMutex
	diags  map[string][]types.LSPDiagnostic
	// diagGen counts publishDiagnostics notifications per normalized URI and
	// diagVersion holds the document version the last one reported (absent
	// when the server sent none). WaitForDiagnosticsSettled uses them to tell
	// a publication that arrived during the wait, or that covers the edited
	// document version, from a cached or stale one. Guarded by diagMu.
	diagGen     map[string]uint64
	diagVersion map[string]int
	// republishesUnchanged is true when the server publishes diagnostics for
	// every document version, even when they did not change, so that a missing
	// publication means the edit has not been analysed. Only gopls is known to:
	// typescript-language-server, rust-analyzer and the Dart server stay silent
	// when a clean edit leaves the diagnostics as they were, and clangd skips a
	// version whose text matches one it already analysed. Set at construction.
	republishesUnchanged bool
	diagSubs             []types.DiagnosticUpdateCallback

	// interactive refactoring: while ExecuteCommandCapturingEdits runs, the
	// edits the server sends through workspace/applyEdit are collected in
	// capture instead of written. captureRunMu serializes captures.
	captureRunMu sync.Mutex
	captureMu    sync.Mutex
	capture      *editCapture

	// workspace readiness ($/progress)
	progressMu     sync.Mutex
	progressTokens map[any]struct{} // active begin tokens
	progressCond   *sync.Cond       // signalled when progressTokens becomes empty
	// staleProgress holds tokens that already made a readiness wait time out:
	// a token that never ends (a server bug or a hung task) would otherwise
	// cost every later find_references the full 60s wait. Later default waits
	// ignore them; a fresh begin or an end for the token clears it.
	staleProgress map[any]struct{}
	// seenProgress records that the server has sent at least one progress
	// begin. Guarded by progressMu.
	seenProgress bool

	// workspace scoping (generated config for large repos)
	scopeConfig  *ScopeConfig
	autoScope    bool     // whether auto-scoping is enabled
	currentScope []string // currently active scope paths (relative to rootDir)

	// persistent reference cache (SQLite, survives across sessions)
	refCache *SymbolRefCache

	// multi-signal warmup gate for servers that don't emit $/progress
	warmup *warmupState

	// workspaceLoaded is set to true after waitForWorkspaceReady completes
	// successfully (all $/progress tokens done). Once true, WaitForFileIndexed
	// becomes a no-op because the language server has already loaded all
	// packages and can answer any query immediately.
	workspaceLoaded atomic.Bool

	// server capabilities and identity (from initialize response)
	// initializedAt is when "initialized" was last sent; guarded by capsMu.
	// Servers register capabilities dynamically only after it.
	initializedAt    time.Time
	capsMu           sync.RWMutex
	capabilities     map[string]any
	serverName       string
	serverVersion    string
	workspaceFolders []workspaceFolder

	// Lean's reference index files as last reported to the server; see lean.go.
	leanIndexMu   sync.Mutex
	leanIndexSeen map[string]time.Time
	// Parsed import lines by file, guarded by leanIndexMu.
	leanImports map[string]leanFileImports

	// semantic token legend (from initialize response)
	legendMu        sync.RWMutex
	legendTypes     []string
	legendModifiers []string

	// stderr drain
	stderrBuf []byte
	stderrMu  sync.Mutex

	// auto-watcher: watches the workspace root and notifies the server
	// of file changes automatically, keeping the LSP index fresh.
	watcherMu     sync.Mutex // guards watcherStop, fileChangeCbs (C2: prevents data race)
	watcherStop   chan struct{}
	watcher       *fsnotify.Watcher // C1: held so addWatcherRoot can Add() new dirs
	fileChangeCbs []*fileChangeSub  // proactive notification callbacks

	// diagnosticsRelay, when set, receives every textDocument/publishDiagnostics
	// notification's raw params as they arrive. The daemon broker uses it to
	// pass pushed diagnostics on to the agent-lsp processes connected to it.
	// Atomic, so it can be set while the read loop is already running.
	diagnosticsRelay atomic.Pointer[func(params json.RawMessage)]
}

// NewLSPClient creates a new, unstarted LSP client.
func NewLSPClient(serverPath string, serverArgs []string) *LSPClient {
	c := &LSPClient{
		serverPath: serverPath,
		serverArgs: serverArgs,
		// gopls publishes for every document version, so a missing
		// publication means it has not caught up yet.
		republishesUnchanged: isGoplsPath(serverPath),
		pending:              make(map[int]*pendingRequest),
		openDocs:             make(map[string]docMeta),
		diags:                make(map[string][]types.LSPDiagnostic),
		progressTokens:       make(map[any]struct{}),
		capabilities:         make(map[string]any),
		warmup:               newWarmupState(),
	}
	c.nextID.Store(0)
	c.progressCond = sync.NewCond(&c.progressMu)
	return c
}

// SetServerSettings gives the client the settings it answers the server's
// workspace/configuration requests with (keyed by section, e.g.
// {"rust-analyzer": {...}}) and the initializationOptions it sends at
// initialize. Call before Initialize.
func (c *LSPClient) SetServerSettings(settings map[string]any, initOptions any) {
	c.settings = settings
	c.initOptions = initOptions
}

// NewDaemonClient creates an LSPClient connected to an existing daemon broker
// via Unix socket. Unlike NewLSPClient, it does NOT spawn a subprocess or call
// Initialize; the daemon already did that.
func NewDaemonClient(info *DaemonInfo) (*LSPClient, error) {
	conn, err := net.DialTimeout("unix", info.SocketPath, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to daemon socket: %w", err)
	}

	// Daemon clients assume all capabilities are available. The daemon's language
	// server already advertised its capabilities during initialize; we trust that
	// any tool call routed to a daemon client is valid. This avoids needing a
	// capability exchange protocol over the socket.
	allCaps := map[string]any{
		"referencesProvider":         true,
		"hoverProvider":              true,
		"definitionProvider":         true,
		"typeDefinitionProvider":     true,
		"declarationProvider":        true,
		"implementationProvider":     true,
		"documentSymbolProvider":     true,
		"workspaceSymbolProvider":    true,
		"completionProvider":         true,
		"signatureHelpProvider":      true,
		"codeActionProvider":         true,
		"renameProvider":             true,
		"documentFormattingProvider": true,
		"documentHighlightProvider":  true,
		"callHierarchyProvider":      true,
		"semanticTokensProvider":     true,
		"inlayHintProvider":          true,
	}

	c := &LSPClient{
		rootDir:        info.RootDir,
		pending:        make(map[int]*pendingRequest),
		openDocs:       make(map[string]docMeta),
		diags:          make(map[string][]types.LSPDiagnostic),
		progressTokens: make(map[any]struct{}),
		capabilities:   allCaps,
		warmup:         newWarmupState(),
		isDaemon:       true,
		daemonInfo:     info,
		socketConn:     conn,
		initialized:    true, // daemon already initialized the LSP server
		stdin:          conn, // write to the socket
		frameReader:    NewFrameReader(conn),
	}
	c.nextID.Store(0)
	c.progressCond = sync.NewCond(&c.progressMu)

	// If daemon reports ready, mark warmup as complete.
	if info.Ready {
		c.workspaceLoaded.Store(true)
		c.warmup.MarkReady()
	}

	// Start reading responses from the socket.
	go c.readLoop(c.frameReader)

	// Use the server's real capabilities, which the broker reports. The list
	// above is a fallback: it leaves out diagnosticProvider, so with it a
	// server that serves diagnostics only by pull (typescript-go, #88) was
	// never asked for them.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if raw, err := c.sendRequest(ctx, brokerCapabilitiesMethod, nil); err == nil {
		var caps map[string]any
		if json.Unmarshal(raw, &caps) == nil && len(caps) > 0 {
			c.capsMu.Lock()
			c.capabilities = caps
			c.capsMu.Unlock()
		}
	} else {
		logging.Log(logging.LevelDebug, fmt.Sprintf("daemon: server capabilities unavailable, assuming all: %v", err))
	}

	return c, nil
}

// brokerCapabilitiesMethod is answered by the daemon broker itself with the
// language server's capabilities; it is never forwarded to the server.
const brokerCapabilitiesMethod = "agentLsp/serverCapabilities"

// NewPassiveClient creates an LSPClient connected to an already-running
// language server via TCP. Unlike NewLSPClient, it does not spawn a subprocess.
// Unlike NewDaemonClient, it performs a real Initialize handshake to discover
// the server's capabilities. Use this when the IDE already has a language
// server running (e.g., gopls -listen=:9999).
func NewPassiveClient(addr string) (*LSPClient, error) {
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to language server at %s: %w", addr, err)
	}

	c := &LSPClient{
		pending:        make(map[int]*pendingRequest),
		openDocs:       make(map[string]docMeta),
		diags:          make(map[string][]types.LSPDiagnostic),
		progressTokens: make(map[any]struct{}),
		capabilities:   make(map[string]any),
		warmup:         newWarmupState(),
		isPassive:      true,
		socketConn:     conn,
		stdin:          conn,
		frameReader:    NewFrameReader(conn),
	}
	c.nextID.Store(0)
	c.progressCond = sync.NewCond(&c.progressMu)

	go c.readLoop(c.frameReader)

	return c, nil
}

// IsPassive returns true if this client is connected to an external language
// server via TCP (passive mode). The server is not owned by agent-lsp and
// will not be killed on shutdown.
func (c *LSPClient) IsPassive() bool {
	return c.isPassive
}

// IsDaemon returns true if this client is connected to a daemon broker.
func (c *LSPClient) IsDaemon() bool {
	return c.isDaemon
}

// DaemonInfo returns the daemon metadata, or nil if not in daemon mode.
func (c *LSPClient) GetDaemonInfo() *DaemonInfo {
	return c.daemonInfo
}

// start spawns the subprocess and begins reading responses.
func (c *LSPClient) start() error {
	args := c.serverArgs
	env := removeEnv(os.Environ(), "GOWORK")

	// jdtls needs JDK 21+ to run, but Gradle needs JAVA_HOME to point to
	// a JDK matching the project's toolchain requirement. Use --java-executable
	// to run jdtls on JDK 21 while setting JAVA_HOME to the lowest detected
	// JDK for Gradle's toolchain resolver.
	if c.isJDTLS() {
		runtimes := detectJavaRuntimes()
		if jdk21 := findJDKAtLeast(runtimes, 21); jdk21 != "" {
			args = append([]string{"--java-executable", filepath.Join(jdk21, "bin", "java")}, args...)
		}
		if lowest := lowestJDKPath(runtimes); lowest != "" {
			env = append(removeEnv(env, "JAVA_HOME"), "JAVA_HOME="+lowest)
		}
	}

	cmd := exec.Command(c.serverPath, args...)
	cmd.Env = env
	// Set the working directory to the project root. This is critical for jdtls,
	// which hashes os.getcwd() to compute its workspace data directory. Without
	// this, the data directory is keyed to the wrong path and the Gradle/Maven
	// import never starts.
	if c.rootDir != "" {
		cmd.Dir = c.rootDir
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("stdout pipe: %w", err)
	}
	// stderr goes through a writer rather than a pipe: cmd.Wait then finishes
	// copying it before returning, so the exit error can carry the server's
	// last words (a pipe is closed by Wait and could lose them). WaitDelay
	// bounds Wait if a child process keeps stderr open after the server exits.
	cmd.Stderr = stderrTail{c}
	cmd.WaitDelay = 2 * time.Second

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start process: %w", err)
	}

	logging.Log(logging.LevelInfo, fmt.Sprintf("LSP server started: %s (PID %d)", c.serverPath, cmd.Process.Pid))

	fr := NewFrameReader(stdout)
	done := make(chan struct{})
	c.mu.Lock()
	c.cmd = cmd
	c.stdin = stdin
	c.frameReader = fr
	c.procDone = done
	c.exited = false
	c.exitErr = nil
	c.mu.Unlock()

	go c.readLoop(fr)

	// Monitor process exit. This goroutine belongs to this process only: after
	// a Restart the client fields describe a newer process, and touching them
	// here cut the new server's stdin and rejected its pending initialize
	// request ("lsp process exited"), which made restart_lsp_server flaky.
	startTime := time.Now()
	go func() {
		// Close done last, after any state update, so Shutdown (and therefore
		// Restart) cannot start a new process while this goroutine still runs.
		defer close(done)
		err := cmd.Wait()
		uptime := time.Since(startTime).Round(time.Second)
		exitErr := errors.New("lsp process exited")
		if err != nil {
			exitErr = fmt.Errorf("lsp process exited: %w", err)
			// Include what the server printed last: "exit status 1" alone
			// tells the caller nothing about why it failed to start.
			if tail := c.stderrSummary(); tail != "" {
				exitErr = fmt.Errorf("%w; server stderr: %s", exitErr, tail)
			}
			if hint := startFailureHint(c.stderrText()); hint != "" {
				exitErr = fmt.Errorf("%w. %s", exitErr, hint)
			}
		}
		c.mu.Lock()
		current := c.cmd == cmd
		if current {
			c.initialized = false
			c.exited = true
			c.exitErr = exitErr
			// Null out stdin so later writeRaw calls return a clear "process has
			// exited" error instead of writing to a closed pipe. Do not Close it
			// here: the process already exited (pipe is closed) and Shutdown may
			// also close it, so nulling the reference avoids a double-close race.
			c.stdin = nil
		}
		c.mu.Unlock()
		if current {
			c.rejectPending(exitErr)
		}
		if err != nil {
			c.stderrMu.Lock()
			buf := string(c.stderrBuf)
			c.stderrMu.Unlock()
			logging.Log(logging.LevelError, fmt.Sprintf("LSP server %s (PID %d) exited with error after %s. Last stderr:\n%s", c.serverPath, cmd.Process.Pid, uptime, buf))
		} else {
			logging.Log(logging.LevelInfo, fmt.Sprintf("LSP server %s (PID %d) exited cleanly after %s", c.serverPath, cmd.Process.Pid, uptime))
		}
	}()

	return nil
}

// stderrTail is the server process's stderr: it keeps the last 4KB and logs
// each chunk at debug level.
type stderrTail struct{ c *LSPClient }

func (w stderrTail) Write(p []byte) (int, error) {
	w.c.stderrMu.Lock()
	w.c.stderrBuf = append(w.c.stderrBuf, p...)
	if len(w.c.stderrBuf) > 4096 {
		w.c.stderrBuf = w.c.stderrBuf[len(w.c.stderrBuf)-4096:]
	}
	w.c.stderrMu.Unlock()
	logging.Log(logging.LevelDebug, "LSP stderr: "+string(p))
	return len(p), nil
}

// stderrText returns everything kept of the server's stderr.
func (c *LSPClient) stderrText() string {
	c.stderrMu.Lock()
	defer c.stderrMu.Unlock()
	return string(c.stderrBuf)
}

// startFailureHint recognises server failures with a known fix and says what
// to do, or returns "".
func startFailureHint(stderr string) string {
	switch {
	case strings.Contains(stderr, "`rust-analyzer` is unavailable for the active toolchain"):
		// The rust-analyzer on PATH is rustup's proxy and the component is not
		// installed; rustup then falls back to the proxy itself and stops
		// with "infinite recursion detected".
		return "rust-analyzer is not installed for the active Rust toolchain (the rust-analyzer on PATH is rustup's proxy); install it with: rustup component add rust-analyzer"
	}
	return ""
}

// stderrSummary returns the last lines the server wrote to stderr, at most
// about 800 bytes, on one line, for an error message.
func (c *LSPClient) stderrSummary() string {
	c.stderrMu.Lock()
	tail := strings.TrimSpace(string(c.stderrBuf))
	c.stderrMu.Unlock()
	if tail == "" {
		return ""
	}
	lines := strings.Split(tail, "\n")
	// A Java stack trace ends in "at ..." frames; the line that names the
	// exception comes first. Keep it, then the last lines.
	var cause string
	for _, l := range lines {
		if t := strings.TrimSpace(l); !strings.HasPrefix(t, "at ") &&
			(strings.Contains(t, "Exception") || strings.Contains(t, "Error") || strings.HasPrefix(strings.ToLower(t), "error")) {
			cause = t
			break
		}
	}
	// Drop repeated lines, keeping the last occurrence of each: a server that
	// loops (rustup's proxy falling back to itself, #91) prints the same two
	// lines over and over, which would crowd out the line that explains it.
	seen := make(map[string]bool, len(lines))
	var unique []string
	for i := len(lines) - 1; i >= 0; i-- {
		t := strings.TrimSpace(lines[i])
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		unique = append([]string{t}, unique...)
	}
	lines = unique
	if len(lines) > 6 {
		lines = lines[len(lines)-6:]
	}
	out := strings.Join(lines, " | ")
	if cause != "" && !strings.Contains(out, cause) {
		out = cause + " | ... | " + out
	}
	if len(out) > 800 {
		out = "..." + out[len(out)-800:]
	}
	return out
}

// readLoop reads and dispatches all incoming messages.
func (c *LSPClient) readLoop(fr *FrameReader) {
	defer func() {
		if r := recover(); r != nil {
			logging.Log(logging.LevelError, fmt.Sprintf("readLoop panic: %v\n%s", r, debug.Stack()))
		}
	}()
	// fr is this loop's own reader. Re-reading c.frameReader on each iteration
	// let a previous process's loop switch to a restarted server's reader and
	// consume its messages concurrently with the new loop (FrameReader is not
	// safe for concurrent use), so responses went missing and requests timed out.
	for {
		raw, err := fr.ReadMessage()
		if err != nil {
			if err != io.EOF {
				logging.Log(logging.LevelDebug, "LSP read loop ended: "+err.Error())
			}
			if c.isDaemon || c.isPassive {
				c.socketClosed(fr, err)
			}
			return
		}
		c.mu.Lock()
		current := c.frameReader == fr
		c.mu.Unlock()
		if !current {
			return // a restart replaced this connection; drop its late messages
		}
		c.dispatch(raw)
	}
}

// socketClosed handles the end of a daemon or passive client's connection. A
// process client has an exit monitor for this; a socket client had nothing,
// so a request pending when the broker died waited out its whole timeout
// (30s, or 120s for references), the client stayed initialized, and later
// calls failed with a raw broken pipe. The client is marked exited with a
// reason that says to reconnect, and pending requests fail at once.
func (c *LSPClient) socketClosed(fr *FrameReader, readErr error) {
	c.mu.Lock()
	if c.frameReader != fr {
		c.mu.Unlock()
		return
	}
	reason := "the connection to the language server closed"
	if c.isDaemon {
		reason = "the connection to the agent-lsp daemon closed (the daemon may have exited)"
	}
	if readErr != nil && readErr != io.EOF {
		reason += ": " + readErr.Error()
	}
	exitErr := fmt.Errorf("%s; call start_lsp to reconnect", reason)
	c.initialized = false
	c.exited = true
	c.exitErr = exitErr
	c.stdin = nil
	c.mu.Unlock()
	c.rejectPending(exitErr)
}

// dispatch decodes and routes one incoming message.
func (c *LSPClient) dispatch(raw []byte) {
	var msg jsonrpcMsg
	if err := json.Unmarshal(raw, &msg); err != nil {
		logging.Log(logging.LevelDebug, "LSP dispatch parse error: "+err.Error())
		return
	}

	// Response to one of our requests (we always send integer IDs).
	if msg.ID != nil && msg.Method == "" {
		var intID int
		if err := json.Unmarshal(msg.ID, &intID); err == nil {
			c.pendingMu.Lock()
			req, ok := c.pending[intID]
			if ok {
				delete(c.pending, intID)
			}
			c.pendingMu.Unlock()
			if ok {
				if msg.Error != nil {
					req.err <- &RPCError{Code: msg.Error.Code, Message: msg.Error.Message}
				} else {
					req.ch <- msg.Result
				}
				return
			}
		}
		// ID present but not an integer we sent — fall through to handle as
		// a server-initiated request (some servers use string IDs).
	}

	// Notification or server-initiated request.
	switch msg.Method {
	case "textDocument/publishDiagnostics":
		c.handlePublishDiagnostics(msg.Params)
		if relay := c.diagnosticsRelay.Load(); relay != nil {
			(*relay)(msg.Params)
		}
	case "$/progress":
		c.handleProgress(msg.Params)
	case "window/workDoneProgress/create":
		// Pre-register token; respond null.
		var p struct {
			Token any `json:"token"`
		}
		if err := json.Unmarshal(msg.Params, &p); err == nil && p.Token != nil {
			c.progressMu.Lock()
			c.progressTokens[p.Token] = struct{}{}
			c.progressMu.Unlock()
		}
		if msg.ID != nil {
			c.sendResponse(msg.ID, nil)
		}
	case "window/logMessage":
		var p struct {
			Type    int    `json:"type"`
			Message string `json:"message"`
		}
		if err := json.Unmarshal(msg.Params, &p); err == nil && p.Type <= 2 {
			// Type 1 = Error, 2 = Warning. Log these so import failures are visible.
			logging.Log(logging.LevelInfo, fmt.Sprintf("LSP server [%s]: %s", c.serverPath, p.Message))
		}
	case "workspace/configuration":
		// Respond with an array of empty objects (one per requested item).
		// Using {} instead of null is critical for servers like jdtls that
		// interpret null as "no configuration available" and skip project
		// import, while {} means "use defaults" and triggers Maven/Gradle
		// import with default settings.
		if msg.ID != nil {
			var p struct {
				Items []struct {
					Section string `json:"section"`
				} `json:"items"`
			}
			if err := json.Unmarshal(msg.Params, &p); err != nil {
				logging.Log(logging.LevelDebug, fmt.Sprintf("workspace/configuration: unmarshal params: %v", err))
			}
			results := make([]any, len(p.Items))
			for i, item := range p.Items {
				results[i] = c.configurationSection(item.Section)
			}
			c.sendResponse(msg.ID, results)
		}
	case "workspace/applyEdit":
		// Apply the workspace edit and respond with ApplyWorkspaceEditResult.
		// Per LSP spec: respond applied=false with failureReason on error.
		if msg.ID != nil {
			var p struct {
				Edit any `json:"edit"`
			}
			var applyErr error
			if err := json.Unmarshal(msg.Params, &p); err == nil && p.Edit != nil && c.captureEdit(p.Edit) {
				// Collected for the command that is running; the caller
				// previews or applies it (ExecuteCommandCapturingEdits).
			} else if err == nil && p.Edit != nil {
				// Fresh context: readLoop has no per-request context (it processes
				// server-initiated requests outside any client call). context.Background()
				// is intentional — consistent with H4 pattern in server.go.
				applyCtx, applyCancel := context.WithTimeout(context.Background(), defaultTimeout)
				applyErr = c.ApplyWorkspaceEdit(applyCtx, p.Edit)
				applyCancel()
			}
			result := map[string]any{"applied": applyErr == nil}
			if applyErr != nil {
				result["failureReason"] = applyErr.Error()
			}
			c.sendResponse(msg.ID, result)
		}
	case "client/registerCapability":
		// Dynamic capability registration (LSP §3.7.2). Servers like jdtls
		// register document-level providers (documentSymbol, definition,
		// references, hover) lazily after workspace import completes.
		var reg struct {
			Registrations []struct {
				Method          string          `json:"method"`
				RegisterOptions json.RawMessage `json:"registerOptions"`
			} `json:"registrations"`
		}
		if err := json.Unmarshal(msg.Params, &reg); err == nil {
			c.capsMu.Lock()
			for _, r := range reg.Registrations {
				// Map LSP method to capability key (e.g. "textDocument/documentSymbol" → "documentSymbolProvider")
				capKey := methodToCapabilityKey(r.Method)
				if capKey != "" {
					existing := c.capabilities[capKey]
					c.capabilities[capKey] = mergeRegisteredCapability(existing, capKey, r.RegisterOptions)
					// Log whether the registration merged options, kept an existing
					// options object, or simply set the capability to true. (issue #37)
					action := "set-true"
					trimmed := strings.TrimSpace(string(r.RegisterOptions))
					if trimmed != "" && trimmed != "null" {
						action = "merged"
					} else if _, ok := existing.(map[string]any); ok {
						action = "kept"
					}
					logging.Log(logging.LevelDebug, fmt.Sprintf("dynamic capability registered: %s → %s (%s)", r.Method, capKey, action))
				}
			}
			c.capsMu.Unlock()
		}
		if msg.ID != nil {
			c.sendResponse(msg.ID, nil)
		}
	default:
		// Unknown server request — respond null to unblock.
		if msg.ID != nil {
			c.sendResponse(msg.ID, nil)
		}
	}
}

// configurationSection answers one workspace/configuration item: the
// configured settings at section (a dotted path into them; "" is all of
// them), laid over agent-lsp's own default for that section, or the default
// alone, or {} ("use defaults").
func (c *LSPClient) configurationSection(section string) any {
	def, hasDefault := serverSectionDefaults[section]
	if v, ok := settingsAt(c.settings, section); ok {
		if hasDefault {
			return mergeSettings(def, v)
		}
		return v
	}
	if hasDefault {
		return def
	}
	return map[string]any{}
}

// settingsAt walks a dotted section ("rust-analyzer.check") into settings.
// The empty section is the whole object (when there is one).
func settingsAt(settings map[string]any, section string) (any, bool) {
	if len(settings) == 0 {
		return nil, false
	}
	if section == "" {
		return settings, true
	}
	// A key may itself hold dots ("rust-analyzer.check" written flat):
	// it wins over the nested path.
	if v, ok := settings[section]; ok {
		return v, true
	}
	var cur any = settings
	for _, part := range strings.Split(section, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return nil, false
		}
		if cur, ok = m[part]; !ok {
			return nil, false
		}
	}
	return cur, true
}

// mergeSettings lays over onto base: objects merge key by key (recursively),
// anything else in over replaces base. Neither argument is modified.
func mergeSettings(base, over any) any {
	bm, bok := base.(map[string]any)
	om, ook := over.(map[string]any)
	if !bok || !ook {
		return over
	}
	out := make(map[string]any, len(bm)+len(om))
	for k, v := range bm {
		out[k] = v
	}
	for k, v := range om {
		if prev, ok := out[k]; ok {
			out[k] = mergeSettings(prev, v)
		} else {
			out[k] = v
		}
	}
	return out
}

// serverSectionDefaults answers workspace/configuration for sections whose
// server needs a setting an agent cannot give interactively. Each section is
// read only by its own server.
//
// "metals": Metals asks the editor whether to import the build and, without
// an answer (agent-lsp has no one to click it), never imports it, so it only
// answers from a fallback compiler without the project's build. Importing on
// first open is what an agent wants.
var serverSectionDefaults = map[string]any{
	"metals": map[string]any{"autoImportBuilds": "initial"},
}

// sendResponse sends a JSON-RPC response for a server-initiated request.
// id is echoed back verbatim as json.RawMessage, preserving the original type
// (integer or string) as required by JSON-RPC 2.0.
func (c *LSPClient) sendResponse(id json.RawMessage, result any) {
	resp := map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"result":  result,
	}
	body, err := json.Marshal(resp)
	if err != nil {
		return
	}
	c.writeRaw(body)
}

// handlePublishDiagnostics processes textDocument/publishDiagnostics notifications.
func (c *LSPClient) handlePublishDiagnostics(params json.RawMessage) {
	var p struct {
		URI         string                `json:"uri"`
		Version     *int                  `json:"version"`
		Diagnostics []types.LSPDiagnostic `json:"diagnostics"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}

	// Notify warmup gate that diagnostics have arrived.
	c.warmup.NotifyDiagnostic()

	key := NormalizeFileURI(p.URI)
	c.diagMu.Lock()
	c.diags[key] = p.Diagnostics
	if c.diagGen == nil {
		c.diagGen = make(map[string]uint64)
		c.diagVersion = make(map[string]int)
	}
	c.diagGen[key]++
	if p.Version != nil {
		c.diagVersion[key] = *p.Version
	} else {
		delete(c.diagVersion, key)
	}
	subs := make([]types.DiagnosticUpdateCallback, len(c.diagSubs))
	copy(subs, c.diagSubs)
	c.diagMu.Unlock()

	for _, cb := range subs {
		cb(p.URI, p.Diagnostics)
	}
}

// handleProgress processes $/progress notifications.
func (c *LSPClient) handleProgress(params json.RawMessage) {
	var p struct {
		Token any `json:"token"`
		Value struct {
			Kind string `json:"kind"`
		} `json:"value"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		return
	}
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	switch p.Value.Kind {
	case "begin":
		c.progressTokens[p.Token] = struct{}{}
		delete(c.staleProgress, p.Token)
		if !c.seenProgress {
			// The server's first progress is its initial load. A readiness
			// wait that ran before it began (servers such as rust-analyzer and
			// jdtls start a few hundred milliseconds after initialize) saw no
			// progress and marked the workspace loaded; undo that, so tools
			// wait for the load and indexed is not reported true while the
			// server is still indexing.
			c.seenProgress = true
			c.workspaceLoaded.Store(false)
		}
	case "report":
		logging.Log(logging.LevelDebug, fmt.Sprintf("$/progress report token=%v", p.Token))
	case "end":
		delete(c.progressTokens, p.Token)
		delete(c.staleProgress, p.Token)
		if c.pendingProgressLocked(true) == 0 {
			c.progressCond.Broadcast()
		}
	}
}

// pendingProgressLocked counts the active progress tokens a readiness wait
// should block on: all of them, or with skipStale only those that have not
// already made a wait time out. The caller holds progressMu.
func (c *LSPClient) pendingProgressLocked(skipStale bool) int {
	if !skipStale {
		return len(c.progressTokens)
	}
	n := 0
	for tok := range c.progressTokens {
		if _, stale := c.staleProgress[tok]; !stale {
			n++
		}
	}
	return n
}

// HasActiveProgress reports whether the server currently has open $/progress
// work-done tokens, i.e. background work (indexing, cache priming, cargo check)
// is still running. Used to gauge whether a "no diagnostics" result can be
// trusted: while progress is active, the absence of errors may just mean the
// analysis has not finished. Returns false for servers that emit no progress.
func (c *LSPClient) HasActiveProgress() bool {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	return len(c.progressTokens) > 0
}

// defaultReadinessWait caps the readiness wait that queries run before talking
// to the server. A variable so tests can shorten it.
var defaultReadinessWait = 60 * time.Second

// waitForWorkspaceReady blocks until activeProgressTokens is empty or 60s
// elapses. Uses a condition variable so handleProgress can signal immediately.
// A timer goroutine guarantees the deadline fires even if gopls never emits
// a matching "end" progress token (preventing an indefinite block).
func (c *LSPClient) waitForWorkspaceReady(ctx context.Context) {
	c.waitForProgress(ctx, defaultReadinessWait, true)
	// A wait cut short by the caller's context leaves its tokens active and
	// not marked stale, so marking the workspace loaded here made
	// IsWorkspaceLoaded report true while indexing went on.
	if ctx.Err() == nil {
		c.workspaceLoaded.Store(true)
	}
}

// ensureWorkspaceReady is a fast-path check: if the workspace is already loaded,
// returns immediately (atomic bool). Otherwise blocks up to 60s for indexing.
// Call at the top of every query method to prevent -32001 errors.
func (c *LSPClient) ensureWorkspaceReady(ctx context.Context) {
	if !c.workspaceLoaded.Load() {
		c.waitForWorkspaceReady(ctx)
	}
}

// WaitForWorkspaceReadyTimeout blocks until all active $/progress tokens are
// done or the given timeout elapses. Use this when the default 60s cap is
// insufficient (e.g. jdtls Maven workspace indexing).
//
// If no progress tokens are active yet, waits up to 10 seconds for the first
// $/progress begin to arrive. Servers like jdtls emit progress tokens
// asynchronously after initialize — without this grace period, the wait
// returns immediately before indexing has even started.
//
// It waits on every active token, including ones an earlier default wait gave
// up on: callers that pass a long timeout (the jdtls import, start_lsp's
// ready_timeout_seconds, the daemon) mean to wait for a long-running load.
//
// It reports whether indexing finished (no progress token left active) rather
// than the wait running out or ctx ending, and marks the workspace loaded when
// it did.
func (c *LSPClient) WaitForWorkspaceReadyTimeout(ctx context.Context, timeout time.Duration) bool {
	done := c.waitForProgress(ctx, timeout, false)
	if done {
		c.workspaceLoaded.Store(true)
	}
	return done
}

// waitForProgress implements the readiness waits. With skipStale, tokens that
// already made a wait time out are ignored, and a wait that times out marks
// the tokens still active as stale, so a token that never ends is waited on
// once rather than on every call.
func (c *LSPClient) waitForProgress(ctx context.Context, timeout time.Duration, skipStale bool) (finished bool) {
	c.progressMu.Lock()
	defer c.progressMu.Unlock()
	// finished: the wait ended with no (non-stale) token active and ctx
	// intact, rather than running out.
	defer func() { finished = ctx.Err() == nil && c.pendingProgressLocked(skipStale) == 0 }()

	// Grace period: if no progress tokens yet and caller requested an extended
	// wait (>60s), wait briefly for the first token. Avoids 10s delay for
	// default-timeout callers (GetReferences, etc.) on servers that never emit progress.
	if c.pendingProgressLocked(skipStale) == 0 && timeout > 60*time.Second {
		grace := make(chan struct{})
		go func() {
			select {
			case <-time.After(10 * time.Second):
				c.progressCond.Broadcast()
			case <-ctx.Done():
				c.progressCond.Broadcast()
			case <-grace:
			}
		}()
		graceDeadline := time.Now().Add(10 * time.Second)
		for c.pendingProgressLocked(skipStale) == 0 {
			if time.Now().After(graceDeadline) || ctx.Err() != nil {
				close(grace)
				return
			}
			c.progressCond.Wait()
		}
		close(grace)
	}

	// Guarantee a wakeup at the deadline so the cond var doesn't block forever
	// if the server emits a begin token without a corresponding end token. The
	// deadline is fixed before the timer starts: a timer started first could
	// fire just before the deadline, and the loop would wait again with
	// nothing left to wake it.
	deadline := time.Now().Add(timeout)
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-time.After(time.Until(deadline) + time.Millisecond):
			c.progressCond.Broadcast()
		case <-ctx.Done():
			c.progressCond.Broadcast()
		case <-done:
		}
	}()

	for c.pendingProgressLocked(skipStale) > 0 {
		if ctx.Err() != nil {
			return
		}
		if time.Now().After(deadline) {
			if skipStale {
				if c.staleProgress == nil {
					c.staleProgress = make(map[any]struct{})
				}
				for tok := range c.progressTokens {
					c.staleProgress[tok] = struct{}{}
				}
				logging.Log(logging.LevelWarning, fmt.Sprintf("readiness wait timed out after %s with %d progress token(s) still active; later waits will not block on them", timeout, len(c.progressTokens)))
			}
			return
		}
		c.progressCond.Wait()
	}
	return // finished is set by the deferred check
}

// rejectPending rejects all pending requests with the given error.
func (c *LSPClient) rejectPending(err error) {
	c.pendingMu.Lock()
	defer c.pendingMu.Unlock()
	for id, req := range c.pending {
		req.err <- err
		delete(c.pending, id)
	}
}

// writeRaw writes a framed message to stdin.
func (c *LSPClient) writeRaw(body []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	c.mu.Lock()
	w := c.stdin
	exited, exitErr := c.exited, c.exitErr
	c.mu.Unlock()
	if w == nil {
		if exited {
			// Say why it exited (with the server's stderr), not only that it
			// did: a server that dies before the first request lands here.
			if exitErr != nil {
				return fmt.Errorf("LSP process has exited: %w", exitErr)
			}
			return fmt.Errorf("LSP process has exited")
		}
		return fmt.Errorf("LSP client not started")
	}
	_, err := w.Write(EncodeMessage(body))
	if err != nil {
		// A broken pipe usually means the server just died: wait briefly for
		// the exit monitor and report why it exited (with its stderr) rather
		// than the bare write error.
		c.mu.Lock()
		done := c.procDone
		c.mu.Unlock()
		if done != nil {
			select {
			case <-done:
				c.mu.Lock()
				exitErr := c.exitErr
				c.mu.Unlock()
				if exitErr != nil {
					return fmt.Errorf("LSP process has exited: %w", exitErr)
				}
			case <-time.After(3 * time.Second):
			}
		}
		return fmt.Errorf("writeRaw: %w", err)
	}
	return nil
}

// SendRequest sends a JSON-RPC request and waits for the response.
// This is the low-level method that skips capability checks and indexing waits.
// Use the typed methods (GetReferences, GetInfoOnLocation, etc.) for normal
// usage. SendRequest is useful for batch/measurement scenarios where the
// workspace is already indexed.
func (c *LSPClient) SendRequest(ctx context.Context, method string, params any) (json.RawMessage, error) {
	return c.sendRequest(ctx, method, params)
}

// isRetriggerable reports whether err is a server answer that the LSP spec
// says the client should simply send again: ContentModified (-32801), which
// servers return while the document or project is still changing under the
// request (rust-analyzer answers hover this way while it loads the project),
// and ServerCancelled (-32802).
func isRetriggerable(err error) bool {
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) {
		return false
	}
	if rpcErr.Code == -32801 || rpcErr.Code == -32802 {
		return true
	}
	return isNotYetChecked(err)
}

// isNotYetChecked reports FsAutoComplete's answer for a file it has not
// type-checked yet (right after startup, while it loads the projects): an
// internal error instead of ContentModified, meaning the same "send again
// shortly". A cold project's first check takes longer than the usual retry
// budget, so sendRequest keeps retrying it for up to notYetCheckedBudget.
func isNotYetChecked(err error) bool {
	var rpcErr *RPCError
	return errors.As(err, &rpcErr) && rpcErr.Code == -32603 && strings.Contains(rpcErr.Message, "No check results found")
}

// notYetCheckedBudget bounds the retries of a not-yet-checked answer.
var notYetCheckedBudget = 30 * time.Second

// retriggerDelays is how long sendRequest waits before each retry of a
// retriggerable answer: about six seconds in all.
var retriggerDelays = []time.Duration{
	200 * time.Millisecond, 400 * time.Millisecond, 800 * time.Millisecond,
	1600 * time.Millisecond, 3200 * time.Millisecond,
}

// sendRequest sends a JSON-RPC request and waits for the response. A
// retriggerable answer (see isRetriggerable) is retried with backoff, so a
// query that arrives while the server is still loading is answered instead of
// failing or coming back empty. workspace/executeCommand is never retried,
// since a command may have side effects.
func (c *LSPClient) sendRequest(ctx context.Context, method string, params any) (json.RawMessage, error) {
	result, err := c.sendRequestOnce(ctx, method, params)
	if method == "workspace/executeCommand" {
		return result, err
	}
	start := time.Now()
	for _, delay := range retriggerDelays {
		if !isRetriggerable(err) {
			break
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(delay):
		}
		result, err = c.sendRequestOnce(ctx, method, params)
	}
	for isNotYetChecked(err) && time.Since(start) < notYetCheckedBudget {
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(2 * time.Second):
		}
		result, err = c.sendRequestOnce(ctx, method, params)
	}
	return result, err
}

// sendRequestOnce sends a JSON-RPC request once and waits for the response.
func (c *LSPClient) sendRequestOnce(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := int(c.nextID.Add(1))

	p, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	idJSON, _ := json.Marshal(id)
	msg := jsonrpcMsg{
		JSONRPC: "2.0",
		ID:      idJSON,
		Method:  method,
		Params:  p,
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return nil, err
	}

	ch := make(chan json.RawMessage, 1)
	errCh := make(chan error, 1)

	c.pendingMu.Lock()
	c.pending[id] = &pendingRequest{ch: ch, err: errCh}
	c.pendingMu.Unlock()

	if err := c.writeRaw(body); err != nil {
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, err
	}

	timeout := timeoutFor(method)
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	select {
	case result := <-ch:
		return result, nil
	case err := <-errCh:
		return nil, err
	case <-timer.C:
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, fmt.Errorf("request %s timed out after %s", method, timeout)
	case <-ctx.Done():
		c.pendingMu.Lock()
		delete(c.pending, id)
		c.pendingMu.Unlock()
		return nil, ctx.Err()
	}
}

// sendNotification sends a JSON-RPC notification (no ID, no response expected).
func (c *LSPClient) sendNotification(method string, params any) error {
	p, err := json.Marshal(params)
	if err != nil {
		return fmt.Errorf("sendNotification %s: marshal params: %w", method, err)
	}
	msg := jsonrpcMsg{
		JSONRPC: "2.0",
		Method:  method,
		Params:  p,
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("sendNotification %s: marshal message: %w", method, err)
	}
	return c.writeRaw(body)
}

// RootDir returns the workspace root directory set during Initialize.
func (c *LSPClient) RootDir() string {
	return c.rootDir
}

// IsInitialized reports whether the LSP handshake has completed successfully.
// A non-nil client is not necessarily initialized — NewLSPClient creates a
// client object but Initialize must be called to start the process and complete
// the LSP handshake.
func (c *LSPClient) IsInitialized() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.initialized
}

// MarkInitializedForTest sets the initialized state for testing.
// This allows tests to simulate an LSP handshake without spawning a process.
func (c *LSPClient) MarkInitializedForTest() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.initialized = true
}

// MarkWorkspaceLoadedForTest marks the workspace indexed.
func (c *LSPClient) MarkWorkspaceLoadedForTest() {
	c.workspaceLoaded.Store(true)
}

// SetCapabilityForTest declares a server capability, as an initialize
// response or registration would.
func (c *LSPClient) SetCapabilityForTest(key string, value any) {
	c.capsMu.Lock()
	defer c.capsMu.Unlock()
	if c.capabilities == nil {
		c.capabilities = make(map[string]any)
	}
	c.capabilities[key] = value
}

// KillProcessForTest kills the server process, as a crash would, without
// the client's shutdown handling.
func (c *LSPClient) KillProcessForTest() {
	c.mu.Lock()
	cmd := c.cmd
	c.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

// SetRootDirForTest sets the workspace root for testing, so callers in other
// packages can exercise root-confinement behavior (e.g. ValidateFilePath via
// RootDir) without spawning a real LSP process through Initialize.
func (c *LSPClient) SetRootDirForTest(rootDir string) {
	c.rootDir = rootDir
}

// SetServerInfoForTest sets the server name/version reported by
// GetServerInfo, so callers in other packages can simulate an initialize
// response (e.g. index-on-open server matching by serverInfo name) without
// spawning a real LSP process.
func (c *LSPClient) SetServerInfoForTest(name, version string) {
	c.capsMu.Lock()
	defer c.capsMu.Unlock()
	c.serverName = name
	c.serverVersion = version
}

// DiscardOutputForTest makes the client send its messages nowhere, so tests in
// other packages can run paths that notify the server (such as a file edit's
// didChange) without spawning a process.
func (c *LSPClient) DiscardOutputForTest() {
	c.stdin = discardWriteCloser{io.Discard}
}

type discardWriteCloser struct{ io.Writer }

func (discardWriteCloser) Close() error { return nil }

// isJDTLS reports whether the server binary appears to be Eclipse jdtls.
// Checks the binary name for "jdtls" (covers /usr/local/bin/jdtls and
// wrapper scripts named jdtls).
func (c *LSPClient) isFsAutoComplete() bool {
	return strings.EqualFold(strings.TrimSuffix(filepath.Base(c.serverPath), ".exe"), "fsautocomplete")
}

func (c *LSPClient) isJDTLS() bool {
	base := filepath.Base(c.serverPath)
	return strings.Contains(strings.ToLower(base), "jdtls")
}

// SetDiagnosticsRelay registers fn to receive the raw params of every
// textDocument/publishDiagnostics notification.
func (c *LSPClient) SetDiagnosticsRelay(fn func(params json.RawMessage)) {
	c.diagnosticsRelay.Store(&fn)
}

// isRustAnalyzer reports whether the server is rust-analyzer, by binary name
// or by the name it reports in serverInfo.
func (c *LSPClient) isRustAnalyzer() bool {
	if strings.TrimSuffix(filepath.Base(c.serverPath), ".exe") == "rust-analyzer" {
		return true
	}
	name, _ := c.GetServerInfo()
	return name == "rust-analyzer"
}

// OnSaveDiagnosticSources returns the diagnostic sources this server computes
// from the files on disk rather than from the documents open in the editor.
// rust-analyzer reports `cargo check` and `cargo clippy` results under the
// sources "rustc" and "clippy": they describe the last saved file, so they
// cannot reflect an unsaved or simulated edit, and they disappear and return
// while a check reruns. Returns nil for servers with no such sources.
func (c *LSPClient) OnSaveDiagnosticSources() map[string]bool {
	if c != nil && c.isRustAnalyzer() {
		return map[string]bool{"rustc": true, "clippy": true}
	}
	return nil
}

// isGopls reports whether the server binary is gopls.
func (c *LSPClient) isGopls() bool {
	return isGoplsPath(c.serverPath)
}

func isGoplsPath(serverPath string) bool {
	return strings.TrimSuffix(filepath.Base(serverPath), ".exe") == "gopls"
}

// Initialize starts the LSP process and performs the LSP handshake.
func (c *LSPClient) Initialize(ctx context.Context, rootDir string) error {
	c.rootDir = rootDir
	c.recordLeanIndex(rootDir)
	// Passive and daemon clients are already connected over a socket, with
	// their read loop running: there is no process to spawn, and calling
	// start() failed with "exec: no command" on every connect= call (#74).
	if c.socketConn == nil {
		if err := c.start(); err != nil {
			return err
		}
	}
	c.refCache = NewSymbolRefCache(rootDir)

	// Auto-import: if the cache is empty and a team-shared artifact exists
	// in the workspace, load it to skip cold-start indexing.
	if c.refCache != nil {
		entries, _ := c.refCache.Stats()
		artifactPath := filepath.Join(rootDir, ".agent-lsp", "cache.db.gz")
		if entries == 0 {
			if _, err := os.Stat(artifactPath); err == nil {
				if importErr := c.refCache.ImportArtifact(artifactPath); importErr != nil {
					logging.Log(logging.LevelInfo, fmt.Sprintf("cache: auto-import failed: %v", importErr))
				} else {
					imported, _ := c.refCache.Stats()
					logging.Log(logging.LevelInfo, fmt.Sprintf("cache: auto-imported %d entries from %s", imported, artifactPath))
				}
			}
		}
	}

	rootURI := PathToFileURI(rootDir)
	c.capsMu.Lock()
	c.workspaceFolders = []workspaceFolder{{URI: rootURI, Name: rootDir}}
	c.capsMu.Unlock()

	initParams := map[string]any{
		"processId": os.Getpid(),
		"rootUri":   rootURI,
		// rootPath is deprecated in favour of rootUri; omitted per LSP 3.17.
		"clientInfo": map[string]any{
			"name":    "agent-lsp",
			"version": "0.1.0",
		},
		"capabilities": map[string]any{
			// Interactive refactoring (golang/go#76331): the server may ask
			// for input through command/resolve forms, which the refactor
			// tool passes to the agent. Without this, gopls bakes default
			// choices into its interactive code actions.
			"experimental": map[string]any{
				"interactiveResolve": map[string]any{"inputTypes": interactiveInputTypes},
			},
			"workspace": map[string]any{
				"configuration":    true,
				"workDoneProgress": true,
				"applyEdit":        true,
				"workspaceEdit": map[string]any{
					"documentChanges": true,
				},
				"didChangeConfiguration": map[string]any{
					"dynamicRegistration": true,
				},
				"didChangeWatchedFiles": map[string]any{
					"dynamicRegistration": true,
				},
			},
			"textDocument": map[string]any{
				"hover": map[string]any{
					"dynamicRegistration": true,
					"contentFormat":       []string{"markdown", "plaintext"},
				},
				"completion": map[string]any{
					"dynamicRegistration": true,
					"completionItem":      map[string]any{},
					"contextSupport":      true,
				},
				"references": map[string]any{
					"dynamicRegistration": true,
				},
				"definition": map[string]any{
					"dynamicRegistration": true,
					"linkSupport":         true,
				},
				"implementation": map[string]any{
					"dynamicRegistration": true,
					"linkSupport":         true,
				},
				"typeDefinition": map[string]any{
					"dynamicRegistration": true,
					"linkSupport":         true,
				},
				"declaration": map[string]any{
					"dynamicRegistration": true,
					"linkSupport":         true,
				},
				"codeAction": map[string]any{
					"dynamicRegistration": true,
					"codeActionLiteralSupport": map[string]any{
						"codeActionKind": map[string]any{
							"valueSet": []string{
								"", "quickfix", "refactor", "refactor.extract",
								"refactor.inline", "refactor.rewrite", "source", "source.organizeImports",
							},
						},
					},
				},
				"signatureHelp": map[string]any{
					"dynamicRegistration": true,
				},
				"documentSymbol": map[string]any{
					"dynamicRegistration":               true,
					"hierarchicalDocumentSymbolSupport": true,
				},
				"rename": map[string]any{
					"dynamicRegistration": true,
					"prepareSupport":      true,
				},
				"formatting": map[string]any{
					"dynamicRegistration": true,
				},
				"rangeFormatting": map[string]any{
					"dynamicRegistration": true,
				},
				"publishDiagnostics": map[string]any{
					"relatedInformation": true,
					"tagSupport": map[string]any{
						"valueSet": []int{1, 2},
					},
				},
				"callHierarchy": map[string]any{
					"dynamicRegistration": true,
				},
				"typeHierarchy": map[string]any{
					"dynamicRegistration": true,
				},
				"inlayHint": map[string]any{
					"dynamicRegistration": true,
				},
				"documentHighlight": map[string]any{
					"dynamicRegistration": true,
				},
				"semanticTokens": map[string]any{
					"dynamicRegistration": true,
					"requests": map[string]any{
						"range": true,
						"full":  true,
					},
					"tokenTypes":              []string{},
					"tokenModifiers":          []string{},
					"formats":                 []string{"relative"},
					"overlappingTokenSupport": false,
					"multilineTokenSupport":   false,
				},
			},
			"window": map[string]any{
				"workDoneProgress": true,
			},
		},
		"workspaceFolders": []map[string]any{
			{"uri": rootURI, "name": rootDir},
		},
	}

	// gopls publishes diagnostics for an edit in stages (an early set without
	// type errors, then the type-check results), so a wait on the push stream
	// cannot know when it has the final answer. Its pull mode answers for the
	// current document version synchronously; safe_apply_edit's preview uses
	// it (see PrefersPullDiagnostics). gopls keeps publishing as before.
	if c.isGopls() {
		initParams["initializationOptions"] = map[string]any{"pullDiagnostics": true}
	}

	// FsAutoComplete (F#) loads the projects in the workspace only when the
	// client asks it to (Ionide sends fsharp/workspacePeek and
	// fsharp/workspaceLoad). Without AutomaticWorkspaceInit every request
	// fails with "Couldn't find <file> in LoadedProjects".
	if c.isFsAutoComplete() {
		initParams["initializationOptions"] = map[string]any{"AutomaticWorkspaceInit": true}
	}

	// jdtls (Java) needs initializationOptions with settings and
	// extendedClientCapabilities to trigger Maven/Gradle project import
	// and emit $/progress tokens during workspace indexing. Without these,
	// jdtls starts but silently skips project import and never indexes.
	if c.isJDTLS() {
		runtimes := detectJavaRuntimes()
		javaSettings := map[string]any{
			"import": map[string]any{
				"maven":  map[string]any{"enabled": true},
				"gradle": map[string]any{"enabled": true},
			},
			"autobuild": map[string]any{
				"enabled": true,
			},
		}
		if len(runtimes) > 0 {
			javaSettings["configuration"] = map[string]any{
				"runtimes": runtimes,
			}
		}
		initParams["initializationOptions"] = map[string]any{
			"settings": map[string]any{
				"java": javaSettings,
			},
			"extendedClientCapabilities": map[string]any{
				"progressReportProvider":               true,
				"classFileContentsSupport":             true,
				"overrideMethodsPromptSupport":         true,
				"hashCodeEqualsPromptSupport":          true,
				"advancedOrganizeImportsSupport":       true,
				"generateToStringPromptSupport":        true,
				"advancedGenerateAccessorsSupport":     true,
				"generateConstructorsPromptSupport":    true,
				"generateDelegateMethodsPromptSupport": true,
				"advancedExtractRefactoringSupport":    true,
			},
		}
	}

	// Configured initializationOptions go over the built-in ones above.
	if c.initOptions != nil {
		if builtin, ok := initParams["initializationOptions"]; ok {
			initParams["initializationOptions"] = mergeSettings(builtin, c.initOptions)
		} else {
			initParams["initializationOptions"] = c.initOptions
		}
	}

	result, err := c.sendRequest(ctx, "initialize", initParams)
	if err != nil {
		return fmt.Errorf("initialize request: %w", err)
	}

	// Store server capabilities and identity.
	var initResult struct {
		Capabilities map[string]any `json:"capabilities"`
		ServerInfo   *struct {
			Name    string `json:"name"`
			Version string `json:"version"`
		} `json:"serverInfo"`
	}
	if err := json.Unmarshal(result, &initResult); err == nil {
		c.capsMu.Lock()
		if initResult.Capabilities != nil {
			c.capabilities = initResult.Capabilities
			if c.isJDTLS() {
				if b, e := json.Marshal(initResult.Capabilities); e == nil {
					logging.Log(logging.LevelInfo, fmt.Sprintf("jdtls capabilities: %s", string(b)))
				}
				// jdtls enables document-level providers (documentSymbol, definition,
				// references, hover) only after successful classpath resolution. If
				// these are missing, the Gradle/Maven import completed but compilation
				// failed (e.g. unresolved dependencies, annotation processor errors).
				for _, key := range []string{"documentSymbolProvider", "definitionProvider", "referencesProvider", "hoverProvider"} {
					if _, ok := initResult.Capabilities[key]; !ok {
						logging.Log(logging.LevelInfo, fmt.Sprintf("jdtls: %s not advertised; classpath resolution may have failed", key))
					}
				}
			}
		}
		if initResult.ServerInfo != nil {
			c.serverName = initResult.ServerInfo.Name
			c.serverVersion = initResult.ServerInfo.Version
		}
		c.capsMu.Unlock()
	}

	// Extract semantic token legend if advertised.
	var fullResult struct {
		Capabilities struct {
			SemanticTokensProvider any `json:"semanticTokensProvider"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(result, &fullResult); err == nil && fullResult.Capabilities.SemanticTokensProvider != nil {
		// Legend may be nested inside an options object or at the top level.
		var legend struct {
			Legend struct {
				TokenTypes     []string `json:"tokenTypes"`
				TokenModifiers []string `json:"tokenModifiers"`
			} `json:"legend"`
			// Handle case where semanticTokensProvider IS the options object directly.
			TokenTypes     []string `json:"tokenTypes"`
			TokenModifiers []string `json:"tokenModifiers"`
		}
		b, _ := json.Marshal(fullResult.Capabilities.SemanticTokensProvider)
		if err := json.Unmarshal(b, &legend); err == nil {
			c.legendMu.Lock()
			if len(legend.Legend.TokenTypes) > 0 {
				c.legendTypes = legend.Legend.TokenTypes
				c.legendModifiers = legend.Legend.TokenModifiers
			} else if len(legend.TokenTypes) > 0 {
				c.legendTypes = legend.TokenTypes
				c.legendModifiers = legend.TokenModifiers
			}
			c.legendMu.Unlock()
		}
	}

	// Set initialized = true BEFORE sending the notification (race fix).
	c.mu.Lock()
	c.initialized = true
	c.mu.Unlock()

	// Start auto-watcher so file changes are reflected in the LSP index
	// without requiring manual did_change_watched_files calls.
	c.startWatcher(rootDir)

	c.capsMu.Lock()
	c.initializedAt = time.Now()
	c.capsMu.Unlock()
	if err := c.sendNotification("initialized", map[string]any{}); err != nil {
		return err
	}

	// Configured settings are also pushed once, as editors do on start, for
	// servers that read them from didChangeConfiguration rather than asking
	// with workspace/configuration. (jdtls gets its own below when none are
	// configured.)
	if len(c.settings) > 0 {
		_ = c.sendNotification("workspace/didChangeConfiguration", map[string]any{
			"settings": c.settings,
		})
	}

	// jdtls requires workspace/didChangeConfiguration after initialized to
	// trigger the Gradle/Maven project import. VS Code sends this automatically.
	if c.isJDTLS() {
		if len(c.settings) == 0 {
			_ = c.sendNotification("workspace/didChangeConfiguration", map[string]any{
				"settings": map[string]any{
					"java": map[string]any{},
				},
			})
		}
		// jdtls builds its classpath model during Gradle/Maven import. Files
		// opened before the import completes aren't associated with the project.
		// Wait for the import to finish, then reopen all documents so jdtls
		// reassociates them with the now-available classpath.
		go func() {
			c.WaitForWorkspaceReadyTimeout(context.Background(), 120*time.Second)
			if docs := c.GetOpenDocuments(); len(docs) > 0 {
				logging.Log(logging.LevelInfo, fmt.Sprintf("jdtls import complete, reopening %d documents", len(docs)))
				_ = c.ReopenAllDocuments(context.Background())
			}
		}()
	}

	return nil
}

// Shutdown gracefully shuts down the LSP server.
// In daemon mode, this only closes the socket connection; the daemon stays alive.
// For direct-mode clients, it sends shutdown/exit, waits up to 3 seconds for
// the process to exit, then force-kills it to prevent orphaned processes.
func (c *LSPClient) Shutdown(ctx context.Context) error {
	// Daemon and passive mode: just close the socket, don't kill the server.
	if c.isDaemon || c.isPassive {
		c.mu.Lock()
		conn := c.socketConn
		c.socketConn = nil
		c.mu.Unlock()
		if conn != nil {
			conn.Close()
		}
		return nil
	}

	// Close the reference cache.
	if c.refCache != nil {
		c.refCache.Close()
		c.refCache = nil
	}

	// Clean up any generated scope config files.
	if c.scopeConfig != nil {
		RemoveScopeConfig(c.scopeConfig)
		c.scopeConfig = nil
	}

	c.stopWatcher()
	_, err := c.sendRequest(ctx, "shutdown", nil)
	if err != nil {
		// If the shutdown request fails (server already dead, pipe broken),
		// skip exit and go straight to process cleanup.
		c.killProcess()
		return fmt.Errorf("shutdown request: %w", err)
	}
	_ = c.sendNotification("exit", nil)
	c.mu.Lock()
	if c.stdin != nil {
		c.stdin.Close()
		c.stdin = nil
	}
	cmd := c.cmd
	done := c.procDone
	c.mu.Unlock()

	// Wait for the process to exit, force-kill if it takes too long. Waiting on
	// done (closed by the exit monitor) instead of calling cmd.Wait again avoids
	// concurrent Wait calls, and it also waits for the monitor to finish, so a
	// Restart never starts the next process while the old monitor still runs.
	if cmd != nil && cmd.Process != nil && done != nil {
		select {
		case <-done:
			// Process exited cleanly.
		case <-time.After(3 * time.Second):
			logging.Log(logging.LevelWarning, fmt.Sprintf("LSP server %s (PID %d) did not exit after 3s, killing", c.serverPath, cmd.Process.Pid))
			cmd.Process.Kill()
			waitProcDone(done)
		}
	}
	return nil
}

// waitProcDone waits a bounded time for an exit monitor to finish after the
// process was killed. Kill only sends the signal; returning before the process
// is reaped would let a Restart overlap the old process's exit handling.
func waitProcDone(done chan struct{}) {
	if done == nil {
		return
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		logging.Log(logging.LevelWarning, "LSP server did not exit within 5s of being killed")
	}
}

// killProcess force-kills the subprocess if it's still running.
// Used when graceful shutdown fails.
func (c *LSPClient) killProcess() {
	c.mu.Lock()
	if c.stdin != nil {
		c.stdin.Close()
		c.stdin = nil
	}
	cmd := c.cmd
	done := c.procDone
	c.mu.Unlock()
	if cmd != nil && cmd.Process != nil {
		cmd.Process.Kill()
		waitProcDone(done)
	}
}

// SetScopeConfig stores a scope configuration for cleanup on shutdown.
func (c *LSPClient) SetScopeConfig(sc *ScopeConfig) {
	c.scopeConfig = sc
}

// ClearScopeConfig undoes this client's scope if scoping rootDir for languageID
// would write the same file. Call it before GenerateScopeConfig: cleaning up
// the old scope afterwards would restore the backup over the new config.
func (c *LSPClient) ClearScopeConfig(rootDir, languageID string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scopeConfig == nil || !slices.Contains(c.scopeConfig.GeneratedFiles, scopeConfigPath(rootDir, languageID)) {
		return
	}
	RemoveScopeConfig(c.scopeConfig)
	c.scopeConfig = nil
}

// AutoScope reports whether auto-scoping is enabled for this client.
func (c *LSPClient) AutoScope() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.autoScope
}

// SetAutoScope enables or disables auto-scoping and sets the initial scope paths.
func (c *LSPClient) SetAutoScope(enabled bool, scope []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.autoScope = enabled
	c.currentScope = scope
}

// RefCache returns the persistent reference cache, or nil if not available.
func (c *LSPClient) RefCache() *SymbolRefCache {
	return c.refCache
}

// Restart shuts down the current server and reinitializes it.
func (c *LSPClient) Restart(ctx context.Context, rootDir string) (int, error) {
	// A daemon or passive client has no process of its own to restart:
	// Shutdown drops its connection and Initialize then failed with "exec: no
	// command", leaving no server. ServerManager.RestartDaemon restarts a
	// daemon's server; a passive server is restarted wherever it runs.
	if c.isDaemon {
		return 0, fmt.Errorf("this server runs in an agent-lsp daemon and cannot be restarted in place; call start_lsp with language_id to reconnect")
	}
	if c.isPassive {
		return 0, fmt.Errorf("this server was connected with connect= and is not run by agent-lsp; restart it where it runs, then call start_lsp with connect again")
	}
	// Snapshot the documents open in the outgoing session so the fresh server
	// can be brought back to the same state. Some servers (mql-lsp-server)
	// drive their workspace symbol index from opened documents only — without
	// the replay, workspace queries return empty until a document is reopened
	// by hand. (issue #3B)
	c.mu.Lock()
	snapshot := make([]docMeta, 0, len(c.openDocs))
	for _, meta := range c.openDocs {
		snapshot = append(snapshot, meta)
	}
	c.mu.Unlock()

	// Try graceful shutdown; ignore errors since we restart anyway.
	_ = c.Shutdown(ctx)

	// Reset state.
	c.mu.Lock()
	c.initialized = false
	c.mu.Unlock()
	c.pendingMu.Lock()
	c.pending = make(map[int]*pendingRequest)
	c.pendingMu.Unlock()
	c.progressMu.Lock()
	c.progressTokens = make(map[any]struct{})
	c.staleProgress = nil
	c.seenProgress = false
	c.progressMu.Unlock()
	// The fresh server has loaded nothing yet; indexed must not stay true
	// from the previous process.
	c.workspaceLoaded.Store(false)
	c.capsMu.Lock()
	c.capabilities = make(map[string]any)
	c.capsMu.Unlock()

	// C1: clear per-session state so the fresh server receives didOpen
	// (not didChange) for all documents and serves no stale diagnostics.
	c.mu.Lock()
	c.openDocs = make(map[string]docMeta)
	c.mu.Unlock()
	c.diagMu.Lock()
	c.diags = make(map[string][]types.LSPDiagnostic)
	// Document versions restart at 1 on the fresh server; a version recorded
	// from the previous process must not satisfy a later wait.
	c.diagVersion = make(map[string]int)
	c.diagMu.Unlock()
	c.legendMu.Lock()
	c.legendTypes = nil
	c.legendModifiers = nil
	c.legendMu.Unlock()

	if err := c.Initialize(ctx, rootDir); err != nil {
		return 0, err
	}
	return c.replayOpenDocuments(ctx, snapshot, rootDir), nil
}

// replayOpenDocuments re-opens the documents that were open in the previous
// session on the freshly started server. File contents are re-read from disk
// (the server must receive real content — see the open_document didOpen
// fix). Documents missing on disk or outside the new workspace root are
// skipped; replay failures are logged and never fail the restart.
// Returns the number of documents successfully re-opened. (issue #3B)
func (c *LSPClient) replayOpenDocuments(ctx context.Context, snapshot []docMeta, rootDir string) int {
	replayed := 0
	// Anchor the reads to the workspace root: ValidatePath returns a pathname,
	// not an open file, so a concurrent writer with access to the tracked
	// location could replace the resolved target with an outside-root symlink
	// between validation and open. os.Root refuses to follow symlinks that
	// escape the anchored directory, closing that TOCTOU window.
	// (CodeRabbit #58 re-review thread)
	// Compare and open against the root with its symlinks resolved. Tracked
	// document paths come from ValidatePath, which resolves symlinks, while
	// rootDir keeps the caller's spelling; on a symlinked root (macOS /tmp and
	// /var, symlinked checkouts) comparing the two unresolved made every
	// document look outside the root and the replay silently did nothing.
	resolvedRoot := rootDir
	if rootDir != "" {
		if r, err := filepath.EvalSymlinks(rootDir); err == nil {
			resolvedRoot = r
		}
	}
	var rootHandle *os.Root
	if rootDir != "" {
		rh, rErr := os.OpenRoot(resolvedRoot)
		if rErr != nil {
			logging.Log(logging.LevelDebug, "restart replay: cannot open workspace root "+rootDir+": "+rErr.Error())
			return 0
		}
		rootHandle = rh
		defer rh.Close()
	}
	for _, meta := range snapshot {
		// Validate against the root at replay time: a tracked file can be
		// swapped for a symlink after it was first opened, which would let a
		// direct read escape the workspace. ValidatePath resolves symlinks
		// (leaf and ancestors) on both sides before the boundary check.
		validatedPath, vErr := uripkg.ValidatePath(meta.filePath, rootDir)
		if vErr != nil {
			logging.Log(logging.LevelInfo, "restart replay: skipping document outside the workspace or unresolvable: "+meta.filePath+": "+vErr.Error())
			continue
		}
		if rootDir != "" && !withinRoot(validatedPath, resolvedRoot) {
			logging.Log(logging.LevelInfo, "restart replay: skipping document outside new root: "+meta.filePath)
			continue
		}
		var data []byte
		if rootHandle != nil {
			rel, rErr := filepath.Rel(resolvedRoot, validatedPath)
			if rErr != nil || rel == ".." || strings.HasPrefix(rel, "..") {
				// Defensive: withinRoot already screened the path.
				logging.Log(logging.LevelDebug, "restart replay: skipping document outside new root: "+meta.filePath)
				continue
			}
			f, oErr := rootHandle.Open(rel)
			if oErr != nil {
				logging.Log(logging.LevelDebug, "restart replay: skipping document escaping the workspace root "+meta.filePath+": "+oErr.Error())
				continue
			}
			data, rErr = io.ReadAll(f)
			f.Close()
			if rErr != nil {
				logging.Log(logging.LevelDebug, "restart replay: skipping unreadable document "+meta.filePath+": "+rErr.Error())
				continue
			}
		} else {
			var rErr error
			data, rErr = os.ReadFile(validatedPath)
			if rErr != nil {
				logging.Log(logging.LevelDebug, "restart replay: skipping unreadable document "+meta.filePath+": "+rErr.Error())
				continue
			}
		}
		// PathToFileURI percent-encodes reserved characters (#, ?, %, spaces);
		// a raw "file://"+path concatenation can truncate at fragment or query
		// boundaries when the server decodes it back (URIToPath).
		uri := PathToFileURI(validatedPath)
		if err := c.OpenDocument(ctx, uri, string(data), meta.languageID); err != nil {
			logging.Log(logging.LevelDebug, "restart replay: didOpen failed for "+meta.filePath+": "+err.Error())
			// OpenDocument records the URI before sending didOpen; roll the
			// entry back so a later call retries didOpen instead of sending
			// didChange on a server that never received the notification.
			c.mu.Lock()
			delete(c.openDocs, uri)
			c.mu.Unlock()
			continue
		}
		replayed++
	}
	return replayed
}

// withinRoot reports whether path is inside rootDir (lexical check).
func withinRoot(path, rootDir string) bool {
	rel, err := filepath.Rel(rootDir, path)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel))
}

// documentLanguageID returns the didOpen languageId for a document. Callers pass
// the language family that routes to a server ("typescript", "javascript"), but
// LSP gives JSX files their own identifiers. typescript-language-server parses a
// .tsx file opened as "typescript" as plain TypeScript and reports every JSX
// element as a syntax error.
//
// Most tools default an omitted language_id to "plaintext", so a document that
// arrives without a real language takes the one its extension names; only an
// unknown extension stays "plaintext". An explicit language is kept.
func documentLanguageID(filePath, languageID string) string {
	ext := strings.ToLower(filepath.Ext(filePath))
	if languageID == "" || languageID == "plaintext" {
		languageID = LanguageIDFromPath(filePath)
		if id, ok := documentFormatIDs[ext]; ok {
			languageID = id
		}
	}
	switch ext {
	case ".tsx":
		if languageID == "typescript" {
			return "typescriptreact"
		}
	case ".jsx":
		if languageID == "javascript" {
			return "javascriptreact"
		}
	case ".tfvars":
		// terraform-ls gives variable files their own ID and reads them
		// with a different schema.
		if languageID == "terraform" {
			return "terraform-vars"
		}
	}
	return languageID
}

// documentFormatIDs are the didOpen language IDs of markup and data formats,
// which LanguageIDFromPath does not name (see there). vscode-css-language-server
// parses a .scss or .less file opened without its ID as plain CSS and reports
// its syntax as errors.
var documentFormatIDs = map[string]string{
	".css": "css", ".scss": "scss", ".less": "less",
	".html": "html", ".htm": "html",
	".json": "json", ".jsonc": "jsonc",
	".yaml": "yaml", ".yml": "yaml",
}

// OpenDocument sends textDocument/didOpen or didChange if already open.
func (c *LSPClient) OpenDocument(ctx context.Context, uri, text, languageID string) error {
	c.mu.Lock()
	meta, alreadyOpen := c.openDocs[uri]
	c.mu.Unlock()

	if alreadyOpen {
		// Send didChange (full sync), increment version.
		fromDisk := diskHasText(meta.filePath, text)
		if c.leanImportsOutdated(uri, meta) {
			return c.restartLeanFile(uri, text, fromDisk)
		}
		c.mu.Lock()
		meta.version++
		meta.sentHash = sha256.Sum256([]byte(text))
		meta.fromDisk = fromDisk
		c.openDocs[uri] = meta
		c.mu.Unlock()
		return c.sendNotification("textDocument/didChange", map[string]any{
			"textDocument": map[string]any{
				"uri":     uri,
				"version": meta.version,
			},
			"contentChanges": []map[string]any{
				{"text": text},
			},
		})
	}

	filePath := uripkg.URIToPath(uri)
	languageID = documentLanguageID(filePath, languageID)
	fromDisk := diskHasText(filePath, text)
	c.mu.Lock()
	c.openDocs[uri] = docMeta{
		filePath:   filePath,
		languageID: languageID,
		version:    1,
		sentHash:   sha256.Sum256([]byte(text)),
		fromDisk:   fromDisk,
		openedAt:   time.Now(),
	}
	c.mu.Unlock()

	return c.sendNotification("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": languageID,
			"version":    1,
			"text":       text,
		},
	})
}

// resolvedPath cleans path and resolves its symlinks when it can, so a file
// named through /var and through /private/var (macOS) compares equal.
func resolvedPath(path string) string {
	if r, err := filepath.EvalSymlinks(path); err == nil {
		return r
	}
	return filepath.Clean(path)
}

// diskHasText reports whether the file at path currently holds text.
func diskHasText(path, text string) bool {
	if path == "" {
		return false
	}
	data, err := os.ReadFile(path)
	return err == nil && string(data) == text
}

// resyncOpenDocsFromDisk sends the new disk content of open documents that
// changed on disk. A server serves an open document from the text it was
// sent, not from disk, and didChangeWatchedFiles does not change that: a
// dependency renamed on disk while open left get_diagnostics on its callers
// reporting no errors. Only documents whose last text came from disk follow
// the file; a document holding in-memory text (a speculative session's edit)
// keeps it.
func (c *LSPClient) resyncOpenDocsFromDisk(changes []types.FileChangeEvent) {
	changed := make(map[string]bool, len(changes))
	for _, ch := range changes {
		if ch.Type == 2 { // Changed
			changed[resolvedPath(uripkg.URIToPath(ch.URI))] = true
		}
	}
	if len(changed) == 0 {
		return
	}
	type resync struct {
		uri, languageID, text string
	}
	var todo []resync
	c.mu.Lock()
	metas := make(map[string]docMeta, len(c.openDocs))
	for uri, meta := range c.openDocs {
		metas[uri] = meta
	}
	c.mu.Unlock()
	for uri, meta := range metas {
		if !meta.fromDisk || !changed[resolvedPath(meta.filePath)] {
			continue
		}
		data, err := os.ReadFile(meta.filePath)
		if err != nil || sha256.Sum256(data) == meta.sentHash {
			continue
		}
		todo = append(todo, resync{uri: uri, languageID: meta.languageID, text: string(data)})
	}
	for _, r := range todo {
		if err := c.OpenDocument(context.Background(), r.uri, r.text, r.languageID); err != nil {
			logging.Log(logging.LevelDebug, "auto-watcher: resync open document "+r.uri+": "+err.Error())
		}
	}
}

// CloseDocument sends textDocument/didClose and removes tracking.
func (c *LSPClient) CloseDocument(ctx context.Context, uri string) error {
	c.mu.Lock()
	delete(c.openDocs, uri)
	c.mu.Unlock()
	return c.sendNotification("textDocument/didClose", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
}

// isDocumentOpen reports whether uri is currently tracked as open.
func (c *LSPClient) isDocumentOpen(uri string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.openDocs[uri]
	return ok
}

// GetOpenDocuments returns a snapshot of all currently open document URIs.
func (c *LSPClient) GetOpenDocuments() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, 0, len(c.openDocs))
	for uri := range c.openDocs {
		out = append(out, uri)
	}
	return out
}

// GetDiagnostics returns the current diagnostics for uri.
func (c *LSPClient) GetDiagnostics(uri string) []types.LSPDiagnostic {
	c.diagMu.RLock()
	defer c.diagMu.RUnlock()
	d := c.diags[NormalizeFileURI(uri)]
	if d == nil {
		return []types.LSPDiagnostic{}
	}
	out := make([]types.LSPDiagnostic, len(d))
	copy(out, d)
	return out
}

// HasPublishedDiagnostics reports whether at least one
// textDocument/publishDiagnostics notification has ever been received for uri.
//
// A cached empty diagnostics array still counts as delivered: that is the
// live-channel-empty case (the server analyzed the document and found nothing).
// A false result means no push was received for this document. That alone does
// not prove the channel is dead: a successful textDocument/diagnostic pull can
// still verify it (see pullDiagnosticsForDeadChannels). Callers must not present
// absence of diagnostics as a clean bill of health when this returns false and
// no pull answered. (issue #44)
func (c *LSPClient) HasPublishedDiagnostics(uri string) bool {
	c.diagMu.RLock()
	defer c.diagMu.RUnlock()
	_, ok := c.diags[NormalizeFileURI(uri)]
	return ok
}

// ResetDiagnostics removes the cached diagnostics for uri. Use it before an
// operation that should re-derive the document's diagnostics (for example
// ReopenDocument after an edit), so a subsequent wait and read observe only
// freshly published notifications instead of a stale cached publication.
func (c *LSPClient) ResetDiagnostics(uri string) {
	// haskell-language-server does not publish the same diagnostics twice, so
	// the last publication stays true until it sends another.
	if c.IsHaskell() {
		return
	}
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	delete(c.diags, NormalizeFileURI(uri))
	delete(c.diagVersion, NormalizeFileURI(uri))
}

// RepublishesUnchangedDiagnostics reports whether the server is known to
// publish diagnostics after every change, including unchanged ones.
func (c *LSPClient) RepublishesUnchangedDiagnostics() bool {
	c.diagMu.RLock()
	defer c.diagMu.RUnlock()
	return c.republishesUnchanged
}

// diagnosticsState reports how many publishDiagnostics notifications have
// arrived for uri and the document version the last one carried (hasVersion
// is false when the server sent none or none has arrived).
func (c *LSPClient) diagnosticsState(uri string) (gen uint64, version int, hasVersion bool) {
	key := NormalizeFileURI(uri)
	c.diagMu.RLock()
	defer c.diagMu.RUnlock()
	version, hasVersion = c.diagVersion[key]
	return c.diagGen[key], version, hasVersion
}

// DocumentVersion returns the version agent-lsp last sent to the server for an
// open document (didOpen sends 1, each didChange increments it).
func (c *LSPClient) DocumentVersion(uri string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if meta, ok := c.openDocs[uri]; ok {
		return meta.version, true
	}
	if meta, ok := c.openDocs[NormalizeFileURI(uri)]; ok {
		return meta.version, true
	}
	return 0, false
}

// GetAllDiagnostics returns a copy of all diagnostics.
func (c *LSPClient) GetAllDiagnostics() map[string][]types.LSPDiagnostic {
	c.diagMu.RLock()
	defer c.diagMu.RUnlock()
	out := make(map[string][]types.LSPDiagnostic, len(c.diags))
	for uri, d := range c.diags {
		cp := make([]types.LSPDiagnostic, len(d))
		copy(cp, d)
		out[uri] = cp
	}
	return out
}

// ErrPullDiagnosticsUnsupported is returned by PullDiagnostics when the server
// did not declare the LSP 3.17 diagnosticProvider capability. Callers can test
// for it with errors.Is to distinguish "this server has no pull model" from a
// genuine request failure such as a timeout. (issue #43)
var ErrPullDiagnosticsUnsupported = errors.New("server does not support pull diagnostics (diagnosticProvider)")

// ErrPullDiagnosticsNoReport is returned by PullDiagnostics when the server
// answered without a "full" report (null, "unchanged", or an unknown kind).
// Such an answer carries no diagnostics for the current document, so it must
// not be treated as a verified clean result.
var ErrPullDiagnosticsNoReport = errors.New("pull diagnostics: server returned no full report")

// documentDiagnosticReport is the subset of the LSP 3.17
// DocumentDiagnosticReport that PullDiagnostics consumes: a "full" report
// carries items, an "unchanged" report carries none.
type documentDiagnosticReport struct {
	Kind  string                `json:"kind"`
	Items []types.LSPDiagnostic `json:"items"`
}

// PullDiagnostics issues a single LSP 3.17 textDocument/diagnostic request for
// uri and returns the reported diagnostics. It is the pull-model counterpart to
// the textDocument/publishDiagnostics push channel: pull-model servers (for
// example OmniSharp/C# servers and mql-lsp-server) never push, so this is the
// only way to obtain their diagnostics.
//
// The method issues at most one request and never retries. At least one known
// server's pull implementation currently hangs and wedges the server itself
// (davalillo/mql-language-server#91), so a timeout is treated as "no pull
// results": the caller must not retry in a loop. The request is bounded by the
// "textDocument/diagnostic" entry in requestTimeouts (10s) as well as ctx.
//
// When the server did not declare diagnosticProvider it returns
// ErrPullDiagnosticsUnsupported without sending a request. Only a "full" report
// verifies the document: a null result, an "unchanged" report (never valid here,
// since no previousResultId is sent), or an unrecognized kind returns
// ErrPullDiagnosticsNoReport, so callers report the document as unverified
// instead of clean. (issue #43)
func (c *LSPClient) PullDiagnostics(ctx context.Context, uri string) ([]types.LSPDiagnostic, error) {
	if !c.hasCapability("diagnosticProvider") {
		return nil, ErrPullDiagnosticsUnsupported
	}
	result, err := c.sendRequest(ctx, "textDocument/diagnostic", map[string]any{
		"textDocument": map[string]any{"uri": NormalizeFileURI(uri)},
	})
	if err != nil {
		return nil, err
	}
	if result == nil || string(result) == "null" {
		return nil, fmt.Errorf("%w (null result)", ErrPullDiagnosticsNoReport)
	}
	var report documentDiagnosticReport
	if err := json.Unmarshal(result, &report); err != nil {
		return nil, err
	}
	// gopls (as of v0.23) leaves kind empty on its full reports.
	if report.Kind == "" && c.isGopls() {
		report.Kind = "full"
	}
	if report.Kind != "full" {
		// Returning an empty list here would read as "verified clean" to the
		// caller while nothing was verified.
		return nil, fmt.Errorf("%w (kind %q)", ErrPullDiagnosticsNoReport, report.Kind)
	}
	if report.Items == nil {
		return []types.LSPDiagnostic{}, nil
	}
	out := make([]types.LSPDiagnostic, len(report.Items))
	copy(out, report.Items)
	return out, nil
}

// SubscribeToDiagnostics registers cb to be called on every publishDiagnostics notification.
// It immediately fires cb for every URI already in the diagnostics cache so that
// new subscribers do not miss diagnostics published before they registered.
func (c *LSPClient) SubscribeToDiagnostics(cb types.DiagnosticUpdateCallback) {
	c.diagMu.Lock()
	c.diagSubs = append(c.diagSubs, cb)
	// Replay existing diagnostics under the same lock to avoid races.
	snapshot := make(map[string][]types.LSPDiagnostic, len(c.diags))
	for uri, diags := range c.diags {
		cp := make([]types.LSPDiagnostic, len(diags))
		copy(cp, diags)
		snapshot[uri] = cp
	}
	c.diagMu.Unlock()
	for uri, diags := range snapshot {
		cb(uri, diags)
	}
}

// UnsubscribeFromDiagnostics removes a previously registered callback.
// Uses reflect to compare function pointers (the only way to compare func values in Go).
func (c *LSPClient) UnsubscribeFromDiagnostics(cb types.DiagnosticUpdateCallback) {
	c.diagMu.Lock()
	defer c.diagMu.Unlock()
	cbPtr := reflect.ValueOf(cb).Pointer()
	subs := make([]types.DiagnosticUpdateCallback, 0, len(c.diagSubs))
	for _, s := range c.diagSubs {
		if reflect.ValueOf(s).Pointer() != cbPtr {
			subs = append(subs, s)
		}
	}
	c.diagSubs = subs
}

// LanguageIDForFile returns the LSP language ID for a file path. It delegates to
// the canonical LanguageIDFromPath (internal/lsp/manager.go) so there is a single
// extension→language map for the package.
func (c *LSPClient) LanguageIDForFile(filePath string) string {
	return LanguageIDFromPath(filePath)
}

// languageIDFromURI infers a language ID from the extension of the path a
// file:// URI names. The query and fragment are not part of that path, so a
// dot inside them cannot pass for an extension. Falls back to "plaintext" for
// unknown extensions.
func languageIDFromURI(uri string) string {
	return LanguageIDFromPath(uripkg.URIToPath(uri))
}

// ReopenDocument closes (didClose without removing metadata), re-reads from disk, re-opens.
func (c *LSPClient) ReopenDocument(ctx context.Context, uri string) error {
	c.mu.Lock()
	meta, ok := c.openDocs[uri]
	c.mu.Unlock()
	if !ok {
		// URI not tracked — attempt to open from disk, mirroring TypeScript behavior.
		logging.Log(logging.LevelDebug, "ReopenDocument: URI not tracked, attempting disk open: "+uri)
		filePath, vErr := uripkg.ValidatePath(uripkg.URIToPath(uri), c.rootDir)
		if vErr != nil {
			return fmt.Errorf("ReopenDocument: %w", vErr)
		}
		data, readErr := os.ReadFile(filePath)
		if readErr != nil {
			return fmt.Errorf("ReopenDocument: URI not tracked and disk read failed for %s: %w", uri, readErr)
		}
		return c.OpenDocument(ctx, uri, string(data), languageIDFromURI(uri))
	}

	// FsAutoComplete drops a closed file's check results and does not check
	// it again when it is reopened, so after a close and open every hover or
	// definition request failed with "No check results found" and no
	// diagnostics were published. Send the disk content as a full change
	// instead, which it checks. haskell-language-server publishes nothing for
	// a reopened file whose diagnostics are unchanged; a change is cheaper.
	if c.isFsAutoComplete() || c.IsHaskell() {
		data, err := os.ReadFile(meta.filePath)
		if err != nil {
			return fmt.Errorf("reopen read %s: %w", meta.filePath, err)
		}
		return c.OpenDocument(ctx, uri, string(data), meta.languageID)
	}

	// didClose without removing metadata.
	if err := c.sendNotification("textDocument/didClose", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	}); err != nil {
		return err
	}

	// Re-read from disk.
	data, err := os.ReadFile(meta.filePath)
	if err != nil {
		return fmt.Errorf("reopen read %s: %w", meta.filePath, err)
	}

	// Re-open.
	c.mu.Lock()
	meta.version++
	meta.sentHash = sha256.Sum256(data)
	meta.fromDisk = true
	meta.openedAt = time.Now()
	c.openDocs[uri] = meta
	c.mu.Unlock()

	return c.sendNotification("textDocument/didOpen", map[string]any{
		"textDocument": map[string]any{
			"uri":        uri,
			"languageId": meta.languageID,
			"version":    meta.version,
			"text":       string(data),
		},
	})
}

// ReopenAllDocuments reopens all tracked open documents.
func (c *LSPClient) ReopenAllDocuments(ctx context.Context) error {
	c.mu.Lock()
	uris := make([]string, 0, len(c.openDocs))
	for uri := range c.openDocs {
		uris = append(uris, uri)
	}
	c.mu.Unlock()

	for _, uri := range uris {
		if err := c.ReopenDocument(ctx, uri); err != nil {
			return err
		}
	}
	return nil
}

// WaitForFileIndexed waits until the URI has received at least one diagnostic
// notification (or fires immediately if diagnostics are already cached for
// the URI via SubscribeToDiagnostics replay), then waits for a 1500ms quiet
// window with no further notifications. This matches the TypeScript reference: gopls runs a
// cross-package background load after the first publishDiagnostics, and the
// stability window lets that finish so cross-file references are available.
func (c *LSPClient) WaitForFileIndexed(ctx context.Context, uri string, timeoutMs int) error {
	// If the workspace has already completed its initial load (all $/progress
	// tokens done), the language server can answer any query immediately.
	// Skip the per-file diagnostic wait entirely.
	if c.workspaceLoaded.Load() {
		return nil
	}

	const stabilityMs = 1500

	// stabilize is reset on every matching diagnostic notification.
	stabilize := make(chan struct{}, 1)
	cb := func(u string, _ []types.LSPDiagnostic) {
		if u == uri {
			select {
			case stabilize <- struct{}{}:
			default:
				// Drain and re-send so the timer always resets to the latest notification.
				select {
				case <-stabilize:
				default:
				}
				stabilize <- struct{}{}
			}
		}
	}
	c.SubscribeToDiagnostics(cb)
	defer c.UnsubscribeFromDiagnostics(cb)

	timeout := time.NewTimer(time.Duration(timeoutMs) * time.Millisecond)
	defer timeout.Stop()

	// Wait for the first notification before starting the stability window.
	select {
	case <-stabilize:
	case <-timeout.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}

	// Reset stability timer on every subsequent notification.
	stability := time.NewTimer(time.Duration(stabilityMs) * time.Millisecond)
	defer stability.Stop()
	for {
		select {
		case <-stabilize:
			if !stability.Stop() {
				select {
				case <-stability.C:
				default:
				}
			}
			stability.Reset(time.Duration(stabilityMs) * time.Millisecond)
		case <-stability.C:
			return nil
		case <-timeout.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// ---- LSP Operations ----
//
// Each method below wraps a single LSP request. The pattern is consistent:
//   1. Check hasCapability (skip gracefully if server doesn't support it).
//   2. Send the JSON-RPC request via sendRequest (which handles timeouts).
//   3. Parse the response, normalizing across LSP response variants
//      (e.g. Location vs LocationLink, CompletionList vs CompletionItem[]).
//
// Methods that depend on workspace indexing (GetReferences) wait for the
// server to finish indexing before issuing the request.

// GetInfoOnLocation performs a hover request and returns the hover text.
func (c *LSPClient) GetInfoOnLocation(ctx context.Context, uri string, pos types.Position) (string, error) {
	if !c.hasCapability("hoverProvider") {
		logging.Log(logging.LevelDebug, "server does not support hover")
		return "", nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/hover", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return "", err
	}
	if result == nil || string(result) == "null" {
		return "", nil
	}
	var hover struct {
		Contents any `json:"contents"`
	}
	if err := json.Unmarshal(result, &hover); err != nil {
		return "", err
	}
	switch v := hover.Contents.(type) {
	case string:
		return v, nil
	case map[string]any:
		// MarkupContent: {kind: "markdown"|"plaintext", value: "..."}
		if val, ok := v["value"].(string); ok {
			return val, nil
		}
		return fmt.Sprintf("%v", v), nil
	case []any:
		// MarkedString array: each element is string or {language, value}
		var parts []string
		for _, item := range v {
			switch s := item.(type) {
			case string:
				parts = append(parts, s)
			case map[string]any:
				if val, ok := s["value"].(string); ok {
					parts = append(parts, val)
				}
			}
		}
		return strings.Join(parts, "\n"), nil
	default:
		return fmt.Sprintf("%v", hover.Contents), nil
	}
}

// GetCompletion requests completion items at a position, normalized to CompletionList.
// The LSP server may return CompletionList or CompletionItem[]; both are normalized
// to CompletionList (bare array wrapped with isIncomplete=false).
func (c *LSPClient) GetCompletion(ctx context.Context, uri string, pos types.Position) (types.CompletionList, error) {
	if !c.hasCapability("completionProvider") {
		logging.Log(logging.LevelDebug, "server does not support completion")
		return types.CompletionList{Items: []types.CompletionItem{}}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return types.CompletionList{}, err
	}
	return NormalizeCompletion(result)
}

// GetCodeActions requests code actions, normalized to []types.CodeAction.
// The LSP server may return (Command | CodeAction)[]; bare Commands are
// synthesized into CodeAction{Title, Command: &cmd}.
func (c *LSPClient) GetCodeActions(ctx context.Context, uri string, rng types.Range) ([]types.CodeAction, error) {
	if !c.hasCapability("codeActionProvider") {
		logging.Log(logging.LevelDebug, "server does not support codeAction")
		return []types.CodeAction{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	// Retrieve diagnostics that overlap the requested range.
	c.diagMu.RLock()
	allDiags := c.diags[uri]
	c.diagMu.RUnlock()
	var overlapping []types.LSPDiagnostic
	for _, d := range allDiags {
		diagStart := d.Range.Start
		diagEnd := d.Range.End
		beforeRange := diagEnd.Line < rng.Start.Line ||
			(diagEnd.Line == rng.Start.Line && diagEnd.Character < rng.Start.Character)
		afterRange := diagStart.Line > rng.End.Line ||
			(diagStart.Line == rng.End.Line && diagStart.Character > rng.End.Character)
		if !beforeRange && !afterRange {
			overlapping = append(overlapping, d)
		}
	}
	if overlapping == nil {
		overlapping = []types.LSPDiagnostic{}
	}
	result, err := c.sendRequest(ctx, "textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"range":        rng,
		"context":      map[string]any{"diagnostics": overlapping},
	})
	if err != nil {
		return nil, err
	}
	return NormalizeCodeActions(result)
}

// GetDefinition returns the definition location(s).
func (c *LSPClient) GetDefinition(ctx context.Context, uri string, pos types.Position) ([]types.Location, error) {
	if !c.hasCapability("definitionProvider") {
		logging.Log(logging.LevelDebug, "server does not support definition")
		return []types.Location{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/definition", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	return parseLocations(result), nil
}

// GetTypeDefinition returns the type definition location(s).
func (c *LSPClient) GetTypeDefinition(ctx context.Context, uri string, pos types.Position) ([]types.Location, error) {
	if !c.hasCapability("typeDefinitionProvider") {
		logging.Log(logging.LevelDebug, "server does not support typeDefinition")
		return []types.Location{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/typeDefinition", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	return parseLocations(result), nil
}

// GetImplementation returns the implementation location(s).
func (c *LSPClient) GetImplementation(ctx context.Context, uri string, pos types.Position) ([]types.Location, error) {
	if !c.hasCapability("implementationProvider") {
		logging.Log(logging.LevelDebug, "server does not support implementation")
		return []types.Location{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/implementation", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	return parseLocations(result), nil
}

// GetDeclaration returns the declaration location(s).
func (c *LSPClient) GetDeclaration(ctx context.Context, uri string, pos types.Position) ([]types.Location, error) {
	if !c.hasCapability("declarationProvider") {
		logging.Log(logging.LevelDebug, "server does not support declaration")
		return []types.Location{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/declaration", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	return parseLocations(result), nil
}

// GetReferences returns all references to the symbol at position.
// Waits for workspace to be ready and for the file to be indexed before
// issuing the request. For batch operations where the caller has already
// ensured the workspace is warm, use GetReferencesRaw instead.
func (c *LSPClient) GetReferences(ctx context.Context, uri string, pos types.Position, includeDecl bool) ([]types.Location, error) {
	if !c.hasCapability("referencesProvider") {
		logging.Log(logging.LevelDebug, "server does not support references")
		return []types.Location{}, nil
	}

	// Daemon mode: use the warmup gate with extended timeout and readiness checking.
	if c.isDaemon {
		c.syncLeanIndex(ctx, uri)
		return GetReferencesWithWarmup(ctx, c, uri, pos, includeDecl)
	}

	// Direct mode: original behavior ($/progress + WaitForFileIndexed).
	c.waitForWorkspaceReady(ctx)
	if c.IsLean() {
		c.syncLeanIndex(ctx, uri)
		return c.getReferencesInternal(ctx, uri, pos, includeDecl)
	}
	_ = c.WaitForFileIndexed(ctx, uri, 15000)
	return c.getReferencesInternal(ctx, uri, pos, includeDecl)
}

// GetReferencesRaw returns all references without waiting for file indexing.
// The caller is responsible for ensuring the workspace is warm (e.g. by
// calling GetReferences once first to absorb the cold-start cost). Use this
// in batch operations like blast_radius where the warmup is done once
// and per-file waits would multiply the latency by the number of symbols.
func (c *LSPClient) GetReferencesRaw(ctx context.Context, uri string, pos types.Position, includeDecl bool) ([]types.Location, error) {
	if !c.hasCapability("referencesProvider") {
		return []types.Location{}, nil
	}
	return c.getReferencesInternal(ctx, uri, pos, includeDecl)
}

func (c *LSPClient) getReferencesInternal(ctx context.Context, uri string, pos types.Position, includeDecl bool) ([]types.Location, error) {
	result, err := c.sendRequest(ctx, "textDocument/references", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
		"context":      map[string]any{"includeDeclaration": includeDecl},
	})
	if err != nil {
		return nil, err
	}
	refs := parseLocationsFlat(result)
	if !includeDecl && len(refs) > 0 && c.IsHaskell() {
		if defs, defErr := c.GetDefinition(ctx, uri, pos); defErr == nil {
			refs = dropHaskellDeclarations(refs, defs)
		}
	}
	return refs, nil
}

// GetDocumentSymbols returns document symbols normalized to []types.DocumentSymbol.
// The LSP server may return DocumentSymbol[] or SymbolInformation[]; both are
// normalized to the richer DocumentSymbol shape.
func (c *LSPClient) GetDocumentSymbols(ctx context.Context, uri string) ([]types.DocumentSymbol, error) {
	if !c.hasCapability("documentSymbolProvider") {
		logging.Log(logging.LevelDebug, "server does not support documentSymbol")
		return []types.DocumentSymbol{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/documentSymbol", map[string]any{
		"textDocument": map[string]any{"uri": uri},
	})
	if err != nil {
		return nil, err
	}
	if c.isJDTLS() && (result == nil || string(result) == "null" || string(result) == "[]") {
		logging.Log(logging.LevelInfo, fmt.Sprintf("jdtls documentSymbol returned empty for %s (raw: %s)", uri, string(result)))
	}
	syms, err := NormalizeDocumentSymbols(result)
	if c.IsHaskell() {
		syms = unwrapHaskellModule(syms)
		if b, readErr := os.ReadFile(uripkg.URIToPath(uri)); readErr == nil {
			includeHaskellSignatures(syms, strings.Split(string(b), "\n"))
		}
	}
	return syms, err
}

// GetWorkspaceSymbols queries workspace symbols.
func (c *LSPClient) GetWorkspaceSymbols(ctx context.Context, query string) ([]types.SymbolInformation, error) {
	if !c.hasCapability("workspaceSymbolProvider") {
		logging.Log(logging.LevelDebug, "server does not support workspaceSymbol")
		return []types.SymbolInformation{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	if c.IsLean() {
		if !c.hasLeanProject() {
			return []types.SymbolInformation{}, nil
		}
		c.syncLeanIndex(ctx, "")
	}
	result, err := c.sendRequest(ctx, "workspace/symbol", map[string]any{
		"query": query,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.SymbolInformation{}, nil
	}
	var syms []types.SymbolInformation
	if err := json.Unmarshal(result, &syms); err != nil {
		return nil, err
	}
	return syms, nil
}

// PrepareCallHierarchy resolves the call hierarchy item at a position.
// Returns a typed slice or an empty slice if unsupported.
func (c *LSPClient) PrepareCallHierarchy(ctx context.Context, uri string, pos types.Position) ([]types.CallHierarchyItem, error) {
	if !c.hasCapability("callHierarchyProvider") {
		logging.Log(logging.LevelDebug, "server does not support callHierarchy")
		return []types.CallHierarchyItem{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	c.syncLeanIndex(ctx, uri)
	result, err := c.sendRequest(ctx, "textDocument/prepareCallHierarchy", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.CallHierarchyItem{}, nil
	}
	var items []types.CallHierarchyItem
	if err := json.Unmarshal(result, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// GetIncomingCalls returns all callers of the given call hierarchy item.
func (c *LSPClient) GetIncomingCalls(ctx context.Context, item types.CallHierarchyItem) ([]types.CallHierarchyIncomingCall, error) {
	result, err := c.sendRequest(ctx, "callHierarchy/incomingCalls", map[string]any{
		"item": item,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.CallHierarchyIncomingCall{}, nil
	}
	var calls []types.CallHierarchyIncomingCall
	if err := json.Unmarshal(result, &calls); err != nil {
		return nil, err
	}
	return calls, nil
}

// GetOutgoingCalls returns all functions called by the given call hierarchy item.
func (c *LSPClient) GetOutgoingCalls(ctx context.Context, item types.CallHierarchyItem) ([]types.CallHierarchyOutgoingCall, error) {
	result, err := c.sendRequest(ctx, "callHierarchy/outgoingCalls", map[string]any{
		"item": item,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.CallHierarchyOutgoingCall{}, nil
	}
	var calls []types.CallHierarchyOutgoingCall
	if err := json.Unmarshal(result, &calls); err != nil {
		return nil, err
	}
	return calls, nil
}

// GetInlayHints returns inlay hints (inferred type annotations and parameter
// name labels) for a range within a document.
// Returns an empty slice when the server does not support inlayHintProvider.
func (c *LSPClient) GetInlayHints(ctx context.Context, uri string, rng types.Range) ([]types.InlayHint, error) {
	if !c.hasCapability("inlayHintProvider") {
		logging.Log(logging.LevelDebug, "server does not support inlayHint")
		return []types.InlayHint{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/inlayHint", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"range":        rng,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.InlayHint{}, nil
	}
	var hints []types.InlayHint
	if err := json.Unmarshal(result, &hints); err != nil {
		return nil, err
	}
	return hints, nil
}

// PrepareTypeHierarchy resolves the type hierarchy item at a position.
// Returns a typed slice or an empty slice if unsupported.
func (c *LSPClient) PrepareTypeHierarchy(ctx context.Context, uri string, pos types.Position) ([]types.TypeHierarchyItem, error) {
	if !c.hasCapability("typeHierarchyProvider") {
		logging.Log(logging.LevelDebug, "server does not support typeHierarchy")
		return []types.TypeHierarchyItem{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/prepareTypeHierarchy", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.TypeHierarchyItem{}, nil
	}
	var items []types.TypeHierarchyItem
	if err := json.Unmarshal(result, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// GetSupertypes returns all supertypes (parent classes/interfaces) of the given type hierarchy item.
func (c *LSPClient) GetSupertypes(ctx context.Context, item types.TypeHierarchyItem) ([]types.TypeHierarchyItem, error) {
	result, err := c.sendRequest(ctx, "typeHierarchy/supertypes", map[string]any{
		"item": item,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.TypeHierarchyItem{}, nil
	}
	var items []types.TypeHierarchyItem
	if err := json.Unmarshal(result, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// GetSubtypes returns all subtypes (subclasses/implementations) of the given type hierarchy item.
func (c *LSPClient) GetSubtypes(ctx context.Context, item types.TypeHierarchyItem) ([]types.TypeHierarchyItem, error) {
	result, err := c.sendRequest(ctx, "typeHierarchy/subtypes", map[string]any{
		"item": item,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.TypeHierarchyItem{}, nil
	}
	var items []types.TypeHierarchyItem
	if err := json.Unmarshal(result, &items); err != nil {
		return nil, err
	}
	return items, nil
}

// GetSignatureHelp returns signature help at a position.
func (c *LSPClient) GetSignatureHelp(ctx context.Context, uri string, pos types.Position) (any, error) {
	if !c.hasCapability("signatureHelpProvider") {
		logging.Log(logging.LevelDebug, "server does not support signatureHelp")
		return nil, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/signatureHelp", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	if result == nil || string(result) == "null" {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(result, &v); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	return v, nil
}

// FormatDocument formats the entire document.
func (c *LSPClient) FormatDocument(ctx context.Context, uri string, tabSize int, insertSpaces bool) ([]types.TextEdit, error) {
	if !c.hasCapability("documentFormattingProvider") {
		logging.Log(logging.LevelDebug, "server does not support formatting")
		return []types.TextEdit{}, nil
	}
	result, err := c.sendRequest(ctx, "textDocument/formatting", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"options": map[string]any{
			"tabSize":      tabSize,
			"insertSpaces": insertSpaces,
		},
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.TextEdit{}, nil
	}
	var edits []types.TextEdit
	if err := json.Unmarshal(result, &edits); err != nil {
		return nil, err
	}
	return edits, nil
}

// FormatRange formats a range within the document.
func (c *LSPClient) FormatRange(ctx context.Context, uri string, rng types.Range, tabSize int, insertSpaces bool) ([]types.TextEdit, error) {
	if !c.hasCapability("documentRangeFormattingProvider") {
		logging.Log(logging.LevelDebug, "server does not support rangeFormatting")
		return []types.TextEdit{}, nil
	}
	result, err := c.sendRequest(ctx, "textDocument/rangeFormatting", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"range":        rng,
		"options": map[string]any{
			"tabSize":      tabSize,
			"insertSpaces": insertSpaces,
		},
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.TextEdit{}, nil
	}
	var edits []types.TextEdit
	if err := json.Unmarshal(result, &edits); err != nil {
		return nil, err
	}
	return edits, nil
}

// RenameSymbol performs a rename refactor.
func (c *LSPClient) RenameSymbol(ctx context.Context, uri string, pos types.Position, newName string) (any, error) {
	if !c.hasCapability("renameProvider") {
		logging.Log(logging.LevelDebug, "server does not support rename")
		return nil, nil
	}
	c.syncLeanIndex(ctx, uri)
	result, err := c.sendRequest(ctx, "textDocument/rename", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
		"newName":      newName,
	})
	if err != nil {
		return nil, err
	}
	if result == nil || string(result) == "null" {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(result, &v); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	return v, nil
}

// PrepareRename checks if the symbol at position can be renamed.
func (c *LSPClient) PrepareRename(ctx context.Context, uri string, pos types.Position) (any, error) {
	cap := c.getCapabilityRaw("renameProvider")
	switch v := cap.(type) {
	case map[string]any:
		if pp, ok := v["prepareProvider"].(bool); !ok || !pp {
			logging.Log(logging.LevelDebug, "server does not support prepareRename")
			return nil, nil
		}
	case bool:
		// renameProvider: true means rename is supported but no prepareProvider declared.
		logging.Log(logging.LevelDebug, "server does not support prepareRename (renameProvider is bool, no options object)")
		return nil, nil
	case nil:
		logging.Log(logging.LevelDebug, "server does not support rename/prepareRename")
		return nil, nil
	}
	result, err := c.sendRequest(ctx, "textDocument/prepareRename", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	if result == nil || string(result) == "null" {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(result, &v); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	return v, nil
}

// ExecuteCommand runs a workspace command.
func (c *LSPClient) ExecuteCommand(ctx context.Context, command string, args []any) (any, error) {
	result, err := c.sendRequest(ctx, "workspace/executeCommand", map[string]any{
		"command":   command,
		"arguments": args,
	})
	if err != nil {
		return nil, err
	}
	if result == nil || string(result) == "null" {
		return nil, nil
	}
	var v any
	if err := json.Unmarshal(result, &v); err != nil {
		return nil, fmt.Errorf("unmarshal response: %w", err)
	}
	return v, nil
}

// DidChangeWatchedFiles notifies the server of watched file changes.
func (c *LSPClient) DidChangeWatchedFiles(changes []types.FileChangeEvent) error {
	items := make([]map[string]any, len(changes))
	for i, ch := range changes {
		items[i] = map[string]any{
			"uri":  ch.URI,
			"type": ch.Type,
		}
	}
	return c.sendNotification("workspace/didChangeWatchedFiles", map[string]any{
		"changes": items,
	})
}

// applyDocumentChanges handles the documentChanges branch of a WorkspaceEdit.
// documentChanges is (TextDocumentEdit | CreateFile | RenameFile | DeleteFile)[].
// Each entry is discriminated by the presence of a "kind" field.
func (c *LSPClient) applyDocumentChanges(ctx context.Context, dc any) error {
	b, _ := json.Marshal(dc)
	var raw []json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return fmt.Errorf("applyDocumentChanges: documentChanges is not a JSON array: %w", err)
	}
	for _, entry := range raw {
		var disc struct {
			Kind string `json:"kind"`
		}
		if err := json.Unmarshal(entry, &disc); err != nil {
			logging.Log(logging.LevelDebug, fmt.Sprintf("applyDocumentChanges: unmarshal discriminator: %v", err))
			continue
		}
		switch disc.Kind {
		case "create":
			var op struct {
				URI string `json:"uri"`
			}
			if err := json.Unmarshal(entry, &op); err == nil && op.URI != "" {
				path, vErr := uripkg.ValidatePath(uripkg.URIToPath(op.URI), c.rootDir)
				if vErr != nil {
					return fmt.Errorf("applyDocumentChanges create: %w", vErr)
				}
				if _, statErr := os.Stat(path); os.IsNotExist(statErr) {
					if writeErr := os.WriteFile(path, []byte{}, 0644); writeErr != nil {
						return fmt.Errorf("applyDocumentChanges create %s: %w", path, writeErr)
					}
				}
			}
		case "rename":
			var op struct {
				OldURI string `json:"oldUri"`
				NewURI string `json:"newUri"`
			}
			if err := json.Unmarshal(entry, &op); err == nil {
				oldPath, vErr := uripkg.ValidatePath(uripkg.URIToPath(op.OldURI), c.rootDir)
				if vErr != nil {
					return fmt.Errorf("applyDocumentChanges rename (old path): %w", vErr)
				}
				newPath, vErr := uripkg.ValidatePath(uripkg.URIToPath(op.NewURI), c.rootDir)
				if vErr != nil {
					return fmt.Errorf("applyDocumentChanges rename (new path): %w", vErr)
				}
				if renameErr := os.Rename(oldPath, newPath); renameErr != nil {
					return fmt.Errorf("applyDocumentChanges rename %s -> %s: %w", oldPath, newPath, renameErr)
				}
			}
		case "delete":
			var op struct {
				URI string `json:"uri"`
			}
			if err := json.Unmarshal(entry, &op); err == nil && op.URI != "" {
				path, vErr := uripkg.ValidatePath(uripkg.URIToPath(op.URI), c.rootDir)
				if vErr != nil {
					return fmt.Errorf("applyDocumentChanges delete: %w", vErr)
				}
				if removeErr := os.Remove(path); removeErr != nil && !os.IsNotExist(removeErr) {
					return fmt.Errorf("applyDocumentChanges delete %s: %w", path, removeErr)
				}
			}
		default:
			// TextDocumentEdit (no kind field).
			var te struct {
				TextDocument struct {
					URI string `json:"uri"`
				} `json:"textDocument"`
				Edits []textEdit `json:"edits"`
			}
			if err := json.Unmarshal(entry, &te); err == nil && te.TextDocument.URI != "" {
				if err := c.applyEditsToFile(ctx, te.TextDocument.URI, te.Edits); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ApplyWorkspaceEdit applies a workspace edit received from the server or a tool.
// Supports both changes (map<uri, TextEdit[]>) and documentChanges (TextDocumentEdit[]).
func (c *LSPClient) ApplyWorkspaceEdit(ctx context.Context, edit any) error {
	editMap, ok := edit.(map[string]any)
	if !ok {
		// Try re-marshal/unmarshal to get a map.
		b, err := json.Marshal(edit)
		if err != nil {
			return err
		}
		if err := json.Unmarshal(b, &editMap); err != nil {
			return fmt.Errorf("invalid workspace edit: %w", err)
		}
	}

	// Process documentChanges first if present.
	if dc, ok := editMap["documentChanges"]; ok {
		return c.applyDocumentChanges(ctx, dc)
	}

	// Fallback to changes map.
	if changes, ok := editMap["changes"]; ok {
		b, _ := json.Marshal(changes)
		var changeMap map[string][]textEdit
		if err := json.Unmarshal(b, &changeMap); err != nil {
			return err
		}
		for uri, edits := range changeMap {
			if err := c.applyEditsToFile(ctx, uri, edits); err != nil {
				return err
			}
		}
	}
	return nil
}

type textEdit struct {
	Range   types.Range `json:"range"`
	NewText string      `json:"newText"`
}

// ErrFileChanged reports that a file no longer holds the content an edit was
// computed against, so the edit was not written.
var ErrFileChanged = errors.New("the file changed after the edit was planned; nothing was written, re-run the edit against the current content")

// ApplyTextEditIfUnchanged replaces rng in the file at uri with newText, but
// only while the file still holds exactly expected: the bytes rng was computed
// from. A positional edit applied to content that has since changed would land
// at a stale offset and corrupt the file (issue #76), so a mismatch returns
// ErrFileChanged and writes nothing.
//
// The comparison is made on the same read the edit is spliced into, which
// leaves only the moment between that read and the write: a writer landing
// there is still overwritten, since other processes do not share a lock.
func (c *LSPClient) ApplyTextEditIfUnchanged(ctx context.Context, uri string, expected []byte, rng types.Range, newText string) error {
	return c.applyEditsToFileExpecting(ctx, uri, []textEdit{{Range: rng, NewText: newText}}, expected, true)
}

// applyEditsToFile applies text edits in reverse order to a file and sends didChange.
func (c *LSPClient) applyEditsToFile(ctx context.Context, uri string, edits []textEdit) error {
	return c.applyEditsToFileExpecting(ctx, uri, edits, nil, false)
}

// applyEditsToFileExpecting is applyEditsToFile with an optional precondition:
// when check is set, the file must hold exactly expected or nothing is written.
func (c *LSPClient) applyEditsToFileExpecting(ctx context.Context, uri string, edits []textEdit, expected []byte, check bool) error {
	path, err := uripkg.ValidatePath(uripkg.URIToPath(uri), c.rootDir)
	if err != nil {
		return fmt.Errorf("applyEdit: %w", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("applyEdit read %s: %w", path, err)
	}
	if check && !bytes.Equal(data, expected) {
		return fmt.Errorf("applyEdit %s: %w", path, ErrFileChanged)
	}

	// Apply edits in reverse order (bottom-to-top) using the canonical
	// ApplyRangeEdit from internal/uri (L5 deduplication).
	content := string(data)
	for i := len(edits) - 1; i >= 0; i-- {
		content = uripkg.ApplyRangeEdit(content, edits[i].Range, edits[i].NewText)
	}

	newContent := content
	if err := os.WriteFile(path, []byte(newContent), 0644); err != nil {
		return fmt.Errorf("applyEdit write %s: %w", path, err)
	}

	// Send didChange with the incremented version number.
	c.mu.Lock()
	version := 1
	if meta, ok := c.openDocs[uri]; ok {
		meta.version++
		meta.sentHash = sha256.Sum256([]byte(newContent))
		meta.fromDisk = true
		c.openDocs[uri] = meta
		version = meta.version
	}
	c.mu.Unlock()

	return c.sendNotification("textDocument/didChange", map[string]any{
		"textDocument": map[string]any{
			"uri":     uri,
			"version": version,
		},
		"contentChanges": []map[string]any{
			{"text": newContent},
		},
	})
}

// ---- Capability Helpers ----

// methodToCapabilityKey maps an LSP method name to its server capability key.
var lspMethodToCapability = map[string]string{
	"textDocument/documentSymbol":    "documentSymbolProvider",
	"textDocument/definition":        "definitionProvider",
	"textDocument/references":        "referencesProvider",
	"textDocument/implementation":    "implementationProvider",
	"textDocument/typeDefinition":    "typeDefinitionProvider",
	"textDocument/hover":             "hoverProvider",
	"textDocument/completion":        "completionProvider",
	"textDocument/signatureHelp":     "signatureHelpProvider",
	"textDocument/rename":            "renameProvider",
	"textDocument/formatting":        "documentFormattingProvider",
	"textDocument/rangeFormatting":   "documentRangeFormattingProvider",
	"textDocument/codeAction":        "codeActionProvider",
	"textDocument/codeLens":          "codeLensProvider",
	"textDocument/documentHighlight": "documentHighlightProvider",
	"textDocument/declaration":       "declarationProvider",
	"textDocument/diagnostic":        "diagnosticProvider",
	"textDocument/semanticTokens":    "semanticTokensProvider",
	"textDocument/inlayHint":         "inlayHintProvider",
	"callHierarchy/incomingCalls":    "callHierarchyProvider",
	"callHierarchy/outgoingCalls":    "callHierarchyProvider",
	"typeHierarchy/supertypes":       "typeHierarchyProvider",
	"typeHierarchy/subtypes":         "typeHierarchyProvider",
	"workspace/symbol":               "workspaceSymbolProvider",
}

func methodToCapabilityKey(method string) string {
	return lspMethodToCapability[method]
}

// mergeRegisteredCapability merges one dynamic registration into the stored
// capability map without destroying options objects. (issue #37)
// Semantics:
//   - registerOptions present (non-empty, non-null): parse to map[string]any,
//     merge over the existing value (existing options map is the base; new keys
//     win; an existing bool true is treated as an empty base map), store the map.
//   - no registerOptions: if the existing value is a map[string]any, KEEP it
//     unchanged; otherwise set true.
//
// Returns the new value for the key.
func mergeRegisteredCapability(existing any, capKey string, opts json.RawMessage) any {
	trimmed := strings.TrimSpace(string(opts))
	if trimmed != "" && trimmed != "null" {
		var incoming map[string]any
		if err := json.Unmarshal(opts, &incoming); err == nil {
			merged := map[string]any{}
			if base, ok := existing.(map[string]any); ok {
				for k, v := range base {
					merged[k] = v
				}
			}
			// An existing bool true is an empty base map: there are no options to
			// carry over, so the incoming options become the whole value.
			for k, v := range incoming {
				merged[k] = v
			}
			return merged
		}
	}
	// No usable registerOptions: preserve an existing options object rather than
	// clobbering it with bool true (the original issue #37 bug).
	if m, ok := existing.(map[string]any); ok {
		return m
	}
	return true
}

// HasCapability reports whether the server declared the given capability
// (statically in initialize or via client/registerCapability). Exported so
// tool handlers can distinguish "empty result" from "feature unavailable"
// without reaching into the capability internals. (issue #42)
func (c *LSPClient) HasCapability(key string) bool {
	return c.hasCapability(key)
}

// registrationGrace is how long after "initialized" a server may take to
// register its capabilities. A variable so tests can shorten it.
var registrationGrace = 3 * time.Second

// AwaitCapability is HasCapability for a caller about to refuse a request. A
// server may declare its providers with client/registerCapability just after
// startup instead of in its initialize answer (the Dart analysis server takes
// some 50ms), so a missing capability is final only once registrationGrace
// has passed.
func (c *LSPClient) AwaitCapability(ctx context.Context, key string) bool {
	for {
		if c.hasCapability(key) {
			return true
		}
		c.capsMu.RLock()
		started := c.initializedAt
		c.capsMu.RUnlock()
		if started.IsZero() || time.Since(started) >= registrationGrace {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func (c *LSPClient) hasCapability(key string) bool {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	v, ok := c.capabilities[key]
	if !ok {
		return false
	}
	if b, ok := v.(bool); ok {
		return b
	}
	return v != nil
}

// SupportsPullDiagnostics reports whether the server declared the LSP 3.17
// pull-diagnostics capability (diagnosticProvider), either statically in its
// initialize result or through a dynamic client/registerCapability
// notification. Servers in the pull model (for example OmniSharp/C# servers
// and mql-lsp-server) never send textDocument/publishDiagnostics, so this
// capability is the signal that textDocument/diagnostic can be used instead.
// (issue #43)
func (c *LSPClient) SupportsPullDiagnostics() bool {
	return c.hasCapability("diagnosticProvider")
}

// PrefersPullDiagnostics reports whether a pull gives this server's final
// diagnostics for the current document version, so a caller that must know
// the result for an edit (the speculative-session preview) should pull rather
// than wait on the push stream. Only gopls qualifies: its pushes arrive in
// stages, and its pull is synchronous. Pull is not used for other servers
// here, since at least one known implementation hangs (see requestTimeouts).
func (c *LSPClient) PrefersPullDiagnostics() bool {
	return c.isGopls() && c.SupportsPullDiagnostics()
}

func (c *LSPClient) getCapabilityRaw(key string) any {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	return c.capabilities[key]
}

// GetCapabilities returns a shallow copy of the server's capability map.
// The map reflects what the server advertised in the initialize response.
func (c *LSPClient) GetCapabilities() map[string]any {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	out := make(map[string]any, len(c.capabilities))
	for k, v := range c.capabilities {
		out[k] = v
	}
	return out
}

// ServerBinary returns the base name of the server executable this client
// launched, without a Windows ".exe" suffix. Empty for daemon and passive
// clients, which connect to a server they did not start.
func (c *LSPClient) ServerBinary() string {
	if c.serverPath == "" {
		return ""
	}
	return strings.TrimSuffix(filepath.Base(c.serverPath), ".exe")
}

// ServerName names the server for output: the name it reported in
// serverInfo, else its executable, else (for a daemon client) the executable
// the daemon runs. pyright and typescript-language-server report no
// serverInfo, and a daemon client launched nothing itself, so without the
// fallbacks they were listed with an empty name.
func (c *LSPClient) ServerName() string {
	if name, _ := c.GetServerInfo(); name != "" {
		return name
	}
	if b := c.ServerBinary(); b != "" {
		return b
	}
	if c.daemonInfo != nil && len(c.daemonInfo.Command) > 0 {
		return strings.TrimSuffix(filepath.Base(c.daemonInfo.Command[0]), ".exe")
	}
	return ""
}

// GetServerInfo returns the server name and version from the initialize response.
// Both fields may be empty if the server did not advertise serverInfo.
func (c *LSPClient) GetServerInfo() (name, version string) {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	return c.serverName, c.serverVersion
}

// workspaceFolder is a single LSP workspace folder entry.
type workspaceFolder struct {
	URI  string `json:"uri"`
	Name string `json:"name"`
}

// GetWorkspaceFolders returns the current list of workspace folders.
func (c *LSPClient) GetWorkspaceFolders() []workspaceFolder {
	c.capsMu.RLock()
	defer c.capsMu.RUnlock()
	out := make([]workspaceFolder, len(c.workspaceFolders))
	copy(out, c.workspaceFolders)
	return out
}

// AddWorkspaceFolder adds a directory to the workspace via
// workspace/didChangeWorkspaceFolders. The LSP server re-indexes the new root
// and cross-folder references become available immediately.
func (c *LSPClient) AddWorkspaceFolder(ctx context.Context, path string) error {
	folderURI := PathToFileURI(path)
	folder := workspaceFolder{URI: folderURI, Name: path}

	c.capsMu.Lock()
	for _, f := range c.workspaceFolders {
		if f.URI == folderURI {
			c.capsMu.Unlock()
			return nil // already present
		}
	}
	c.workspaceFolders = append(c.workspaceFolders, folder)
	c.capsMu.Unlock()

	if err := c.sendNotification("workspace/didChangeWorkspaceFolders", map[string]any{
		"event": map[string]any{
			"added":   []workspaceFolder{folder},
			"removed": []workspaceFolder{},
		},
	}); err != nil {
		return err
	}

	// Extend the auto-watcher to cover the new folder without restarting it.
	// C1: addWatcherRoot adds the new path to the existing watcher goroutine
	// so the original workspace root remains watched.
	c.addWatcherRoot(path)
	return nil
}

// RemoveWorkspaceFolder removes a directory from the workspace via
// workspace/didChangeWorkspaceFolders.
func (c *LSPClient) RemoveWorkspaceFolder(ctx context.Context, path string) error {
	folderURI := PathToFileURI(path)
	folder := workspaceFolder{URI: folderURI, Name: path}

	c.capsMu.Lock()
	found := false
	updated := c.workspaceFolders[:0]
	for _, f := range c.workspaceFolders {
		if f.URI == folderURI {
			found = true
		} else {
			updated = append(updated, f)
		}
	}
	if !found {
		c.capsMu.Unlock()
		return nil // not present, nothing to do
	}
	c.workspaceFolders = updated
	c.capsMu.Unlock()

	return c.sendNotification("workspace/didChangeWorkspaceFolders", map[string]any{
		"event": map[string]any{
			"added":   []workspaceFolder{},
			"removed": []workspaceFolder{folder},
		},
	})
}

// watcherSkipDirs are directory names that the auto-watcher skips entirely.
// These directories change frequently but are not part of the source index.
var watcherSkipDirs = map[string]bool{
	".git":         true,
	"node_modules": true,
	"target":       true,
	"build":        true,
	"dist":         true,
	"vendor":       true,
	"__pycache__":  true,
	".venv":        true,
	"venv":         true,
	".next":        true,
	".cache":       true,
	// Cabal build output.
	"dist-newstyle": true,
	".idea":         true,
	".vscode":       true,
}

// Watcher fd-bounding limits (issue #18). On macOS the fsnotify kqueue backend
// opens one file descriptor per file in every watched directory, so an
// unbounded walk over a tree containing large data/cache directories (browser
// profiles, leveldb, etc.) can peg kern.maxfilesperproc and exhaust the
// system-wide file table. These caps skip pathologically large directories and
// bound the total number of watched entries.
const (
	defaultWatchMaxDirEntries = 2048  // skip any single directory larger than this
	defaultWatchMaxEntries    = 50000 // global budget on total watched entries (~fds on macOS)
)

// watcherLimits are the resolved fd-bounding limits for the auto-watcher.
type watcherLimits struct {
	maxDirEntries int
	maxEntries    int
}

// loadWatcherLimits reads the watcher caps, allowing env overrides for power
// users on very large source trees. A non-positive or unparseable value keeps
// the default.
func loadWatcherLimits() watcherLimits {
	lim := watcherLimits{maxDirEntries: defaultWatchMaxDirEntries, maxEntries: defaultWatchMaxEntries}
	if n, err := strconv.Atoi(os.Getenv("AGENT_LSP_WATCH_MAX_DIR_ENTRIES")); err == nil && n > 0 {
		lim.maxDirEntries = n
	}
	if n, err := strconv.Atoi(os.Getenv("AGENT_LSP_WATCH_MAX_ENTRIES")); err == nil && n > 0 {
		lim.maxEntries = n
	}
	return lim
}

// watcherDisabled reports whether the auto-watcher is turned off entirely via
// AGENT_LSP_DISABLE_WATCHER (an escape hatch for workspaces where per-file
// watching is undesirable). Clients still receive explicit did_change_watched_files.
func watcherDisabled() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("AGENT_LSP_DISABLE_WATCHER"))) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

// Runtime fd guard (issue #18). The startup caps bound the initial walk, but the
// fsnotify kqueue backend also opens an fd for each file created at runtime in an
// already-watched directory, which the startup budget cannot see. The guard
// measures the process's actual open-fd count on a timer and tears the watcher
// down before fd pressure can approach the per-process limit. FSEvents would
// avoid per-file fds entirely, but it requires cgo and would break this project's
// CGO_ENABLED=0 cross-compiled release, so the guard is the pure-Go equivalent.
const (
	defaultWatchMaxFDs   = 60000            // tear the watcher down above this many process fds
	watchFDCheckInterval = 30 * time.Second // how often the guard samples the fd count
)

// loadWatchMaxFDs returns the fd-guard threshold, allowing an env override.
func loadWatchMaxFDs() int {
	if n, err := strconv.Atoi(os.Getenv("AGENT_LSP_WATCH_MAX_FDS")); err == nil && n > 0 {
		return n
	}
	return defaultWatchMaxFDs
}

// openFDCount returns the number of open file descriptors held by this process,
// or -1 when it cannot be determined (e.g. Windows, where the kqueue per-file-fd
// problem does not exist). Reading the fd directory is a cheap, pure-Go syscall
// and the fd count is the exact resource that exhaustion consumes.
//
// It reads raw entry names via Readdirnames rather than os.ReadDir: on macOS
// os.ReadDir stats every /dev/fd/N entry, and under fd pressure (exactly when
// this guard matters) some of those stats fail, making ReadDir return an error
// and hiding the count. Readdirnames does not stat. The directory's own read fd
// is subtracted so the count reflects fds held before the check.
func openFDCount() int {
	for _, dir := range []string{"/proc/self/fd", "/dev/fd"} {
		f, err := os.Open(dir)
		if err != nil {
			continue
		}
		names, err := f.Readdirnames(-1)
		_ = f.Close()
		if err != nil {
			continue
		}
		if n := len(names) - 1; n >= 0 { // minus the fd opened to read the dir
			return n
		}
		return 0
	}
	return -1
}

// addWatchedTree walks root and registers each eligible directory with w,
// honoring watcherSkipDirs, the hidden-dir rule, and the fd-bounding limits
// (issue #18). A directory with more than lim.maxDirEntries entries is skipped
// along with its subtree (it would open that many kqueue fds on macOS); once the
// running total exceeds lim.maxEntries the walk stops. startTotal carries a
// count in from a prior root; the new running total is returned.
func addWatchedTree(w *fsnotify.Watcher, root string, lim watcherLimits, startTotal int) int {
	total := startTotal
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		name := d.Name()
		if watcherSkipDirs[name] || (strings.HasPrefix(name, ".") && name != ".") {
			return filepath.SkipDir
		}
		entries, rerr := os.ReadDir(path)
		n := 0
		if rerr == nil {
			n = len(entries)
		}
		if n > lim.maxDirEntries {
			logging.Log(logging.LevelWarning, fmt.Sprintf("auto-watcher: skipping large directory (%d entries > %d limit): %s", n, lim.maxDirEntries, path))
			return filepath.SkipDir
		}
		if total+n > lim.maxEntries {
			logging.Log(logging.LevelWarning, fmt.Sprintf("auto-watcher: watch budget of %d entries reached; remaining files rely on explicit did_change_watched_files (raise AGENT_LSP_WATCH_MAX_ENTRIES to extend)", lim.maxEntries))
			return filepath.SkipAll
		}
		if w.Add(path) == nil {
			total += n
		}
		return nil
	})
	return total
}

// GetDocumentHighlights returns all occurrences of the symbol at the given
// position within the same document. Each highlight includes a range and an
// optional kind (Text=1, Read=2, Write=3). Returns an empty slice when the
// server does not support documentHighlightProvider.
func (c *LSPClient) GetDocumentHighlights(ctx context.Context, uri string, pos types.Position) ([]types.DocumentHighlight, error) {
	if !c.hasCapability("documentHighlightProvider") {
		logging.Log(logging.LevelDebug, "server does not support documentHighlight")
		return []types.DocumentHighlight{}, nil
	}
	c.ensureWorkspaceReady(ctx)
	result, err := c.sendRequest(ctx, "textDocument/documentHighlight", map[string]any{
		"textDocument": map[string]any{"uri": uri},
		"position":     pos,
	})
	if err != nil {
		return nil, err
	}
	if result == nil {
		return []types.DocumentHighlight{}, nil
	}
	var highlights []types.DocumentHighlight
	if err := json.Unmarshal(result, &highlights); err != nil {
		return nil, err
	}
	return highlights, nil
}

// startWatcher starts an auto-watcher on rootDir that notifies the LSP server
// whenever files change on disk — keeping the index fresh without manual
// did_change_watched_files calls. Uses a 150ms debounce to batch rapid edits.
// A previous watcher (if any) is stopped first.
func (c *LSPClient) startWatcher(rootDir string) {
	if watcherDisabled() {
		logging.Log(logging.LevelInfo, "auto-watcher: disabled via AGENT_LSP_DISABLE_WATCHER; relying on explicit did_change_watched_files")
		return
	}
	lim := loadWatcherLimits()

	c.watcherMu.Lock()
	c.stopWatcherLocked()
	stop := make(chan struct{})
	c.watcherStop = stop
	c.watcherMu.Unlock()

	go func() {
		defer func() {
			if r := recover(); r != nil {
				logging.Log(logging.LevelError, fmt.Sprintf("startWatcher panic: %v\n%s", r, debug.Stack()))
			}
		}()
		watcher, err := fsnotify.NewWatcher()
		if err != nil {
			logging.Log(logging.LevelDebug, "auto-watcher: failed to create watcher: "+err.Error())
			return
		}
		// Register Close first so nil-assignment defer (registered after) runs first (LIFO).
		defer watcher.Close()
		c.watcherMu.Lock()
		c.watcher = watcher
		c.watcherMu.Unlock()
		defer func() {
			c.watcherMu.Lock()
			c.watcher = nil
			c.watcherMu.Unlock()
		}()

		// Walk the workspace and add all non-excluded directories, bounded so a
		// large data/cache tree cannot exhaust the fd table on macOS (issue #18).
		watched := addWatchedTree(watcher, rootDir, lim, 0)
		logging.Log(logging.LevelDebug, fmt.Sprintf("auto-watcher: watching ~%d entries under %s", watched, rootDir))

		// debounce: collect events for 150ms then flush as a batch. The timer
		// only signals this loop (flushC); flush runs here, never on the
		// timer's goroutine, because it swaps pending while the loop writes
		// to it (a data race when flush ran from time.AfterFunc).
		const debounce = 150 * time.Millisecond
		pending := make(map[string]fsnotify.Op)
		var timer *time.Timer
		var flushC <-chan time.Time
		flush := func() {
			if len(pending) == 0 {
				return
			}
			changes := make([]types.FileChangeEvent, 0, len(pending))
			for path, op := range pending {
				changeType := 2 // Changed
				if op&fsnotify.Create != 0 {
					changeType = 1 // Created
				} else if op&(fsnotify.Remove|fsnotify.Rename) != 0 {
					changeType = 3 // Deleted
				}
				changes = append(changes, types.FileChangeEvent{
					URI:  PathToFileURI(path),
					Type: changeType,
				})
			}
			pending = make(map[string]fsnotify.Op)
			if err := c.DidChangeWatchedFiles(changes); err != nil {
				logging.Log(logging.LevelDebug, "auto-watcher: didChangeWatchedFiles error: "+err.Error())
			}
			c.resyncOpenDocsFromDisk(changes)
			// Notify proactive file-change subscribers.
			c.watcherMu.Lock()
			cbs := make([]*fileChangeSub, len(c.fileChangeCbs))
			copy(cbs, c.fileChangeCbs)
			c.watcherMu.Unlock()
			for _, sub := range cbs {
				sub.cb(changes)
			}
			// Invalidate cached references. A changed file can add or remove
			// references to symbols declared in any other file, so evicting
			// only its own entries left stale "no callers" answers.
			if c.refCache != nil && len(changes) > 0 {
				c.refCache.InvalidateAll()
			}
		}

		// Runtime fd guard: the startup walk is bounded, but fsnotify opens a
		// per-file fd for each file created at runtime in an already-watched
		// directory. Sample the process fd count and tear down before it can
		// approach the per-process limit (issue #18).
		maxFDs := loadWatchMaxFDs()
		fdTicker := time.NewTicker(watchFDCheckInterval)
		defer fdTicker.Stop()

		for {
			select {
			case <-flushC:
				flushC = nil
				flush()
			case <-stop:
				if timer != nil {
					timer.Stop()
				}
				flush()
				return
			case <-fdTicker.C:
				if n := openFDCount(); n > maxFDs {
					logging.Log(logging.LevelWarning, fmt.Sprintf("auto-watcher: process holds %d open fds (> %d limit); disabling watcher to prevent fd exhaustion (issue #18). Files now rely on explicit did_change_watched_files (raise AGENT_LSP_WATCH_MAX_FDS to extend).", n, maxFDs))
					if timer != nil {
						timer.Stop()
					}
					flush()
					return // deferred watcher.Close() releases the leaked fds
				}
			case event, ok := <-watcher.Events:
				if !ok {
					return
				}
				// Skip directory events and hidden files.
				name := filepath.Base(event.Name)
				if strings.HasPrefix(name, ".") {
					continue
				}
				pending[event.Name] = pending[event.Name] | event.Op
				// If a new directory was created, add it to the watcher, unless it
				// is oversized (a runtime-created cache dir would open that many
				// kqueue fds on macOS, issue #18).
				if event.Op&fsnotify.Create != 0 {
					if info, err := os.Stat(event.Name); err == nil && info.IsDir() && !watcherSkipDirs[name] {
						if entries, rerr := os.ReadDir(event.Name); rerr == nil && len(entries) <= lim.maxDirEntries {
							_ = watcher.Add(event.Name)
						}
					}
				}
				if timer != nil {
					timer.Stop()
				}
				timer = time.NewTimer(debounce)
				flushC = timer.C
			case err, ok := <-watcher.Errors:
				if !ok {
					return
				}
				logging.Log(logging.LevelDebug, "auto-watcher error: "+err.Error())
			}
		}
	}()
}

// stopWatcher stops the auto-watcher if one is running.
func (c *LSPClient) stopWatcher() {
	c.watcherMu.Lock()
	c.stopWatcherLocked()
	c.watcherMu.Unlock()
}

// stopWatcherLocked is the lock-free inner body of stopWatcher.
// Caller must hold c.watcherMu.
func (c *LSPClient) stopWatcherLocked() {
	if c.watcherStop != nil {
		close(c.watcherStop)
		c.watcherStop = nil
	}
}

// addWatcherRoot adds path and its subdirectories to the existing running
// watcher. It is a no-op if no watcher is running (c.watcher == nil).
// This allows AddWorkspaceFolder to extend coverage without restarting
// the watcher and losing the original workspace root.
func (c *LSPClient) addWatcherRoot(path string) {
	c.watcherMu.Lock()
	w := c.watcher
	c.watcherMu.Unlock()
	if w == nil {
		return
	}
	// Bounded walk so extending coverage to a new workspace folder cannot
	// exhaust the fd table on macOS (issue #18).
	addWatchedTree(w, path, loadWatcherLimits(), 0)
}

// GetSemanticTokenLegend returns the token type and modifier name arrays
// captured from the initialize response. Returns nil slices if the server
// did not advertise semanticTokensProvider.
func (c *LSPClient) GetSemanticTokenLegend() (tokenTypes []string, tokenModifiers []string) {
	c.legendMu.RLock()
	defer c.legendMu.RUnlock()
	return c.legendTypes, c.legendModifiers
}

// GetSemanticTokens sends textDocument/semanticTokens/range for the given range.
// Falls back to textDocument/semanticTokens/full when range is unsupported.
// Returns decoded tokens with absolute 1-based positions and human-readable
// type/modifier names resolved from the legend captured during Initialize.
func (c *LSPClient) GetSemanticTokens(ctx context.Context, uri string, rng types.Range) ([]types.SemanticToken, error) {
	// Check capability: semanticTokensProvider may be bool, object, or absent.
	cap := c.getCapabilityRaw("semanticTokensProvider")
	if cap == nil {
		logging.Log(logging.LevelDebug, "server does not support semanticTokens")
		return []types.SemanticToken{}, nil
	}
	c.ensureWorkspaceReady(ctx)

	c.legendMu.RLock()
	tokenTypes := make([]string, len(c.legendTypes))
	copy(tokenTypes, c.legendTypes)
	tokenModifiers := make([]string, len(c.legendModifiers))
	copy(tokenModifiers, c.legendModifiers)
	c.legendMu.RUnlock()

	// Try range request first; fall back to full if not supported.
	useRange := false
	switch v := cap.(type) {
	case map[string]any:
		if req, ok := v["requests"].(map[string]any); ok {
			_, useRange = req["range"]
		}
	case bool:
		// bool capability: full is implied, range may not be.
		useRange = false
	}

	var raw json.RawMessage
	var err error
	if useRange {
		raw, err = c.sendRequest(ctx, "textDocument/semanticTokens/range", map[string]any{
			"textDocument": map[string]any{"uri": uri},
			"range":        rng,
		})
	} else {
		raw, err = c.sendRequest(ctx, "textDocument/semanticTokens/full", map[string]any{
			"textDocument": map[string]any{"uri": uri},
		})
	}
	if err != nil {
		return nil, err
	}
	if raw == nil || string(raw) == "null" {
		return []types.SemanticToken{}, nil
	}

	var result struct {
		Data []int `json:"data"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("unmarshal semanticTokens response: %w", err)
	}

	return decodeSemanticTokens(result.Data, tokenTypes, tokenModifiers), nil
}

// decodeSemanticTokens converts the flat delta-encoded int array from LSP into
// absolute-position SemanticToken values. The LSP spec encodes tokens as a
// flat []int with 5 integers per token:
//
//	[deltaLine, deltaStartChar, length, tokenTypeIndex, tokenModifierBitmask]
//
// Positions are delta-encoded: deltaLine is relative to previous token's line;
// deltaStartChar is relative to previous token's startChar on the SAME line
// (resets to absolute when line changes).
func decodeSemanticTokens(data []int, tokenTypes []string, tokenModifiers []string) []types.SemanticToken {
	tokens := make([]types.SemanticToken, 0, len(data)/5)
	prevLine := 0
	prevChar := 0
	for i := 0; i+4 < len(data); i += 5 {
		deltaLine := data[i]
		deltaChar := data[i+1]
		length := data[i+2]
		typeIdx := data[i+3]
		modBitmask := data[i+4]

		if deltaLine > 0 {
			prevLine += deltaLine
			prevChar = deltaChar
		} else {
			prevChar += deltaChar
		}

		tokenType := ""
		if typeIdx >= 0 && typeIdx < len(tokenTypes) {
			tokenType = tokenTypes[typeIdx]
		}

		var modifiers []string
		for bit := 0; bit < len(tokenModifiers); bit++ {
			if modBitmask&(1<<bit) != 0 {
				modifiers = append(modifiers, tokenModifiers[bit])
			}
		}
		if modifiers == nil {
			modifiers = []string{}
		}

		tokens = append(tokens, types.SemanticToken{
			Line:      prevLine + 1,
			Character: prevChar + 1,
			Length:    length,
			TokenType: tokenType,
			Modifiers: modifiers,
		})
	}
	return tokens
}

// ---- Parse Helpers ----
//
// LSP location responses come in multiple shapes depending on the server
// and method: a single Location, a []Location, or a []LocationLink (which
// has targetUri/targetRange instead of uri/range). The parsers below
// normalize all variants into []types.Location for a consistent API.

// parseLocations parses an LSP response that can be a Location, []Location, or []LocationLink.
func parseLocations(raw json.RawMessage) []types.Location {
	if raw == nil || string(raw) == "null" {
		return []types.Location{}
	}

	// Try array first.
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err == nil {
		return parseLocationItems(items)
	}

	// Single location object.
	var loc locationOrLink
	if err := json.Unmarshal(raw, &loc); err == nil {
		if l := loc.toLocation(); l != nil {
			return []types.Location{*l}
		}
	}
	return []types.Location{}
}

// parseLocationsFlat parses a flat []Location array (e.g. references response).
func parseLocationsFlat(raw json.RawMessage) []types.Location {
	if raw == nil || string(raw) == "null" {
		return []types.Location{}
	}
	var locs []types.Location
	if err := json.Unmarshal(raw, &locs); err != nil {
		return []types.Location{}
	}
	return locs
}

func parseLocationItems(items []json.RawMessage) []types.Location {
	out := make([]types.Location, 0, len(items))
	for _, item := range items {
		var loc locationOrLink
		if err := json.Unmarshal(item, &loc); err == nil {
			if l := loc.toLocation(); l != nil {
				out = append(out, *l)
			}
		}
	}
	return out
}

// locationOrLink handles both Location and LocationLink shapes.
type locationOrLink struct {
	// Location fields
	URI   string      `json:"uri"`
	Range types.Range `json:"range"`
	// LocationLink fields
	TargetURI   string      `json:"targetUri"`
	TargetRange types.Range `json:"targetRange"`
}

func (l *locationOrLink) toLocation() *types.Location {
	if l.TargetURI != "" {
		return &types.Location{URI: l.TargetURI, Range: l.TargetRange}
	}
	if l.URI != "" {
		return &types.Location{URI: l.URI, Range: l.Range}
	}
	return nil
}

// removeEnv returns a copy of env with all entries for the given key removed.
func removeEnv(env []string, key string) []string {
	prefix := key + "="
	out := make([]string, 0, len(env))
	for _, e := range env {
		if !strings.HasPrefix(e, prefix) {
			out = append(out, e)
		}
	}
	return out
}
