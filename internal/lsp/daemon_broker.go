// daemon_broker.go implements the persistent daemon broker subprocess.
// It owns the language server process, listens on a Unix socket, and proxies
// JSON-RPC between connected agent-lsp clients and the single language server.
//
// Invoked as: agent-lsp daemon-broker --root-dir=X --language=Y --command=Z
//
// Lifecycle:
//  1. Start the language server (pyright/tsserver) as a child process
//  2. Perform LSP initialize with rootDir
//  3. Listen on a Unix domain socket
//  4. Accept connections, proxy JSON-RPC bidirectionally
//  5. Run warmup gate; set ready=true in daemon.json on completion
//  6. Auto-exit after 30 minutes of no connected clients
//  7. Handle SIGTERM: shutdown LSP, undo the scope, cleanup files, exit
package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
)

const (
	daemonInactivityTimeout = 30 * time.Minute
	daemonReadyPollInterval = 5 * time.Second
)

// BrokerConfig holds the configuration for a daemon broker instance.
type BrokerConfig struct {
	RootDir    string
	LanguageID string
	Command    []string // e.g. ["pyright-langserver", "--stdio"]
	// Settings and InitOptions are the server entry's settings and
	// initialization_options (see LSPClient.SetServerSettings).
	Settings    map[string]any
	InitOptions any
}

// brokerServerSettings is the file a broker reads its server settings from.
// Settings go through a file in the daemon's state directory, not the broker's
// command line, where every local user could read them in a process list.
type brokerServerSettings struct {
	Settings    map[string]any `json:"settings,omitempty"`
	InitOptions any            `json:"initialization_options,omitempty"`
}

// writeBrokerSettings writes settings for a broker to its state directory and
// returns the file's path, or "" when there is nothing to pass.
func writeBrokerSettings(rootDir, languageID string, settings map[string]any, initOptions any) (string, error) {
	if len(settings) == 0 && initOptions == nil {
		return "", nil
	}
	dir := DaemonDir(rootDir, languageID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	data, err := json.Marshal(brokerServerSettings{Settings: settings, InitOptions: initOptions})
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, "server-settings.json")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", err
	}
	return path, nil
}

// ReadBrokerSettings loads the file written by writeBrokerSettings.
func ReadBrokerSettings(path string) (map[string]any, any, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var s brokerServerSettings
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, nil, err
	}
	return s.Settings, s.InitOptions, nil
}

