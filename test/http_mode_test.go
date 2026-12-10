//go:build !windows

package main_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// HTTP mode end-to-end tests. Each test starts the real agent-lsp binary with
// --http on a free loopback port, in a temporary HOME and working directory,
// and drives it through the MCP SDK's streamable HTTP client transport (or raw
// HTTP for the auth and body-limit checks). Every process a test starts is in
// its own process group, which cleanup kills.

// httpModeLockedBuffer collects a child's stderr; the child writes it from
// another goroutine while the test reads it.
type httpModeLockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *httpModeLockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *httpModeLockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// httpModeServer is one running agent-lsp --http process.
type httpModeServer struct {
	t       *testing.T
	cmd     *exec.Cmd
	base    string // http://127.0.0.1:<port>
	token   string
	stderr  *httpModeLockedBuffer
	exited  chan struct{}
	waitErr error
}

type httpModeOptions struct {
	token     string   // AGENT_LSP_TOKEN; empty means unset
	flags     []string // extra agent-lsp flags, e.g. --no-auth
	lspArgs   []string // server arguments after the flags
	extraEnv  []string
	expectRun bool // false: the process is expected to exit at startup
}

var (
	httpModeGoEnvOnce sync.Once
	httpModeGoEnvVals []string
)

// httpModeGoEnv pins the Go caches to the developer's or runner's real ones:
// with a temporary HOME, gopls and go test would otherwise start from a cold
// cache and leave read-only module files behind that break TempDir cleanup.
func httpModeGoEnv() []string {
	httpModeGoEnvOnce.Do(func() {
		out, err := exec.Command("go", "env", "GOPATH", "GOMODCACHE", "GOCACHE").Output()
		if err != nil {
			return
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		if len(lines) != 3 {
			return
		}
		httpModeGoEnvVals = []string{
			"GOPATH=" + lines[0],
			"GOMODCACHE=" + lines[1],
			"GOCACHE=" + lines[2],
		}
	})
	return httpModeGoEnvVals
}

// httpModeEnv builds the child environment explicitly: inherited values that
// change agent-lsp's behaviour (token, output format, log level, HOME) are
// dropped and set here.
func httpModeEnv(home, token string, extra []string) []string {
	drop := []string{"HOME=", "AGENT_LSP_TOKEN=", "AGENT_LSP_OUTPUT_FORMAT=", "LOG_LEVEL=", "XDG_CACHE_HOME=", "XDG_CONFIG_HOME=", "XDG_DATA_HOME=", "GOFLAGS="}
	var env []string
	for _, kv := range os.Environ() {
		keep := true
		for _, d := range drop {
			if strings.HasPrefix(kv, d) {
				keep = false
				break
			}
		}
		if keep {
			env = append(env, kv)
		}
	}
	env = append(env, "HOME="+home, "AGENT_LSP_OUTPUT_FORMAT=json")
	env = append(env, httpModeGoEnv()...)
	if token != "" {
		env = append(env, "AGENT_LSP_TOKEN="+token)
	}
	return append(env, extra...)
}

func httpModeFreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("free port: %v", err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func httpModeRandomToken(t *testing.T) string {
	t.Helper()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// httpModeTempDir returns a short temporary directory under /tmp (or the
// system temp dir). The daemon broker, if anything starts one, keys a unix
// socket path off HOME, and macOS's long $TMPDIR would overflow it.
func httpModeTempDir(t *testing.T, prefix string) string {
	t.Helper()
	base := "/tmp"
	if _, err := os.Stat(base); err != nil {
		base = ""
	}
	dir, err := os.MkdirTemp(base, prefix)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

// startHTTPModeServer starts agent-lsp --http and waits for /health. When
// opts.expectRun is false it does not wait; the caller inspects the exit.
func startHTTPModeServer(t *testing.T, opts httpModeOptions) *httpModeServer {
	t.Helper()
	bin := getMultilangBinary(t)
	if bin == "" {
		t.Fatal("could not build the agent-lsp binary")
	}
	for attempt := 0; ; attempt++ {
		s := launchHTTPModeServer(t, bin, opts)
		if !opts.expectRun {
			return s
		}
		err := s.waitHealthy(20 * time.Second)
		if err == nil {
			return s
		}
		// A port taken between choosing and binding it is the one startup
		// failure worth a retry.
		if attempt == 0 && strings.Contains(s.stderr.String(), "address already in use") {
			continue
		}
		t.Fatalf("agent-lsp --http did not become healthy: %v\nstderr:\n%s", err, s.stderr.String())
	}
}

func launchHTTPModeServer(t *testing.T, bin string, opts httpModeOptions) *httpModeServer {
	t.Helper()
	home := httpModeTempDir(t, "alh")
	work := httpModeTempDir(t, "alw")
	port := httpModeFreePort(t)

	args := []string{"--http", "--port", strconv.Itoa(port)}
	args = append(args, opts.flags...)
	args = append(args, opts.lspArgs...)
	cmd := exec.Command(bin, args...)
	cmd.Dir = work
	cmd.Env = httpModeEnv(home, opts.token, opts.extraEnv)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	s := &httpModeServer{
		t:      t,
		cmd:    cmd,
		base:   fmt.Sprintf("http://127.0.0.1:%d", port),
		token:  opts.token,
		stderr: &httpModeLockedBuffer{},
		exited: make(chan struct{}),
	}
	cmd.Stdout = s.stderr
	cmd.Stderr = s.stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start agent-lsp: %v", err)
	}
	pgid := cmd.Process.Pid
	go func() {
		s.waitErr = cmd.Wait()
		close(s.exited)
	}()
	t.Cleanup(func() {
		// Kill the whole process group: agent-lsp and every language server
		// it started, including any left behind after agent-lsp exited.
		_ = syscall.Kill(-pgid, syscall.SIGKILL)
		select {
		case <-s.exited:
		case <-time.After(10 * time.Second):
			t.Logf("agent-lsp (pid %d) did not exit after SIGKILL", pgid)
		}
		if t.Failed() {
			t.Logf("agent-lsp stderr:\n%s", s.stderr.String())
		}
	})
	return s
}

func (s *httpModeServer) hasExited() bool {
	select {
	case <-s.exited:
		return true
	default:
		return false
	}
}

// waitExit waits up to d for the process to exit and returns its exit code.
func (s *httpModeServer) waitExit(d time.Duration) (int, bool) {
	select {
	case <-s.exited:
	case <-time.After(d):
		return 0, false
	}
	if s.waitErr == nil {
		return 0, true
	}
	var ee *exec.ExitError
	if errors.As(s.waitErr, &ee) {
		return ee.ExitCode(), true
	}
	return -1, true
}

func (s *httpModeServer) waitHealthy(d time.Duration) error {
	deadline := time.Now().Add(d)
	client := &http.Client{Timeout: 2 * time.Second}
	for time.Now().Before(deadline) {
		if s.hasExited() {
			return fmt.Errorf("process exited: %v", s.waitErr)
		}
		resp, err := client.Get(s.base + "/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("no healthy /health response within %s", d)
}

// httpModeBearer adds an Authorization header to every request.
type httpModeBearer struct {
	token string
	next  http.RoundTripper
}

func (b httpModeBearer) RoundTrip(r *http.Request) (*http.Response, error) {
	if b.token != "" {
		r = r.Clone(r.Context())
		r.Header.Set("Authorization", "Bearer "+b.token)
	}
	return b.next.RoundTrip(r)
}

// connect opens an MCP session over streamable HTTP with the given token.
func (s *httpModeServer) connect(ctx context.Context, token string, opts *mcp.ClientOptions) (*mcp.ClientSession, error) {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	transport := &mcp.StreamableClientTransport{
		Endpoint:   s.base,
		HTTPClient: &http.Client{Transport: httpModeBearer{token: token, next: tr}},
	}
	client := mcp.NewClient(&mcp.Implementation{Name: "http-mode-test", Version: "1"}, opts)
	cs, err := client.Connect(ctx, transport, nil)
	if err != nil {
		tr.CloseIdleConnections()
		return nil, err
	}
	s.t.Cleanup(func() {
		_ = cs.Close()
		tr.CloseIdleConnections()
	})
	return cs, nil
}

// mustConnect is connect that fails the test on error.
func (s *httpModeServer) mustConnect(ctx context.Context, opts *mcp.ClientOptions) *mcp.ClientSession {
	s.t.Helper()
	cs, err := s.connect(ctx, s.token, opts)
	if err != nil {
		s.t.Fatalf("connect over HTTP: %v", err)
	}
	return cs
}

// httpModeCall calls a tool and returns its text, failing the test on a
// transport error or an IsError result.
func httpModeCall(t *testing.T, ctx context.Context, cs *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	res, err := callTool(ctx, cs, name, args)
	if err != nil {
		t.Fatalf("%s: transport error: %v", name, err)
	}
	text, _ := textFromResult(res)
	if res.IsError {
		t.Fatalf("%s: IsError result: %s", name, text)
	}
	return text
}

// httpModeGopls returns the gopls path, or skips (fails in CI) without it.
func httpModeGopls(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("gopls")
	if err != nil {
		skipOrFailInCI(t, "gopls not found on PATH")
	}
	return p
}

// httpModeCopyGoFixture copies test/fixtures/go to a fresh directory, so the
// test can seed errors and so no test edits the checked-in fixture. extra adds
// files (relative path to content).
func httpModeCopyGoFixture(t *testing.T, extra map[string]string) string {
	t.Helper()
	src := filepath.Join(testDir(t), "fixtures", "go")
	dst := httpModeTempDir(t, "alg")
	entries, err := os.ReadDir(src)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		b, err := os.ReadFile(filepath.Join(src, e.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dst, e.Name()), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for rel, content := range extra {
		p := filepath.Join(dst, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// Resolve symlinks (/tmp is /private/tmp on macOS) so paths in tool
	// output match the paths the test passes.
	if real, err := filepath.EvalSymlinks(dst); err == nil {
		dst = real
	}
	return dst
}

// httpModePoll calls fn until it returns true or the deadline passes.
func httpModePoll(d time.Duration, fn func() bool) bool {
	deadline := time.Now().Add(d)
	for {
		if fn() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// httpModeSnapshot reads every regular file under dir.
func httpModeSnapshot(t *testing.T, dir string) map[string][]byte {
	t.Helper()
	files := map[string][]byte{}
	_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
		if err == nil && !info.IsDir() {
			if b, rerr := os.ReadFile(p); rerr == nil {
				files[p] = b
			}
		}
		return nil
	})
	return files
}

// httpModeProc is one row of a process table snapshot.
type httpModeProc struct {
	pid, ppid, pgid int
	name            string
}

// httpModeProcs snapshots the process table with ps, which behaves the same
// on Linux and macOS (pgrep -g does not work on macOS).
func httpModeProcs() []httpModeProc {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=,comm=").Output()
	if err != nil {
		return nil
	}
	var procs []httpModeProc
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		var p httpModeProc
		var e1, e2, e3 error
		p.pid, e1 = strconv.Atoi(f[0])
		p.ppid, e2 = strconv.Atoi(f[1])
		p.pgid, e3 = strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		p.name = filepath.Base(strings.Join(f[3:], " "))
		procs = append(procs, p)
	}
	return procs
}

// httpModeDescendants returns the PIDs and command names of every process
// below pid in the process tree.
func httpModeDescendants(pid int) map[int]string {
	procs := httpModeProcs()
	found := map[int]string{}
	frontier := []int{pid}
	for len(frontier) > 0 {
		parent := frontier[0]
		frontier = frontier[1:]
		for _, p := range procs {
			if p.ppid == parent {
				if _, seen := found[p.pid]; !seen {
					found[p.pid] = p.name
					frontier = append(frontier, p.pid)
				}
			}
		}
	}
	return found
}

// httpModeChildren returns the PIDs and command names of pid's direct children.
func httpModeChildren(pid int) map[int]string {
	kids := map[int]string{}
	for _, p := range httpModeProcs() {
		if p.ppid == pid {
			kids[p.pid] = p.name
		}
	}
	return kids
}

// httpModePidAlive reports whether a process with this PID exists.
func httpModePidAlive(pid int) bool {
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// httpModeLogs collects logging/message notifications for one session.
type httpModeLogs struct {
	mu   sync.Mutex
	msgs []string
}

func (l *httpModeLogs) handle(_ context.Context, req *mcp.LoggingMessageRequest) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.msgs = append(l.msgs, fmt.Sprint(req.Params.Data))
}

func (l *httpModeLogs) count(sub string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.msgs {
		if strings.Contains(m, sub) {
			n++
		}
	}
	return n
}

// httpModeLoggingSession connects with a log collector and asks for debug logs.
func (s *httpModeServer) httpModeLoggingSession(ctx context.Context) (*mcp.ClientSession, *httpModeLogs) {
	s.t.Helper()
	logs := &httpModeLogs{}
	cs := s.mustConnect(ctx, &mcp.ClientOptions{LoggingMessageHandler: logs.handle})
	if err := cs.SetLoggingLevel(ctx, &mcp.SetLoggingLevelParams{Level: "debug"}); err != nil {
		s.t.Fatalf("logging/setLevel: %v", err)
	}
	return cs, logs
}

// httpModeRawPost sends one JSON-RPC body to the MCP endpoint and returns the
// status, the response body and the Mcp-Session-Id header.
func httpModeRawPost(t *testing.T, base, token, sessionID string, body []byte) (int, string, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if sessionID != "" {
		req.Header.Set("Mcp-Session-Id", sessionID)
		req.Header.Set("Mcp-Protocol-Version", "2025-06-18")
	}
	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("POST /: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b), resp.Header.Get("Mcp-Session-Id")
}

const httpModeInitializeBody = `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"raw","version":"1"}}}`

// httpModeRawSession performs the initialize handshake over raw HTTP and
// returns the session ID.
func httpModeRawSession(t *testing.T, s *httpModeServer) string {
	t.Helper()
	code, body, sid := httpModeRawPost(t, s.base, s.token, "", []byte(httpModeInitializeBody))
	if code != http.StatusOK || sid == "" {
		t.Fatalf("initialize: status %d, session %q, body %.300s", code, sid, body)
	}
	code, body, _ = httpModeRawPost(t, s.base, s.token, sid, []byte(`{"jsonrpc":"2.0","method":"notifications/initialized"}`))
	if code/100 != 2 {
		t.Fatalf("notifications/initialized: status %d, body %.300s", code, body)
	}
	return sid
}

// httpModePing sends a ping whose _meta carries padBytes of padding.
func httpModePing(t *testing.T, s *httpModeServer, sid string, id, padBytes int) (int, string) {
	t.Helper()
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":%d,"method":"ping","params":{"_meta":{"pad":"%s"}}}`, id, strings.Repeat("x", padBytes))
	code, resp, _ := httpModeRawPost(t, s.base, s.token, sid, []byte(body))
	return code, resp
}

const httpModeBadPackage = "package bad\n\nfunc Broken() int {\n\treturn \"not an int\"\n}\n"

// httpModeWaitReferences polls find_references on Person until gopls reports
// the cross-file reference in greeter.go.
func httpModeWaitReferences(t *testing.T, ctx context.Context, cs *mcp.ClientSession, mainGo string) string {
	t.Helper()
	var refs string
	ok := httpModePoll(45*time.Second, func() bool {
		refs = httpModeCall(t, ctx, cs, "find_references", map[string]any{
			"file_path": mainGo, "line": 6, "column": 6, "include_declaration": true,
		})
		return strings.Contains(refs, "greeter.go")
	})
	if !ok {
		t.Fatalf("find_references on Person never reported greeter.go: %s", refs)
	}
	return refs
}

// TestHTTPModeToolsAgainstGopls drives the core tools over HTTP against gopls
// on a copy of the Go fixture with a seeded type error in a separate package.
func TestHTTPModeToolsAgainstGopls(t *testing.T) {
	gopls := httpModeGopls(t)
	ws := httpModeCopyGoFixture(t, map[string]string{"bad/bad.go": httpModeBadPackage})
	mainGo := filepath.Join(ws, "main.go")
	badGo := filepath.Join(ws, "bad", "bad.go")

	s := startHTTPModeServer(t, httpModeOptions{token: httpModeRandomToken(t), lspArgs: []string{"go", gopls}, expectRun: true})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cs := s.mustConnect(ctx, nil)

	tools, err := cs.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("tools/list: %v", err)
	}
	if len(tools.Tools) < 50 {
		t.Errorf("tools/list over HTTP returned %d tools; expected the full tool set", len(tools.Tools))
	}

	if out := httpModeCall(t, ctx, cs, "start_lsp", map[string]any{"root_dir": ws}); !strings.Contains(out, "started") {
		t.Fatalf("start_lsp: %s", out)
	}

	syms := httpModeCall(t, ctx, cs, "list_symbols", map[string]any{"file_path": mainGo})
	var symList []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(syms), &symList); err != nil {
		t.Fatalf("list_symbols output is not a JSON symbol list: %v\n%s", err, syms)
	}
	var names []string
	for _, sym := range symList {
		names = append(names, sym.Name)
	}
	for _, want := range []string{"Person", "add", "main"} {
		if !containsName(names, want) {
			t.Errorf("list_symbols(main.go) is missing %q; got %v", want, names)
		}
	}

	refs := httpModeWaitReferences(t, ctx, cs, mainGo)
	var locs []struct {
		File string `json:"file"`
		Line int    `json:"line"`
	}
	if err := json.Unmarshal([]byte(refs), &locs); err != nil {
		t.Fatalf("find_references output is not a JSON location list: %v\n%s", err, refs)
	}
	if len(locs) < 4 {
		t.Errorf("find_references(Person) returned %d locations, want at least 4 (declaration, two in greeter.go, uses in main.go): %s", len(locs), refs)
	}

	if out := httpModeCall(t, ctx, cs, "inspect_symbol", map[string]any{"file_path": mainGo, "line": 6, "column": 6}); !strings.Contains(out, "type Person struct") {
		t.Errorf("inspect_symbol(Person) does not show the type: %s", out)
	}

	var diags string
	if !httpModePoll(45*time.Second, func() bool {
		diags = httpModeCall(t, ctx, cs, "get_diagnostics", map[string]any{"file_path": badGo})
		return strings.Contains(diags, "not an int")
	}) {
		t.Errorf("get_diagnostics never reported the seeded type error in bad/bad.go: %s", diags)
	}
	// The clean file has no errors.
	if out := httpModeCall(t, ctx, cs, "get_diagnostics", map[string]any{"file_path": mainGo}); strings.Contains(out, `"severity":1`) {
		t.Errorf("get_diagnostics(main.go) reports an error on a clean file: %s", out)
	}

	before := httpModeSnapshot(t, ws)
	out := httpModeCall(t, ctx, cs, "rename_symbol", map[string]any{
		"file_path": mainGo, "line": 6, "column": 6, "new_name": "RenamedPerson", "dry_run": true,
	})
	var preview struct {
		WorkspaceEdit json.RawMessage `json:"workspace_edit"`
		Preview       struct {
			Files     int      `json:"files"`
			Locations int      `json:"locations"`
			FileNames []string `json:"file_names"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(out), &preview); err != nil {
		t.Fatalf("rename_symbol dry_run output is not JSON: %v\n%s", err, out)
	}
	if preview.Preview.Files != 2 || !containsName(preview.Preview.FileNames, "greeter.go") || preview.Preview.Locations < 4 {
		t.Errorf("rename_symbol dry_run preview should cover main.go and greeter.go: %s", out)
	}
	if !strings.Contains(string(preview.WorkspaceEdit), "RenamedPerson") || !strings.Contains(string(preview.WorkspaceEdit), "greeter.go") {
		t.Errorf("rename_symbol dry_run workspace_edit does not rename across files: %s", out)
	}
	after := httpModeSnapshot(t, ws)
	if len(after) != len(before) {
		t.Errorf("rename_symbol dry_run changed the file set: %d files before, %d after", len(before), len(after))
	}
	for p, b := range before {
		if !bytes.Equal(after[p], b) {
			t.Errorf("rename_symbol dry_run modified %s", p)
		}
	}
}

// TestHTTPModeConcurrentSessionsSameWorkspace runs two MCP sessions against
// one server on the same workspace. Session A keeps querying while session B
// calls start_lsp on the same root (what every agent does first) and queries
// too. B's start_lsp for a workspace that is already running must not break
// A's queries. Both launch modes are covered: single-server (go <gopls>) and
// multi-server (go:<gopls>), whose start_lsp paths differ.
func TestHTTPModeConcurrentSessionsSameWorkspace(t *testing.T) {
	gopls := httpModeGopls(t)
	for _, mode := range []struct {
		name string
		args []string
	}{
		{"single-server", []string{"go", gopls}},
		{"multi-server", []string{"go:" + gopls}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			ws := httpModeCopyGoFixture(t, nil)
			mainGo := filepath.Join(ws, "main.go")
			s := startHTTPModeServer(t, httpModeOptions{token: httpModeRandomToken(t), lspArgs: mode.args, expectRun: true})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			a := s.mustConnect(ctx, nil)
			b := s.mustConnect(ctx, nil)

			httpModeCall(t, ctx, a, "start_lsp", map[string]any{"root_dir": ws})
			httpModeWaitReferences(t, ctx, a, mainGo)
			goplsBefore := httpModeChildren(s.cmd.Process.Pid)

			var (
				mu       sync.Mutex
				failures []string
				calls    int
			)
			stop := make(chan struct{})
			var wg sync.WaitGroup
			wg.Add(1)
			go func() {
				defer wg.Done()
				for {
					select {
					case <-stop:
						return
					default:
					}
					res, err := callTool(ctx, a, "find_references", map[string]any{
						"file_path": mainGo, "line": 6, "column": 6, "include_declaration": true,
					})
					var problem string
					switch {
					case err != nil:
						problem = "transport error: " + err.Error()
					case res.IsError:
						text, _ := textFromResult(res)
						problem = "IsError: " + text
					default:
						if text, _ := textFromResult(res); !strings.Contains(text, "greeter.go") {
							problem = "incomplete result: " + text
						}
					}
					mu.Lock()
					calls++
					if problem != "" {
						failures = append(failures, problem)
					}
					mu.Unlock()
				}
			}()
			callsSoFar := func() int { mu.Lock(); defer mu.Unlock(); return calls }

			for i := 0; i < 2; i++ {
				httpModeCall(t, ctx, b, "start_lsp", map[string]any{"root_dir": ws})
			}
			httpModeWaitReferences(t, ctx, b, mainGo)
			// Let A make a few more calls after B is done.
			target := callsSoFar() + 5
			httpModePoll(30*time.Second, func() bool { return callsSoFar() >= target })
			close(stop)
			wg.Wait()

			goplsAfter := httpModeChildren(s.cmd.Process.Pid)
			t.Logf("language server children before B's start_lsp: %v, after: %v", goplsBefore, goplsAfter)
			// The deterministic check: the running server was not replaced.
			// Whether one of A's calls lands in the restart window, below,
			// depends on timing.
			for pid, name := range goplsBefore {
				if _, still := goplsAfter[pid]; !still {
					t.Errorf("session B's start_lsp on the workspace already running restarted the language server (%s pid %d gone; children now %v), dropping its warm state and any request session A has in flight",
						name, pid, goplsAfter)
				}
			}
			mu.Lock()
			defer mu.Unlock()
			t.Logf("session A made %d find_references calls while session B called start_lsp twice on the same root", calls)
			if len(failures) > 0 {
				t.Errorf("session A's find_references failed %d of %d times while session B called start_lsp on the same, already running, workspace; first failure: %s",
					len(failures), calls, failures[0])
			}
		})
	}
}

// TestHTTPModeStartLspDifferentRootsAcrossSessions has session B call start_lsp
// on a different workspace than session A. agent-lsp keeps one language
// server pool per process, shared by every HTTP session, so B's start_lsp
// re-roots everyone. What must hold: when start_lsp reports success to B,
// B's queries run against the workspace B asked for. The test also logs what
// session A sees afterwards.
func TestHTTPModeStartLspDifferentRootsAcrossSessions(t *testing.T) {
	gopls := httpModeGopls(t)
	for _, mode := range []struct {
		name string
		args []string
	}{
		{"single-server", []string{"go", gopls}},
		{"multi-server", []string{"go:" + gopls}},
	} {
		t.Run(mode.name, func(t *testing.T) {
			wsA := httpModeCopyGoFixture(t, nil)
			wsB := httpModeCopyGoFixture(t, map[string]string{
				"onlyb.go": "package main\n\n// OnlyInB exists only in workspace B.\nfunc OnlyInB() {}\n",
			})
			s := startHTTPModeServer(t, httpModeOptions{token: httpModeRandomToken(t), lspArgs: mode.args, expectRun: true})
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			a := s.mustConnect(ctx, nil)
			b := s.mustConnect(ctx, nil)

			httpModeCall(t, ctx, a, "start_lsp", map[string]any{"root_dir": wsA})
			httpModeWaitReferences(t, ctx, a, filepath.Join(wsA, "main.go"))

			out := httpModeCall(t, ctx, b, "start_lsp", map[string]any{"root_dir": wsB})
			if !strings.Contains(out, "started") {
				t.Fatalf("start_lsp(wsB) from session B: %s", out)
			}
			bFolders := httpModeCall(t, ctx, b, "list_workspace_folders", map[string]any{})
			aFolders := httpModeCall(t, ctx, a, "list_workspace_folders", map[string]any{})
			t.Logf("after B's start_lsp(wsB): B sees workspace folders %s; A sees %s (wsA=%s, wsB=%s)", bFolders, aFolders, wsA, wsB)

			var found string
			ok := httpModePoll(30*time.Second, func() bool {
				found = httpModeCall(t, ctx, b, "find_symbol", map[string]any{"query": "OnlyInB"})
				return strings.Contains(found, "onlyb.go")
			})
			if !ok {
				t.Errorf("start_lsp(root_dir=%s) reported %q to session B, but B's workspace symbol search never finds OnlyInB, which exists only in that root; the language server is still rooted elsewhere. find_symbol: %s; workspace folders: %s",
					wsB, out, found, bFolders)
			}
			if strings.Contains(aFolders, wsB) && !strings.Contains(aFolders, wsA) {
				t.Logf("observation: session A's workspace was switched to wsB by session B's start_lsp (shared server state across HTTP sessions)")
			}
		})
	}
}

// TestHTTPModeSkillPhaseIsPerSession checks that one session's skill phase
// enforcement does not apply to another session's tool calls.
func TestHTTPModeSkillPhaseIsPerSession(t *testing.T) {
	s := startHTTPModeServer(t, httpModeOptions{token: httpModeRandomToken(t), lspArgs: []string{"go:gopls"}, expectRun: true})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	a := s.mustConnect(ctx, nil)
	b := s.mustConnect(ctx, nil)
	empty := httpModeTempDir(t, "ale")

	httpModeCall(t, ctx, a, "activate_skill", map[string]any{"skill_name": "lsp-rename", "mode": "block"})
	defer func() { _, _ = callTool(ctx, a, "deactivate_skill", map[string]any{}) }()

	// Sanity: the enforcement is live in A's own session (lsp-rename forbids
	// run_tests in every phase), so the checks on B below can detect a leak.
	resA, err := callTool(ctx, a, "run_tests", map[string]any{"workspace_dir": empty})
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := textFromResult(resA); !strings.Contains(text, "phase_violation") {
		t.Fatalf("activate_skill lsp-rename (block) did not block run_tests in the same session; this test cannot check isolation: %s", text)
	}

	phaseB := httpModeCall(t, ctx, b, "get_skill_phase", map[string]any{})
	var st struct {
		Active bool `json:"active"`
	}
	if err := json.Unmarshal([]byte(phaseB), &st); err != nil {
		t.Fatalf("get_skill_phase on B returned non-JSON: %s", phaseB)
	}
	// The inactive reply lists lsp-rename under available_skills, so only
	// the active flag says whether A's skill leaked into B.
	if st.Active {
		t.Errorf("session B, which activated no skill, reports session A's skill as active: %s", phaseB)
	}
	resB, err := callTool(ctx, b, "run_tests", map[string]any{"workspace_dir": empty})
	if err != nil {
		t.Fatal(err)
	}
	if text, _ := textFromResult(resB); strings.Contains(text, "phase_violation") {
		t.Errorf("session B's run_tests was blocked by the skill session A activated: %.300s", text)
	}
}

// httpModeLogMarker is the debug log line agent-lsp emits for every
// get_tests_for_file call ("tool get_tests_for_file: <duration>"). Only tools
// registered through the phase-check wrapper log their calls (get_skill_phase,
// for one, does not), so the tests use this cheap, LSP-free one.
const httpModeLogMarker = "tool get_tests_for_file"

// httpModeLoggedCall makes one get_tests_for_file call, which logs a line.
func httpModeLoggedCall(ctx context.Context, cs *mcp.ClientSession) error {
	_, err := callTool(ctx, cs, "get_tests_for_file", map[string]any{"file_path": "/nonexistent/http_mode.go"})
	return err
}

// httpModeWaitLog repeats a logged call on cs until logs holds more marker
// lines than before, for up to d.
func httpModeWaitLog(t *testing.T, ctx context.Context, cs *mcp.ClientSession, logs *httpModeLogs, d time.Duration) bool {
	t.Helper()
	before := logs.count(httpModeLogMarker)
	return httpModePoll(d, func() bool {
		if err := httpModeLoggedCall(ctx, cs); err != nil {
			t.Logf("get_tests_for_file: %v", err)
			return false
		}
		return logs.count(httpModeLogMarker) > before
	})
}

// TestHTTPModeLogNotificationsReachTheirSession checks that log notifications
// about a session's own tool calls reach that session, with one and with two
// sessions attached.
func TestHTTPModeLogNotificationsReachTheirSession(t *testing.T) {
	start := func(t *testing.T) *httpModeServer {
		return startHTTPModeServer(t, httpModeOptions{
			token: httpModeRandomToken(t), lspArgs: []string{"go:gopls"}, extraEnv: []string{"LOG_LEVEL=debug"}, expectRun: true,
		})
	}
	waitLog := func(t *testing.T, ctx context.Context, cs *mcp.ClientSession, logs *httpModeLogs) bool {
		t.Helper()
		return httpModeWaitLog(t, ctx, cs, logs, 10*time.Second)
	}

	// Control: the same check over stdio, so a failure below is attributable
	// to the HTTP transport rather than to the log line or the client.
	t.Run("stdio control", func(t *testing.T) {
		bin := getMultilangBinary(t)
		if bin == "" {
			t.Fatal("could not build the agent-lsp binary")
		}
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cmd := exec.Command(bin, "go:gopls")
		cmd.Dir = httpModeTempDir(t, "alw")
		cmd.Env = httpModeEnv(httpModeTempDir(t, "alh"), "", []string{"LOG_LEVEL=debug"})
		logs := &httpModeLogs{}
		cs, err := mcp.NewClient(&mcp.Implementation{Name: "http-mode-test", Version: "1"}, &mcp.ClientOptions{LoggingMessageHandler: logs.handle}).
			Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer cs.Close()
		if err := cs.SetLoggingLevel(ctx, &mcp.SetLoggingLevelParams{Level: "debug"}); err != nil {
			t.Fatal(err)
		}
		if !waitLog(t, ctx, cs, logs) {
			t.Fatalf("over stdio, the session never received the log notification for its own tool call")
		}
	})

	t.Run("one session", func(t *testing.T) {
		s := start(t)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		a, logsA := s.httpModeLoggingSession(ctx)
		if !waitLog(t, ctx, a, logsA) {
			t.Fatalf("a single HTTP session never received the log notification for its own tool call")
		}
	})

	t.Run("two sessions", func(t *testing.T) {
		s := start(t)
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		a, logsA := s.httpModeLoggingSession(ctx)
		b, logsB := s.httpModeLoggingSession(ctx)

		if !waitLog(t, ctx, a, logsA) {
			t.Errorf("session A never received the log notification for its own tool calls; session B, which made no tool call, received %d of them",
				logsB.count(httpModeLogMarker))
		}

		// Once B disconnects, A must still get its logs.
		_ = b.Close()
		if !waitLog(t, ctx, a, logsA) {
			t.Errorf("after session B closed, session A received no log notification for its tool calls")
		}
	})
}

// TestHTTPModeToolCallLongerThanWriteTimeout runs a tool call that takes
// longer than the HTTP server's 60s WriteTimeout (run_tests on a module whose
// only test sleeps 65s). Streamable HTTP sends a tool result on the response
// to the POST that carried the call, so the result must still arrive. The
// calling session has not enabled logging, so nothing else is written to it.
// A second session, connected last with debug logging (log lines go to the
// most recently initialized session), sits idle meanwhile; afterwards it must
// still make tool calls and receive their log lines, which travel on its by
// then 60s-old standalone SSE stream.
func TestHTTPModeToolCallLongerThanWriteTimeout(t *testing.T) {
	if testing.Short() {
		t.Skip("takes over a minute")
	}
	slow := httpModeSlowModule(t, 65)
	s := startHTTPModeServer(t, httpModeOptions{
		token: httpModeRandomToken(t), lspArgs: []string{"go:gopls"}, extraEnv: []string{"LOG_LEVEL=debug"}, expectRun: true,
	})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	busy := s.mustConnect(ctx, nil)
	idle, idleLogs := s.httpModeLoggingSession(ctx)
	// Baseline: the idle session gets log lines while its stream is fresh.
	if !httpModeWaitLog(t, ctx, idle, idleLogs, 10*time.Second) {
		t.Fatalf("the logging session receives no log notifications even before the long call; cannot check its stream afterwards")
	}
	// Control: the same call on the same session, with a test that sleeps
	// 2s, returns a pass. A failure below is then down to duration alone.
	quick := httpModeSlowModule(t, 2)
	res, err := callTool(ctx, busy, "run_tests", map[string]any{"workspace_dir": quick, "language": "go"})
	if err != nil {
		t.Fatalf("control: a 2s run_tests over HTTP failed: %v", err)
	}
	if text, _ := textFromResult(res); res.IsError || !strings.Contains(text, `"passed":true`) {
		t.Fatalf("control: a 2s run_tests over HTTP did not report a pass: %.500s", text)
	}

	callCtx, callCancel := context.WithTimeout(ctx, 150*time.Second)
	defer callCancel()
	started := time.Now()
	res, err = callTool(callCtx, busy, "run_tests", map[string]any{"workspace_dir": slow, "language": "go"})
	elapsed := time.Since(started).Round(time.Second)
	switch {
	case err != nil:
		t.Errorf("run_tests taking %s over HTTP did not return its result (HTTP WriteTimeout is 60s): %v", elapsed, err)
	case res.IsError:
		text, _ := textFromResult(res)
		t.Errorf("run_tests returned IsError after %s: %s", elapsed, text)
	default:
		text, _ := textFromResult(res)
		if !strings.Contains(text, `"passed":true`) {
			t.Errorf("run_tests result after %s does not report a pass: %.500s", elapsed, text)
		}
		t.Logf("run_tests returned after %s", elapsed)
	}

	if err := httpModeLoggedCall(ctx, idle); err != nil {
		t.Errorf("the session left idle for %s cannot make a tool call: %v", elapsed, err)
	}
	// The idle session's standalone SSE stream, which carries server
	// notifications such as these log lines, is now over 60s old.
	if !httpModeWaitLog(t, ctx, idle, idleLogs, 15*time.Second) {
		t.Errorf("after %s, the logging session no longer receives log notifications for its tool calls", elapsed)
	}
}

// TestHTTPModeAuth checks the bearer token on the MCP endpoint and that
// /health stays open.
func TestHTTPModeAuth(t *testing.T) {
	token := httpModeRandomToken(t)
	s := startHTTPModeServer(t, httpModeOptions{token: token, lspArgs: []string{"go:gopls"}, expectRun: true})

	resp, err := http.Get(s.base + "/health")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ok"`) {
		t.Errorf("/health without a token: status %d, body %s; want 200 {\"status\":\"ok\"}", resp.StatusCode, body)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("/health is missing X-Content-Type-Options: nosniff")
	}

	for _, tc := range []struct {
		name, auth string
	}{
		{"no Authorization header", ""},
		{"wrong token", "Bearer " + token + "x"},
		{"token prefix only", "Bearer " + token[:8]},
		{"Basic scheme", "Basic " + token},
		{"bare token", token},
		{"empty bearer", "Bearer "},
	} {
		req, _ := http.NewRequest(http.MethodPost, s.base+"/", strings.NewReader(httpModeInitializeBody))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("initialize with %s: status %d, want 401; body %.200s", tc.name, resp.StatusCode, b)
		}
		if resp.Header.Get("Mcp-Session-Id") != "" {
			t.Errorf("initialize with %s created an MCP session", tc.name)
		}
	}

	// Other paths and methods are behind the token too.
	for _, m := range []string{http.MethodGet, http.MethodDelete} {
		req, _ := http.NewRequest(m, s.base+"/anything", nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s /anything without a token: status %d, want 401", m, resp.StatusCode)
		}
	}

	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if cs, err := s.connect(ctx, token+"x", nil); err == nil {
		_, callErr := cs.ListTools(ctx, nil)
		t.Errorf("the MCP client connected with a wrong token (tools/list error: %v)", callErr)
	}
	cs := s.mustConnect(ctx, nil)
	if _, err := cs.ListTools(ctx, nil); err != nil {
		t.Errorf("tools/list with the right token: %v", err)
	}
}

// TestHTTPModeStartupAuthGuards checks the startup rules: no token and no
// --no-auth refuses to start, --no-auth refuses a non-loopback address, and
// --no-auth on loopback serves without a token.
func TestHTTPModeStartupAuthGuards(t *testing.T) {
	expectExit := func(t *testing.T, opts httpModeOptions, wantStderr string) {
		t.Helper()
		s := startHTTPModeServer(t, opts)
		code, exited := s.waitExit(15 * time.Second)
		if !exited {
			t.Fatalf("agent-lsp %v kept running; want a startup refusal", opts.flags)
		}
		if code == 0 {
			t.Errorf("agent-lsp %v exited 0; want non-zero", opts.flags)
		}
		if !strings.Contains(s.stderr.String(), wantStderr) {
			t.Errorf("agent-lsp %v stderr does not explain the refusal (want %q):\n%s", opts.flags, wantStderr, s.stderr.String())
		}
	}

	t.Run("no token", func(t *testing.T) {
		expectExit(t, httpModeOptions{lspArgs: []string{"go:gopls"}}, "requires an auth token")
	})
	t.Run("no-auth on a non-loopback address", func(t *testing.T) {
		expectExit(t, httpModeOptions{flags: []string{"--no-auth", "--listen-addr", "0.0.0.0"}, lspArgs: []string{"go:gopls"}}, "loopback")
	})
	t.Run("no-auth on loopback", func(t *testing.T) {
		s := startHTTPModeServer(t, httpModeOptions{flags: []string{"--no-auth"}, lspArgs: []string{"go:gopls"}, expectRun: true})
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		cs := s.mustConnect(ctx, nil)
		if _, err := cs.ListTools(ctx, nil); err != nil {
			t.Errorf("tools/list without a token under --no-auth: %v", err)
		}
	})
	t.Run("token flag", func(t *testing.T) {
		token := httpModeRandomToken(t)
		s := startHTTPModeServer(t, httpModeOptions{flags: []string{"--token", token}, lspArgs: []string{"go:gopls"}, expectRun: true})
		s.token = token
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if _, err := s.connect(ctx, "", nil); err == nil {
			t.Errorf("--token set, but a client without a token connected")
		}
		cs := s.mustConnect(ctx, nil)
		if _, err := cs.ListTools(ctx, nil); err != nil {
			t.Errorf("tools/list with the --token value: %v", err)
		}
		if !strings.Contains(s.stderr.String(), "process list") {
			t.Errorf("--token did not warn that it exposes the credential")
		}
	})
}

// TestHTTPModeBodyLimit checks the 4 MB request body limit: a request just
// over it is refused with a 4xx, one well under it is served, and the server
// keeps serving afterwards.
func TestHTTPModeBodyLimit(t *testing.T) {
	s := startHTTPModeServer(t, httpModeOptions{token: httpModeRandomToken(t), lspArgs: []string{"go:gopls"}, expectRun: true})
	sid := httpModeRawSession(t, s)

	if code, body := httpModePing(t, s, sid, 2, 1<<20); code != http.StatusOK || !strings.Contains(body, `"id":2`) {
		t.Fatalf("a 1 MB ping was not served: status %d, body %.300s", code, body)
	}

	code, body := httpModePing(t, s, sid, 3, 4<<20+16<<10)
	if code/100 != 4 {
		t.Errorf("a ping over the 4 MB limit: status %d, want 4xx; body %.300s", code, body)
	}
	if code != http.StatusRequestEntityTooLarge {
		t.Logf("note: an over-limit body gets status %d (%q), not 413 Request Entity Too Large", code, strings.TrimSpace(body))
	}

	if code, body := httpModePing(t, s, sid, 4, 16); code != http.StatusOK || !strings.Contains(body, `"id":4`) {
		t.Errorf("after an over-limit request, a small ping on the same session: status %d, body %.300s", code, body)
	}
	if err := s.waitHealthy(5 * time.Second); err != nil {
		t.Errorf("server unhealthy after an over-limit request: %v", err)
	}
}

// TestHTTPModeGracefulShutdown sends SIGTERM while a session is attached and
// gopls is running. agent-lsp must exit promptly and take gopls with it.
func TestHTTPModeGracefulShutdown(t *testing.T) {
	gopls := httpModeGopls(t)
	ws := httpModeCopyGoFixture(t, nil)
	s := startHTTPModeServer(t, httpModeOptions{token: httpModeRandomToken(t), lspArgs: []string{"go", gopls}, expectRun: true})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cs := s.mustConnect(ctx, nil)
	httpModeCall(t, ctx, cs, "start_lsp", map[string]any{"root_dir": ws})
	httpModeCall(t, ctx, cs, "list_symbols", map[string]any{"file_path": filepath.Join(ws, "main.go")})

	pid := s.cmd.Process.Pid
	kids := httpModeChildren(pid)
	sawGopls := false
	for _, name := range kids {
		if strings.Contains(name, "gopls") {
			sawGopls = true
		}
	}
	if !sawGopls {
		t.Fatalf("no gopls child of agent-lsp (pid %d) before shutdown; children: %v", pid, kids)
	}

	sent := time.Now()
	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	code, exited := s.waitExit(10 * time.Second)
	if !exited {
		t.Fatalf("agent-lsp did not exit within 10s of SIGTERM")
	}
	t.Logf("agent-lsp exited %s after SIGTERM with code %d", time.Since(sent).Round(time.Millisecond), code)
	if code != 0 {
		t.Errorf("agent-lsp exited with code %d after SIGTERM; a requested shutdown should exit 0", code)
	}

	var alive []string
	httpModePoll(10*time.Second, func() bool {
		alive = alive[:0]
		for kid, name := range kids {
			if httpModePidAlive(kid) {
				alive = append(alive, fmt.Sprintf("%d (%s)", kid, name))
			}
		}
		return len(alive) == 0
	})
	if len(alive) > 0 {
		t.Errorf("language server processes still running 10s after agent-lsp exited: %v", alive)
	}
}

// TestHTTPModeShutdownWithToolCallInFlight sends SIGTERM while run_tests is
// running a go test that sleeps 30s. agent-lsp must exit promptly, and the
// processes it started for the call must not outlive it.
func TestHTTPModeShutdownWithToolCallInFlight(t *testing.T) {
	slow := httpModeSlowModule(t, 30)
	s := startHTTPModeServer(t, httpModeOptions{token: httpModeRandomToken(t), lspArgs: []string{"go:gopls"}, expectRun: true})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cs := s.mustConnect(ctx, nil)
	go func() { _, _ = callTool(ctx, cs, "run_tests", map[string]any{"workspace_dir": slow, "language": "go"}) }()

	pid := s.cmd.Process.Pid
	// Wait until the test binary itself runs (go test compiles it first),
	// then record the whole tree: go, and the slowmod.test it started.
	var tree map[int]string
	if !httpModePoll(60*time.Second, func() bool {
		tree = httpModeDescendants(pid)
		for _, name := range tree {
			if strings.Contains(name, "slowmod.test") {
				return true
			}
		}
		return false
	}) {
		t.Fatalf("run_tests never started the slowmod test binary under agent-lsp; descendants: %v", tree)
	}
	// Those processes may sit outside agent-lsp's process group, which the
	// harness cleanup kills; kill the recorded PIDs too.
	t.Cleanup(func() {
		for kid := range tree {
			_ = syscall.Kill(kid, syscall.SIGKILL)
		}
	})
	t.Logf("processes under agent-lsp before SIGTERM: %v", tree)

	if err := syscall.Kill(pid, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if _, exited := s.waitExit(10 * time.Second); !exited {
		t.Fatalf("agent-lsp did not exit within 10s of SIGTERM with a tool call in flight")
	}
	var alive []string
	httpModePoll(10*time.Second, func() bool {
		alive = alive[:0]
		for kid, name := range tree {
			if httpModePidAlive(kid) {
				alive = append(alive, fmt.Sprintf("%d (%s)", kid, name))
			}
		}
		return len(alive) == 0
	})
	if len(alive) > 0 {
		t.Errorf("processes agent-lsp started for an in-flight run_tests still run 10s after it exited on SIGTERM: %v", alive)
	}
}

// httpModeSlowModule writes a Go module whose only test sleeps the given
// number of seconds. A fresh nonce in the test source makes each run a new
// test binary, so go test cannot replay a cached pass.
func httpModeSlowModule(t *testing.T, seconds int) string {
	t.Helper()
	dir := httpModeTempDir(t, "als")
	files := map[string]string{
		"go.mod": "module slowmod\n\ngo 1.21\n",
		"slow_test.go": fmt.Sprintf("package slowmod\n\nimport (\n\t\"testing\"\n\t\"time\"\n)\n\nconst nonce = %q\n\n"+
			"func TestSlow(t *testing.T) {\n\t_ = nonce\n\ttime.Sleep(%d * time.Second)\n}\n", httpModeRandomToken(t), seconds),
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}