// RunBroker is the main entrypoint for the daemon-broker subprocess.
// It blocks until the broker exits (inactivity timeout, SIGTERM, or server crash).
func RunBroker(cfg BrokerConfig) error {
	dir := DaemonDir(cfg.RootDir, cfg.LanguageID)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return fmt.Errorf("daemon: failed to create state dir: %w", err)
	}

	socketPath := filepath.Join(dir, "daemon.sock")
	pidPath := filepath.Join(dir, "daemon.pid")

	// Remove stale socket if exists.
	os.Remove(socketPath)

	// Write PID file.
	if err := os.WriteFile(pidPath, []byte(strconv.Itoa(os.Getpid())), 0644); err != nil {
		return fmt.Errorf("daemon: failed to write PID file: %w", err)
	}

	// Build the in-memory info but DO NOT persist it yet.
	//
	// Race-condition note: writing daemon.json here (the original
	// behaviour) is unsafe. The parent's FindRunningDaemon dials the
	// socket to verify aliveness and wipes the registry on failure;
	// while we're still inside client.Initialize (which can take
	// 30-60+s for Python projects) the socket isn't yet bound, the
	// dial fails, and the parent kills our daemon.json out from under
	// us. We move the WriteDaemonInfo call to AFTER the listener
	// binds so the registry only appears once it's connectable.
	info := &DaemonInfo{
		RootDir:      cfg.RootDir,
		LanguageID:   cfg.LanguageID,
		Command:      cfg.Command,
		SocketPath:   socketPath,
		PID:          os.Getpid(),
		Ready:        false,
		StartTime:    time.Now(),
		LastActivity: time.Now(),
		Protocol:     BrokerProtocol,
	}
	var infoMu sync.Mutex // protects writes to info fields

	// Track active connections. Declared before the server starts, because
	// the server can publish diagnostics as soon as it is initialized.
	var (
		connMu      sync.Mutex
		connections = make(map[*brokerConn]struct{})
		connCount   atomic.Int32
		lastDisconn = time.Now()
	)

	// Start language server.
	logging.Log(logging.LevelInfo, fmt.Sprintf("daemon: NewLSPClient cmd=%v", cfg.Command))
	client := NewLSPClient(cfg.Command[0], cfg.Command[1:])
	client.SetServerSettings(cfg.Settings, cfg.InitOptions)
	// Pass the server's pushed diagnostics on to every connected client,
	// unchanged (the version they carry is what clients check freshness by).
	client.SetDiagnosticsRelay(func(params json.RawMessage) {
		msg, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "method": "textDocument/publishDiagnostics", "params": params})
		if err != nil {
			return
		}
		connMu.Lock()
		defer connMu.Unlock()
		for bc := range connections {
			bc.relay(msg)
		}
	})
	ctx := context.Background()
	logging.Log(logging.LevelInfo, fmt.Sprintf("daemon: calling client.Initialize rootDir=%q", cfg.RootDir))
	if err := client.Initialize(ctx, cfg.RootDir); err != nil {
		logging.Log(logging.LevelInfo, fmt.Sprintf("daemon: Initialize FAILED: %v", err))
		cleanup(dir)
		return fmt.Errorf("daemon: LSP initialize failed: %w", err)
	}
	logging.Log(logging.LevelInfo, "daemon: client.Initialize returned ok")

	// Listen on Unix socket BEFORE publishing daemon.json so the
	// registry is only visible once we can actually be connected to.
	logging.Log(logging.LevelInfo, fmt.Sprintf("daemon: net.Listen unix socket=%q", socketPath))
	listener, err := net.Listen("unix", socketPath)
	if err != nil {
		logging.Log(logging.LevelInfo, fmt.Sprintf("daemon: net.Listen FAILED: %v", err))
		_ = client.Shutdown(ctx)
		cleanup(dir)
		return fmt.Errorf("daemon: failed to listen on socket: %w", err)
	}
	logging.Log(logging.LevelInfo, "daemon: net.Listen ok, defer Close set")
	defer listener.Close()

	// Publish daemon.json now that the socket is bound.
	logging.Log(logging.LevelInfo, "daemon: WriteDaemonInfo")
	if err := WriteDaemonInfo(info); err != nil {
		_ = listener.Close()
		cleanup(dir)
		return fmt.Errorf("daemon: failed to write info: %w", err)
	}

	// Start warmup in background. Updates daemon.json with ready=true
	// once the workspace has finished indexing.
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logging.Log(logging.LevelWarning, fmt.Sprintf("daemon: panic in warmup goroutine: %v", r))
			}
		}()

		// Wait for workspace readiness using $/progress tokens first.
		client.WaitForWorkspaceReadyTimeout(ctx, 10*time.Minute)

		// Mark ready.
		infoMu.Lock()
		info.Ready = true
		info.LastActivity = time.Now()
		if err := WriteDaemonInfo(info); err != nil {
			logging.Log(logging.LevelWarning, fmt.Sprintf("daemon: failed to write ready flag: %v", err))
		}
		infoMu.Unlock()
		logging.Log(logging.LevelDebug, "daemon: workspace indexed, marked ready")
	}()

	// Accept connections in a goroutine.
	newConns := make(chan net.Conn, 8)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logging.Log(logging.LevelWarning, fmt.Sprintf("daemon: panic in socket accept goroutine: %v", r))
			}
		}()

		for {
			conn, err := listener.Accept()
			if err != nil {
				return // listener closed
			}
			newConns <- conn
		}
	}()

	// Handle SIGTERM for graceful shutdown.
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	// Inactivity timer.
	inactivityTicker := time.NewTicker(30 * time.Second)
	defer inactivityTicker.Stop()

	// Documents open on the server, counted across connections.
	docs := newBrokerDocs()

	// StopDaemon waits for this. A server that has not shut down after 3
	// seconds is killed. A context would not do: a write to a server that no
	// longer reads its input does not end with it, only with the process.
	shutdownServer := func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			_ = client.Shutdown(ctx)
		}()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			client.killProcess()
		}
	}

	// Main event loop.
	for {
		select {
		case conn := <-newConns:
			bc := newBrokerConn(conn)
			connMu.Lock()
			connections[bc] = struct{}{}
			connCount.Add(1)
			connMu.Unlock()

			infoMu.Lock()
			info.LastActivity = time.Now()
			_ = WriteDaemonInfo(info)
			infoMu.Unlock()

			go func(c *brokerConn) {
				defer func() {
					if r := recover(); r != nil {
						logging.Log(logging.LevelWarning, fmt.Sprintf("daemon: panic in broker connection handler: %v", r))
					}
				}()
				handleBrokerConnection(ctx, c, client, docs)
				connMu.Lock()
				delete(connections, c)
				connCount.Add(-1)
				lastDisconn = time.Now()
				connMu.Unlock()
			}(bc)

		case <-inactivityTicker.C:
			connMu.Lock()
			idle := connCount.Load() == 0 && time.Since(lastDisconn) >= daemonInactivityTimeout
			connMu.Unlock()
			if idle {
				logging.Log(logging.LevelDebug, "daemon: inactivity timeout, shutting down")
				shutdownServer()
				cleanup(dir)
				return nil
			}

		case sig := <-sigCh:
			logging.Log(logging.LevelDebug, fmt.Sprintf("daemon: received %s, shutting down", sig))
			shutdownServer()
			connMu.Lock()
			for c := range connections {
				c.close()
			}
			connMu.Unlock()
			cleanup(dir)
			return nil
		}
	}
}

// handleBrokerConnection proxies JSON-RPC between a connected client and the
// language server. The connection uses Content-Length framing (same as LSP stdio).
// ctx is the broker's lifecycle context; forwarded requests are cancelled when
// the broker shuts down.
func handleBrokerConnection(ctx context.Context, bc *brokerConn, client *LSPClient, docs *brokerDocs) {
	defer bc.close()
	// The documents this connection opened. When it goes away, those no
	// other connection has open are closed on the server: left open, the
	// server kept serving their old text, and the next agent-lsp to connect
	// got answers that did not match the files on disk.
	opened := map[string]int{}
	defer func() {
		for _, uri := range docs.release(opened) {
			_ = client.sendNotification("textDocument/didClose", map[string]any{
				"textDocument": map[string]any{"uri": uri},
			})
		}
	}()

	reader := bufio.NewReader(bc.conn)

	for {
		// Read a Content-Length framed message from the client.
		msg, err := readFramedMessage(reader)
		if err != nil {
			return // client disconnected
		}

		// Parse to determine if it's a request or notification.
		var envelope struct {
			ID     json.RawMessage `json:"id,omitempty"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params,omitempty"`
		}
		if err := json.Unmarshal(msg, &envelope); err != nil {
			continue
		}

		if envelope.ID != nil && envelope.Method == brokerCapabilitiesMethod {
			// Answered by the broker: the server's capabilities, so the
			// client knows which requests it serves (pull diagnostics among
			// them) instead of assuming everything.
			response, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": envelope.ID, "result": client.GetCapabilities()})
			if !bc.send(response) {
				return
			}
			continue
		}
		if envelope.ID != nil {
			// It's a request: forward to LSP server and send response back.
			var params any
			if envelope.Params != nil {
				_ = json.Unmarshal(envelope.Params, &params)
			}
			logging.Log(logging.LevelDebug, fmt.Sprintf("broker: forwarding request %s (id=%s)", envelope.Method, string(envelope.ID)))
			result, err := client.sendRequest(ctx, envelope.Method, params)
			var response []byte
			if err != nil {
				logging.Log(logging.LevelDebug, fmt.Sprintf("broker: request %s error: %v", envelope.Method, err))
				response, _ = json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      envelope.ID,
					"error":   map[string]any{"code": -32603, "message": err.Error()},
				})
			} else {
				resultLen := 0
				if result != nil {
					resultLen = len(result)
				}
				logging.Log(logging.LevelDebug, fmt.Sprintf("broker: request %s success (result %d bytes)", envelope.Method, resultLen))
				response, _ = json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      envelope.ID,
					"result":  result,
				})
			}
			if !bc.send(response) {
				logging.Log(logging.LevelDebug, "broker: connection closed before the response was written")
				return
			}
		} else {
			// It's a notification: forward to LSP server.
			switch envelope.Method {
			case "textDocument/didOpen":
				if docs.open(opened, documentURI(envelope.Params)) {
					// Already open on the server for another connection.
					// A second didOpen is refused (typescript-language-server
					// throws "Can't open already open document") and its
					// text dropped; send the text as a full change instead.
					if change, ok := didOpenAsChange(envelope.Params); ok {
						_ = client.sendNotification("textDocument/didChange", change)
						continue
					}
				}
			case "textDocument/didClose":
				if !docs.close(opened, documentURI(envelope.Params)) {
					// Another connection still has it open.
					continue
				}
			}
			logging.Log(logging.LevelDebug, fmt.Sprintf("broker: forwarding notification %s", envelope.Method))
			_ = client.sendNotification(envelope.Method, envelope.Params)
		}
	}
}

// brokerConn is one client connection. Every write goes through its queue and
// a single writer goroutine, so request responses and relayed notifications
// never interleave on the socket, and a client that stops reading never
// blocks the broker: relay drops the connection instead of waiting.
type brokerConn struct {
	conn net.Conn
	out  chan []byte
	done chan struct{}
	once sync.Once
}

// brokerQueueSize bounds the messages queued for one client before relay
// gives up on it.
const brokerQueueSize = 256

func newBrokerConn(conn net.Conn) *brokerConn {
	bc := &brokerConn{conn: conn, out: make(chan []byte, brokerQueueSize), done: make(chan struct{})}
	go bc.writeLoop()
	return bc
}

func (bc *brokerConn) writeLoop() {
	for {
		select {
		case msg := <-bc.out:
			_ = bc.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
			if err := writeFramedMessage(bc.conn, msg); err != nil {
				logging.Log(logging.LevelDebug, fmt.Sprintf("broker: write failed, closing connection: %v", err))
				bc.close()
				return
			}
		case <-bc.done:
			return
		}
	}
}

func (bc *brokerConn) close() {
	bc.once.Do(func() {
		close(bc.done)
		_ = bc.conn.Close()
	})
}

// send queues a response, waiting for room. It reports false when the
// connection has closed.
func (bc *brokerConn) send(msg []byte) bool {
	select {
	case bc.out <- msg:
		return true
	case <-bc.done:
		return false
	}
}

// relay queues a notification without waiting. A client whose queue is full
// has stopped reading; it is disconnected rather than left with diagnostics
// that silently stopped updating.
func (bc *brokerConn) relay(msg []byte) {
	select {
	case bc.out <- msg:
	case <-bc.done:
	default:
		logging.Log(logging.LevelWarning, "broker: client is not reading; closing its connection")
		bc.close()
	}
}

// readFramedMessage reads a Content-Length framed message from a reader.
func readFramedMessage(reader *bufio.Reader) ([]byte, error) {
	var contentLength int
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = line[:len(line)-1] // trim \n
		if len(line) > 0 && line[len(line)-1] == '\r' {
			line = line[:len(line)-1] // trim \r
		}
		if line == "" {
			break // empty line separates headers from body
		}
		if len(line) > 16 && line[:16] == "Content-Length: " {
			var parseErr error
			contentLength, parseErr = strconv.Atoi(line[16:])
			if parseErr != nil {
				return nil, fmt.Errorf("invalid Content-Length: %s", line)
			}
		}
	}
	if contentLength == 0 {
		return nil, fmt.Errorf("no Content-Length header")
	}
	body := make([]byte, contentLength)
	_, err := io.ReadFull(reader, body)
	return body, err
}

// writeFramedMessage writes a Content-Length framed message to a writer.
func writeFramedMessage(w io.Writer, msg []byte) error {
	header := fmt.Sprintf("Content-Length: %d\r\n\r\n", len(msg))
	_, err := w.Write(append([]byte(header), msg...))
	return err
}

// cleanup removes the daemon state directory, but ONLY if the daemon.pid
// inside refers to the current process. This guards against a freshly
// spawned broker that fails to bind its listener (because an existing
// broker already owns the socket) from wiping the OTHER broker's
// registry — a race that previously left the older broker running with
// no registry entry, then the parent timed out waiting for a daemon it
// could no longer find. If we don't own this dir, leave it alone.
func cleanup(dir string) {
	pidPath := filepath.Join(dir, "daemon.pid")
	pidData, err := os.ReadFile(pidPath)
	if err != nil {
		// No PID file at all — safe to wipe.
		_ = cleanupDaemonDir(dir)
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
	if err != nil {
		// PID file unreadable — safe to wipe.
		_ = cleanupDaemonDir(dir)
		return
	}
	if pid != os.Getpid() {
		// Not ours — another broker owns this registry. Don't touch it.
		logging.Log(logging.LevelDebug, fmt.Sprintf("daemon: cleanup skipped — dir %s belongs to PID %d, not us (%d)", dir, pid, os.Getpid()))
		return
	}
	_ = cleanupDaemonDir(dir)
}

// brokerDocs counts, per document, how many open calls the broker's
// connections hold, so a document is closed on the server only when no
// connection has it open.
type brokerDocs struct {
	mu    sync.Mutex
	count map[string]int
}

func newBrokerDocs() *brokerDocs {
	return &brokerDocs{count: make(map[string]int)}
}

// open records a didOpen from the connection whose counts are opened, and
// reports whether the document was already open on the server.
func (d *brokerDocs) open(opened map[string]int, uri string) (alreadyOpen bool) {
	if uri == "" {
		return false
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	alreadyOpen = d.count[uri] > 0
	opened[uri]++
	d.count[uri]++
	return alreadyOpen
}

// didOpenAsChange turns didOpen params into didChange params carrying the
// whole text.
func didOpenAsChange(params json.RawMessage) (map[string]any, bool) {
	var p struct {
		TextDocument struct {
			URI     string `json:"uri"`
			Version int    `json:"version"`
			Text    string `json:"text"`
		} `json:"textDocument"`
	}
	if json.Unmarshal(params, &p) != nil || p.TextDocument.URI == "" {
		return nil, false
	}
	return map[string]any{
		"textDocument":   map[string]any{"uri": p.TextDocument.URI, "version": p.TextDocument.Version},
		"contentChanges": []map[string]any{{"text": p.TextDocument.Text}},
	}, true
}

// close records a didClose and reports whether to forward it: only when no
// connection holds the document open any more. A didClose for a document
// this connection did not open is forwarded as before.
func (d *brokerDocs) close(opened map[string]int, uri string) bool {
	if uri == "" || opened[uri] == 0 {
		return true
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	opened[uri]--
	if opened[uri] == 0 {
		delete(opened, uri)
	}
	d.count[uri]--
	if d.count[uri] > 0 {
		return false
	}
	delete(d.count, uri)
	return true
}

// release drops a disconnected connection's documents and returns those no
// connection holds open any more, to be closed on the server.
func (d *brokerDocs) release(opened map[string]int) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	var closeNow []string
	for uri, n := range opened {
		d.count[uri] -= n
		if d.count[uri] <= 0 {
			delete(d.count, uri)
			closeNow = append(closeNow, uri)
		}
	}
	return closeNow
}

// documentURI returns params.textDocument.uri, or "".
func documentURI(params json.RawMessage) string {
	var p struct {
		TextDocument struct {
			URI string `json:"uri"`
		} `json:"textDocument"`
	}
	if json.Unmarshal(params, &p) != nil {
		return ""
	}
	return p.TextDocument.URI
}
