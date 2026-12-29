//go:build !windows

package main_test

// End-to-end tests for daemon mode: start_lsp with language_id for Python,
// TypeScript and JavaScript runs the language server inside a detached
// `agent-lsp daemon-broker` process, and agent-lsp talks to it over a unix
// socket. TestDaemonPathDiagnostics covers pushed diagnostics; these tests
// cover the rest of what an agent does through a daemon: navigation, edits,
// several agent-lsp processes on one broker, reconnecting, restarting,
// replacing an outdated broker, server settings, and the daemon CLI.
//
// Every test runs agent-lsp with HOME set to a short directory under /tmp:
// daemon sockets live under $HOME/.cache/agent-lsp/daemons/ (unix socket
// paths are limited to about 104 bytes), and a private HOME keeps these
// daemons apart from any real ones. Every broker a test starts is stopped in
// its cleanup.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// dmDaemonInfo is the part of a broker's daemon.json these tests read.
type dmDaemonInfo struct {
	RootDir    string `json:"root_dir"`
	LanguageID string `json:"language_id"`
	PID        int    `json:"pid"`
	Ready      bool   `json:"ready"`
	Protocol   int    `json:"protocol"`
	SocketPath string `json:"socket_path"`

	path string
}

// dmEnv is one test's private HOME, workspace and agent-lsp config.
type dmEnv struct {
	t    *testing.T
	bin  string
	home string
	ws   string
	cfg  string

	reg *dmRegistry
}

// dmRegistry holds every broker PID seen under a test's HOME, for cleanup.
type dmRegistry struct {
	mu   sync.Mutex
	pids map[int]bool
}

// withT returns the env reporting failures to t (a subtest).
func (e *dmEnv) withT(t *testing.T) *dmEnv {
	c := *e
	c.t = t
	return &c
}

// dmServer is the server entry written to the agent-lsp config.
type dmServer struct {
	languageID string
	extensions []string
	command    []string
	settings   map[string]any
}

func dmPyright(t *testing.T) []string {
	t.Helper()
	p, err := exec.LookPath("pyright-langserver")
	if err != nil {
		skipOrFailInCI(t, "pyright-langserver not installed")
		return nil
	}
	return []string{p, "--stdio"}
}

func dmTypeScriptServer(t *testing.T) []string {
	t.Helper()
	p, err := exec.LookPath("typescript-language-server")
	if err != nil {
		skipOrFailInCI(t, "typescript-language-server not installed")
		return nil
	}
	return []string{p, "--stdio"}
}

// newDMEnv makes a short HOME, a workspace holding files, and a config with
// the given server. Cleanup stops every broker started under the HOME.
func newDMEnv(t *testing.T, srv dmServer, files map[string]string) *dmEnv {
	t.Helper()
	bin := getMultilangBinary(t)
	if bin == "" {
		t.Fatal("could not build agent-lsp")
	}
	home, err := os.MkdirTemp("/tmp", "aldm")
	if err != nil {
		t.Fatal(err)
	}
	ws := t.TempDir()
	// Resolve symlinks (macOS /var -> /private/var) so the root agent-lsp
	// hashes and the paths the server reports agree with the ones used here.
	if r, err := filepath.EvalSymlinks(ws); err == nil {
		ws = r
	}
	e := &dmEnv{t: t, bin: bin, home: home, ws: ws, reg: &dmRegistry{pids: map[int]bool{}}}
	t.Cleanup(func() {
		e.stopBrokers()
		os.RemoveAll(home)
	})
	// Registered after the removal so it runs first (cleanups are LIFO).
	t.Cleanup(func() {
		if t.Failed() {
			e.dumpSpawnLogs()
		}
	})

	for name, content := range files {
		e.write(name, content)
	}
	entry := map[string]any{"language_id": srv.languageID, "extensions": srv.extensions, "command": srv.command}
	if srv.settings != nil {
		entry["settings"] = srv.settings
	}
	conf, _ := json.Marshal(map[string]any{"servers": []any{entry}})
	// The config lives outside the workspace, so it is never part of what the
	// server indexes or what a rename may touch.
	e.cfg = filepath.Join(home, "agent-lsp.json")
	if err := os.WriteFile(e.cfg, conf, 0o644); err != nil {
		t.Fatal(err)
	}
	return e
}

func (e *dmEnv) path(name string) string { return filepath.Join(e.ws, name) }

func (e *dmEnv) write(name, content string) {
	e.t.Helper()
	if err := os.WriteFile(e.path(name), []byte(content), 0o644); err != nil {
		e.t.Fatal(err)
	}
}

func (e *dmEnv) read(name string) string {
	e.t.Helper()
	b, err := os.ReadFile(e.path(name))
	if err != nil {
		e.t.Fatal(err)
	}
	return string(b)
}

func (e *dmEnv) daemonsDir() string { return filepath.Join(e.home, ".cache", "agent-lsp", "daemons") }

// daemons returns the daemon.json of every broker registered under the HOME,
// and remembers their PIDs for cleanup.
func (e *dmEnv) daemons() []dmDaemonInfo {
	files, _ := filepath.Glob(filepath.Join(e.daemonsDir(), "*", "daemon.json"))
	var out []dmDaemonInfo
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var info dmDaemonInfo
		if json.Unmarshal(data, &info) != nil {
			continue
		}
		info.path = f
		e.track(info.PID)
		out = append(out, info)
	}
	return out
}

// onlyDaemon returns the single registered broker, failing the test when
// there is not exactly one.
func (e *dmEnv) onlyDaemon() dmDaemonInfo {
	e.t.Helper()
	ds := e.daemons()
	if len(ds) != 1 {
		e.t.Fatalf("want exactly one daemon broker registered under %s, got %d: %+v", e.daemonsDir(), len(ds), ds)
	}
	return ds[0]
}

func (e *dmEnv) track(pid int) {
	if pid <= 0 {
		return
	}
	e.reg.mu.Lock()
	e.reg.pids[pid] = true
	e.reg.mu.Unlock()
}

// stopBrokers stops every broker started under the HOME: the PIDs seen during
// the test plus any registered now (daemon.json or daemon.pid). SIGTERM first,
// so the broker shuts its language server down; SIGKILL if it lingers.
func (e *dmEnv) stopBrokers() {
	e.daemons()
	pidFiles, _ := filepath.Glob(filepath.Join(e.daemonsDir(), "*", "daemon.pid"))
	for _, f := range pidFiles {
		if b, err := os.ReadFile(f); err == nil {
			if pid, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
				e.track(pid)
			}
		}
	}
	e.reg.mu.Lock()
	var pids []int
	for pid := range e.reg.pids {
		pids = append(pids, pid)
	}
	e.reg.mu.Unlock()
	for _, pid := range pids {
		if dmAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGTERM)
		}
	}
	for _, pid := range pids {
		if !dmWaitGone(pid, 10*time.Second) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

func (e *dmEnv) dumpSpawnLogs() {
	logs, _ := filepath.Glob(filepath.Join(e.home, ".cache", "agent-lsp", "spawn-logs", "*.log"))
	for _, l := range logs {
		b, _ := os.ReadFile(l)
		if len(b) > 6000 {
			b = b[len(b)-6000:]
		}
		e.t.Logf("broker log %s:\n%s", filepath.Base(l), b)
	}
}

// waitForDaemon polls until cond holds for the registered broker(s).
func (e *dmEnv) waitForDaemon(what string, timeout time.Duration, cond func([]dmDaemonInfo) bool) []dmDaemonInfo {
	e.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		ds := e.daemons()
		if cond(ds) {
			return ds
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("timed out after %s waiting for %s; daemons: %+v", timeout, what, ds)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// cli runs an agent-lsp subcommand with the test's HOME, from a temp
// directory, and returns its combined output and exit code.
func (e *dmEnv) cli(args ...string) (string, int) {
	e.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, e.bin, args...)
	cmd.Dir = e.home
	cmd.Env = append(os.Environ(), "HOME="+e.home)
	out, err := cmd.CombinedOutput()
	code := 0
	if err != nil {
		var exit *exec.ExitError
		if !errors.As(err, &exit) {
			e.t.Fatalf("agent-lsp %v: %v\n%s", args, err, out)
		}
		code = exit.ExitCode()
	}
	return string(out), code
}

// dmAlive reports whether pid is a running process. A zombie (exited, not
// yet reaped) counts as gone: a broker that exits while the agent-lsp that
// spawned it is still running stays a zombie, because agent-lsp never waits
// for it, and a zombie still answers signal 0.
func dmAlive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	return !dmZombie(pid)
}

// dmZombie reports whether ps shows pid as a zombie.
func dmZombie(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	return strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

func dmWaitGone(pid int, timeout time.Duration) bool {
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); time.Sleep(100 * time.Millisecond) {
		if !dmAlive(pid) {
			return true
		}
	}
	return !dmAlive(pid)
}

// dmSession is one agent-lsp process, connected over MCP stdio.
type dmSession struct {
	t       *testing.T
	ctx     context.Context
	session *mcp.ClientSession
	cmd     *exec.Cmd
	name    string
}

// withT returns the session reporting failures to t (a subtest).
func (s *dmSession) withT(t *testing.T) *dmSession {
	c := *s
	c.t = t
	return &c
}

// connect starts an agent-lsp process with the test's HOME and config.
// extraEnv is appended to the environment.
func (e *dmEnv) connect(ctx context.Context, name string, extraEnv ...string) *dmSession {
	e.t.Helper()
	cmd := exec.Command(e.bin, "--config", e.cfg)
	cmd.Dir = e.home
	cmd.Env = append(append(os.Environ(), "HOME="+e.home, "AGENT_LSP_OUTPUT_FORMAT=json"), extraEnv...)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "daemon-mode-test-" + name, Version: "1"}, nil).Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		e.t.Fatal(err)
	}
	s := &dmSession{t: e.t, ctx: ctx, session: session, cmd: cmd, name: name}
	e.t.Cleanup(func() { _ = session.Close() })
	return s
}

// close ends the agent-lsp process and waits for it to exit.
func (s *dmSession) close() {
	s.t.Helper()
	_ = s.session.Close()
	if s.cmd.Process != nil && !dmWaitGone(s.cmd.Process.Pid, 15*time.Second) {
		s.t.Fatalf("agent-lsp %s did not exit after its session closed", s.name)
	}
}

// call runs a tool and returns its text and whether it reported an error.
func (s *dmSession) call(name string, args map[string]any) (string, bool) {
	s.t.Helper()
	r, err := callTool(s.ctx, s.session, name, args)
	if err != nil {
		s.t.Fatalf("[%s] %s: %v", s.name, name, err)
	}
	text, _ := textFromResult(r)
	return text, r.IsError
}

// must runs a tool and fails the test if it reports an error.
func (s *dmSession) must(name string, args map[string]any) string {
	s.t.Helper()
	out, isErr := s.call(name, args)
	if isErr {
		s.t.Fatalf("[%s] %s %v: error: %s", s.name, name, args, out)
	}
	return out
}

// poll repeats a tool call until ok accepts its result or timeout passes, and
// returns the last result. It is for answers that depend on the server having
// indexed the workspace, which takes a few seconds after a broker starts.
func (s *dmSession) poll(name string, args map[string]any, timeout time.Duration, ok func(out string, isErr bool) bool) (string, bool) {
	s.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		out, isErr := s.call(name, args)
		if good := ok(out, isErr); good || time.Now().After(deadline) {
			return out, good
		}
		time.Sleep(time.Second)
	}
}

// startLsp calls start_lsp with language_id and checks it ran a broker.
func (s *dmSession) startLsp(e *dmEnv, languageID string) {
	s.t.Helper()
	if out := s.must("start_lsp", map[string]any{"root_dir": e.ws, "language_id": languageID}); !strings.Contains(out, "started") {
		s.t.Fatalf("[%s] start_lsp: %s", s.name, out)
	}
	if len(e.daemons()) == 0 {
		s.t.Fatalf("[%s] start_lsp with language_id %s did not run a daemon broker; the test would not cover daemon mode", s.name, languageID)
	}
}

// --- Python fixture ---------------------------------------------------------

const dmLibPy = `def greet(name: str) -> str:
    return "hello " + name


class Counter:
    def __init__(self) -> None:
        self.total = 0

    def bump(self, step: int) -> int:
        self.total += step
        return self.total
`

const dmMainPy = `from lib import Counter, greet

message = greet("world")
counter = Counter()
counter.bump(2)
print(message.upper())
`

const dmBadPy = "count: int = \"not a number\"\n"

func dmPythonFiles() map[string]string {
	return map[string]string{"lib.py": dmLibPy, "main.py": dmMainPy, "bad.py": dmBadPy}
}

func dmPythonServer(t *testing.T) dmServer {
	return dmServer{languageID: "python", extensions: []string{"py"}, command: dmPyright(t)}
}

// isAssignErr reports whether pyright's message for a bad assignment is in out.
func isAssignErr(out string) bool {
	return strings.Contains(out, "not assignable") || strings.Contains(out, "is incompatible")
}

// referencesFrom reports whether a find_references result lists a location in
// the named file.
func referencesFrom(out, file string) bool { return strings.Contains(out, file) }

// greetRefs asks for the references of greet (lib.py 1:5) until main.py's use
// shows up: a fresh broker answers "still being indexed" for a few seconds.
func greetRefs(s *dmSession, e *dmEnv, timeout time.Duration) (string, bool) {
	s.t.Helper()
	out, ok := s.poll("find_references", map[string]any{"file_path": e.path("lib.py"), "line": 1, "column": 5}, timeout,
		func(out string, isErr bool) bool { return !isErr && referencesFrom(out, "main.py") })
	if !ok {
		// Shows whether the broker ever marked itself ready.
		s.t.Logf("registry when find_references gave up: %+v", e.daemons())
	}
	return out, ok
}

// coldDiagnostics asks for a file's diagnostics on a server that has just
// started, until want accepts them or 30s pass. Polled because on a cold
// server get_diagnostics now and then returns an empty list for a file with
// errors: pyright's first publication can be empty. That race is not
// specific to daemon mode (it shows in direct mode too, with server settings)
// and is left to its own test; here it would only make the check flaky.
func coldDiagnostics(s *dmSession, file string, want func(string) bool) string {
	s.t.Helper()
	calls := 0
	first, firstErr := "", false
	out, ok := s.poll("get_diagnostics", map[string]any{"file_path": file}, 30*time.Second,
		func(out string, isErr bool) bool {
			calls++
			if calls == 1 {
				first, firstErr = out, isErr
			}
			return !isErr && want(out)
		})
	if ok && calls > 1 {
		// What the first call said tells an error (fine: the agent is told)
		// from an empty success (a false clean, the bug worth fixing).
		s.t.Logf("get_diagnostics on a cold server needed %d calls; the first returned isError=%v: %.300s", calls, firstErr, first)
	}
	return out
}

// TestDaemonModePythonTools drives the everyday tools through a pyright
// daemon: references, definition, hover, completions, rename (preview and
// apply) and diagnostics that follow edits on disk.
func TestDaemonModePythonTools(t *testing.T) {
	srv := dmPythonServer(t)
	e := newDMEnv(t, srv, dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")
	s.startLsp(e, "python")
	if d := e.onlyDaemon(); d.Protocol != 3 {
		t.Errorf("broker registered protocol %d, want 3", d.Protocol)
	}

	// Subtests report through their own t, not the parent's.
	sub := func(name string, fn func(t *testing.T, e *dmEnv, s *dmSession)) {
		t.Run(name, func(t *testing.T) { fn(t, e.withT(t), s.withT(t)) })
	}

	sub("find_references", func(t *testing.T, e *dmEnv, s *dmSession) {
		start := time.Now()
		out, ok := greetRefs(s, e, 90*time.Second)
		if !ok {
			t.Fatalf("find_references on greet never listed main.py: %s", out)
		}
		t.Logf("first complete find_references after %s", time.Since(start).Round(time.Millisecond))
	})

	sub("go_to_definition", func(t *testing.T, e *dmEnv, s *dmSession) {
		out := s.must("go_to_definition", map[string]any{"file_path": e.path("main.py"), "line": 3, "column": 11})
		if !strings.Contains(out, "lib.py") {
			t.Fatalf("definition of greet (main.py 3:11) is not in lib.py: %s", out)
		}
	})

	sub("inspect_symbol", func(t *testing.T, e *dmEnv, s *dmSession) {
		out := s.must("inspect_symbol", map[string]any{"file_path": e.path("lib.py"), "line": 1, "column": 5})
		if !strings.Contains(out, "greet") || !strings.Contains(out, "str") {
			t.Fatalf("inspect_symbol on greet lacks its signature: %s", out)
		}
	})

	sub("get_completions", func(t *testing.T, e *dmEnv, s *dmSession) {
		// main.py line 6 is `print(message.upper())`; column 15 is just after
		// "message.", where the members of str are offered.
		out := s.must("get_completions", map[string]any{"file_path": e.path("main.py"), "line": 6, "column": 15})
		for _, want := range []string{"upper", "lower", "strip"} {
			if !strings.Contains(out, want) {
				t.Errorf("completions after message. lack %q: %.600s", want, out)
			}
		}
	})

	sub("diagnostics_follow_edits", func(t *testing.T, e *dmEnv, s *dmSession) {
		s.must("open_document", map[string]any{"file_path": e.path("bad.py")})
		out := s.must("get_diagnostics", map[string]any{"file_path": e.path("bad.py")})
		if !isAssignErr(out) {
			t.Fatalf("initial type error not reported: %s", out)
		}
		// Fixed on disk: the error must go away, not be served from cache.
		e.write("bad.py", "count: int = 3\n")
		out = s.must("get_diagnostics", map[string]any{"file_path": e.path("bad.py")})
		if isAssignErr(out) || strings.Contains(out, "not a number") {
			t.Fatalf("diagnostics are stale after fixing bad.py: %s", out)
		}
		// A different error: the new one is reported, the old one is not.
		e.write("bad.py", "label: str = 42\n")
		out = s.must("get_diagnostics", map[string]any{"file_path": e.path("bad.py")})
		if !isAssignErr(out) || !strings.Contains(out, "42") {
			t.Fatalf("new type error (label: str = 42) not reported: %s", out)
		}
		if strings.Contains(out, "not a number") || strings.Contains(out, "\"int\"") {
			t.Fatalf("diagnostics still carry the first error: %s", out)
		}
		// Without file_path: every open document, same fresh answer.
		out = s.must("get_diagnostics", map[string]any{})
		if !strings.Contains(out, "42") || strings.Contains(out, "not a number") {
			t.Fatalf("get_diagnostics without file_path is stale: %s", out)
		}
	})

	sub("rename_symbol", func(t *testing.T, e *dmEnv, s *dmSession) {
		if _, ok := greetRefs(s, e, 60*time.Second); !ok {
			t.Fatal("workspace not indexed; rename would be incomplete")
		}
		args := map[string]any{"file_path": e.path("lib.py"), "line": 1, "column": 5, "new_name": "welcome", "dry_run": true}
		out := s.must("rename_symbol", args)
		if !strings.Contains(out, "lib.py") || !strings.Contains(out, "main.py") {
			t.Fatalf("rename preview does not cover lib.py and main.py: %s", out)
		}
		if e.read("lib.py") != dmLibPy || e.read("main.py") != dmMainPy {
			t.Fatal("rename dry_run changed files on disk")
		}

		delete(args, "dry_run")
		out = s.must("rename_symbol", args)
		t.Logf("rename: %s", out)
		wantLib := strings.Replace(dmLibPy, "def greet(", "def welcome(", 1)
		wantMain := strings.ReplaceAll(dmMainPy, "greet", "welcome")
		if got := e.read("lib.py"); got != wantLib {
			t.Errorf("lib.py after rename:\n%s\nwant:\n%s", got, wantLib)
		}
		if got := e.read("main.py"); got != wantMain {
			t.Errorf("main.py after rename:\n%s\nwant:\n%s", got, wantMain)
		}
		// The server must see the renamed files too: references of the new
		// name reach main.py.
		out, ok := s.poll("find_references", map[string]any{"file_path": e.path("lib.py"), "line": 1, "column": 5}, 30*time.Second,
			func(out string, isErr bool) bool { return !isErr && referencesFrom(out, "main.py") })
		if !ok {
			t.Errorf("after the rename, references of welcome do not reach main.py: %s", out)
		}
		out = s.must("get_diagnostics", map[string]any{"file_path": e.path("main.py")})
		if strings.Contains(out, "greet") || strings.Contains(strings.ToLower(out), "unknown import") {
			t.Errorf("main.py has diagnostics after the rename: %s", out)
		}
	})
}

// TestDaemonModeSharedBroker runs two agent-lsp processes on one workspace:
// they share one broker, both get answers and pushed diagnostics, and one
// leaving does not break the other.
func TestDaemonModeSharedBroker(t *testing.T) {
	srv := dmPythonServer(t)
	e := newDMEnv(t, srv, dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	a := e.connect(ctx, "a")
	a.startLsp(e, "python")
	first := e.onlyDaemon()
	b := e.connect(ctx, "b")
	b.startLsp(e, "python")
	if d := e.onlyDaemon(); d.PID != first.PID {
		t.Fatalf("second agent-lsp started its own broker (PID %d) instead of joining PID %d", d.PID, first.PID)
	}

	// Both open the same file and both see its error: the broker relays the
	// server's pushed diagnostics to every connection.
	for _, s := range []*dmSession{a, b} {
		s.must("open_document", map[string]any{"file_path": e.path("bad.py")})
	}
	for _, s := range []*dmSession{a, b} {
		if out := coldDiagnostics(s, e.path("bad.py"), isAssignErr); !isAssignErr(out) {
			t.Errorf("[%s] type error not reported through the shared broker: %s", s.name, out)
		}
	}
	for _, s := range []*dmSession{a, b} {
		if out, ok := greetRefs(s, e, 90*time.Second); !ok {
			t.Errorf("[%s] find_references through the shared broker: %s", s.name, out)
		}
	}
	// Interleaved requests from both at once: each gets its own answer.
	var wg sync.WaitGroup
	results := make([]string, 2)
	for i, s := range []*dmSession{a, b} {
		wg.Add(1)
		go func(i int, s *dmSession) {
			defer wg.Done()
			for j := 0; j < 5; j++ {
				r, err := callTool(ctx, s.session, "go_to_definition", map[string]any{"file_path": e.path("main.py"), "line": 3, "column": 11})
				if err != nil {
					results[i] = "error: " + err.Error()
					return
				}
				text, _ := textFromResult(r)
				if r.IsError || !strings.Contains(text, "lib.py") {
					results[i] = "bad answer: " + text
					return
				}
			}
			results[i] = "ok"
		}(i, s)
	}
	wg.Wait()
	for i, r := range results {
		if r != "ok" {
			t.Errorf("concurrent go_to_definition from session %d: %s", i, r)
		}
	}

	// A goes away. The broker stays, and B keeps working, including
	// diagnostics for an edit made after A left.
	a.close()
	if !dmAlive(first.PID) {
		t.Fatal("the broker exited when one of its two clients disconnected")
	}
	e.write("bad.py", "label: str = 42\n")
	out := b.must("get_diagnostics", map[string]any{"file_path": e.path("bad.py")})
	if !strings.Contains(out, "42") || strings.Contains(out, "not a number") {
		t.Errorf("[b] diagnostics after the other client left are missing or stale: %s", out)
	}
	if out, ok := greetRefs(b, e, 30*time.Second); !ok {
		t.Errorf("[b] find_references after the other client left: %s", out)
	}
}

// TestDaemonModeReconnect checks that the broker outlives agent-lsp and that
// a new agent-lsp joins it and is served at once.
func TestDaemonModeReconnect(t *testing.T) {
	srv := dmPythonServer(t)
	e := newDMEnv(t, srv, dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()

	s1 := e.connect(ctx, "first")
	s1.startLsp(e, "python")
	d := e.onlyDaemon()
	if out, ok := greetRefs(s1, e, 90*time.Second); !ok {
		t.Fatalf("find_references before reconnect: %s", out)
	}
	s1.close()
	if !dmAlive(d.PID) {
		t.Fatal("broker exited with its only client; it should stay for the next session")
	}

	s2 := e.connect(ctx, "second")
	s2.startLsp(e, "python")
	if d2 := e.onlyDaemon(); d2.PID != d.PID {
		t.Fatalf("the new agent-lsp started broker PID %d instead of reusing PID %d", d2.PID, d.PID)
	}
	// The broker is warm, so the first query is answered without polling.
	start := time.Now()
	out, isErr := s2.call("find_references", map[string]any{"file_path": e.path("lib.py"), "line": 1, "column": 5})
	if isErr || !referencesFrom(out, "main.py") {
		t.Errorf("first find_references on the reused broker: %s", out)
	}
	t.Logf("first find_references on the reused broker took %s", time.Since(start).Round(time.Millisecond))
	s2.must("open_document", map[string]any{"file_path": e.path("bad.py")})
	if out := s2.must("get_diagnostics", map[string]any{"file_path": e.path("bad.py")}); !isAssignErr(out) {
		t.Errorf("diagnostics on the reused broker: %s", out)
	}
}

// TestDaemonModeReconnectSeesDiskChanges checks that a document an earlier
// agent-lsp opened does not keep shadowing the file on disk after that
// agent-lsp exits. Its client only closes the socket; if the broker leaves
// the document open on the server, the server keeps answering from the old
// buffer for every later client. (Control: when the first session never
// opened main.py, the same disk change is picked up, so the leftover open
// document is the cause, not missing file watching.)
func TestDaemonModeReconnectSeesDiskChanges(t *testing.T) {
	srv := dmPythonServer(t)
	e := newDMEnv(t, srv, dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	s1 := e.connect(ctx, "first")
	s1.startLsp(e, "python")
	// Opens main.py on the server.
	if out := s1.must("go_to_definition", map[string]any{"file_path": e.path("main.py"), "line": 3, "column": 11}); !strings.Contains(out, "lib.py") {
		t.Fatalf("go_to_definition in the first session: %s", out)
	}
	if out, ok := greetRefs(s1, e, 90*time.Second); !ok {
		t.Fatalf("find_references in the first session: %s", out)
	}
	s1.close()

	// main.py stops using greet while no agent-lsp is connected.
	e.write("main.py", "from lib import Counter\n\ncounter = Counter()\ncounter.bump(2)\n")

	s2 := e.connect(ctx, "second")
	s2.startLsp(e, "python")
	// Only lib.py is touched by this session. Polled briefly, to give a file
	// watcher the chance to report the change.
	out, ok := s2.poll("find_references", map[string]any{"file_path": e.path("lib.py"), "line": 1, "column": 5}, 15*time.Second,
		func(out string, isErr bool) bool { return !isErr && !referencesFrom(out, "main.py") })
	if !ok {
		t.Errorf("references of greet still list main.py, which no longer uses it: the server answers from the buffer the previous agent-lsp left open: %s", out)
	}
}

// TestDaemonModeBrokerCrash kills the broker while a request is in flight.
// The pending tool call must fail promptly rather than wait out its request
// timeout, the dead broker must not be reported as running, and start_lsp
// must bring a new one.
func TestDaemonModeBrokerCrash(t *testing.T) {
	srv := dmPythonServer(t)
	e := newDMEnv(t, srv, dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")
	s.startLsp(e, "python")
	if out, ok := greetRefs(s, e, 90*time.Second); !ok {
		t.Fatalf("find_references before the crash: %s", out)
	}
	s.must("open_document", map[string]any{"file_path": e.path("main.py")})
	broker := e.onlyDaemon().PID
	// Freeze the language server so the next request stays pending.
	servers := dmFreeze(t, broker)

	type result struct {
		text  string
		isErr bool
		err   error
		took  time.Duration
	}
	done := make(chan result, 1)
	go func() {
		start := time.Now()
		callCtx, callCancel := context.WithTimeout(ctx, 90*time.Second)
		defer callCancel()
		r, err := callTool(callCtx, s.session, "go_to_definition", map[string]any{"file_path": e.path("main.py"), "line": 3, "column": 11})
		res := result{err: err, took: time.Since(start)}
		if err == nil {
			res.text, _ = textFromResult(r)
			res.isErr = r.IsError
		}
		done <- res
	}()
	select {
	case r := <-done:
		t.Fatalf("go_to_definition returned before the broker was killed, with the server frozen: %+v", r)
	case <-time.After(2 * time.Second):
	}
	killed := time.Now()
	_ = syscall.Kill(broker, syscall.SIGKILL)
	r := <-done
	sinceKill := time.Since(killed).Round(time.Millisecond)
	t.Logf("pending go_to_definition returned %s after the broker was killed: err=%v isError=%v %s", sinceKill, r.err, r.isErr, r.text)
	if sinceKill > 10*time.Second {
		t.Errorf("a request pending when the broker died returned only after %s; it should fail as soon as the socket closes", sinceKill)
	}
	if r.err == nil && !r.isErr {
		t.Errorf("go_to_definition reported success with its broker dead: %s", r.text)
	}
	for _, p := range servers {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}

	// The broker is dead (a zombie while the agent-lsp that spawned it runs).
	if out, _ := e.cli("daemon-status"); strings.Contains(out, strconv.Itoa(broker)) {
		t.Errorf("daemon-status lists broker PID %d, which was killed: %s", broker, out)
	}

	s.startLsp(e, "python")
	if d := e.onlyDaemon(); d.PID == broker {
		t.Fatalf("start_lsp after the crash did not start a new broker")
	}
	if out := s.must("go_to_definition", map[string]any{"file_path": e.path("main.py"), "line": 3, "column": 11}); !strings.Contains(out, "lib.py") {
		t.Errorf("go_to_definition through the new broker: %s", out)
	}
}

// TestDaemonModeRestart calls restart_lsp_server on a daemon-backed session;
// the tools must work afterwards.
func TestDaemonModeRestart(t *testing.T) {
	srv := dmPythonServer(t)
	e := newDMEnv(t, srv, dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")
	s.startLsp(e, "python")
	s.must("open_document", map[string]any{"file_path": e.path("bad.py")})
	if out, ok := greetRefs(s, e, 90*time.Second); !ok {
		t.Fatalf("find_references before restart: %s", out)
	}

	broker := e.onlyDaemon().PID
	serverBefore := dmChildren(broker)

	start := time.Now()
	out, isErr := s.call("restart_lsp_server", map[string]any{})
	t.Logf("restart_lsp_server (%s): isError=%v %s", time.Since(start).Round(time.Millisecond), isErr, out)
	if isErr {
		t.Errorf("restart_lsp_server failed on a daemon-backed session: %s", out)
	}
	t.Logf("language server PIDs under the broker: before %v, after %v", serverBefore, dmChildren(broker))

	// Whatever restart did, the session must still answer.
	if out, isErr := s.call("get_diagnostics", map[string]any{"file_path": e.path("bad.py")}); isErr || !isAssignErr(out) {
		t.Errorf("get_diagnostics after restart_lsp_server: isError=%v %s", isErr, out)
	}
	// restart_lsp_server replaces the daemon, so the fresh one indexes
	// before it answers references, as at startup.
	if out, ok := greetRefs(s, e, 90*time.Second); !ok {
		t.Errorf("find_references after restart_lsp_server: %s", out)
	}
	if after := e.onlyDaemon().PID; after == broker {
		t.Errorf("restart_lsp_server kept the same broker (PID %d); the language server was not restarted", broker)
	}

	// start_lsp brings the session back (the workaround when restart fails).
	s.startLsp(e, "python")
	if out := s.must("get_diagnostics", map[string]any{"file_path": e.path("bad.py")}); !isAssignErr(out) {
		t.Errorf("get_diagnostics after start_lsp following the restart: %s", out)
	}
}

// TestDaemonModeScope checks the user's pyrightconfig.json around a scoped
// daemon. The daemon outlives the session that scoped it, so the config must
// stay in place when that session or a restart ends, and come back when the
// daemon stops or, after a crash, when the next one starts or on daemon-stop.
func TestDaemonModeScope(t *testing.T) {
	const config, userConfig = "pyrightconfig.json", `{"include": ["."], "strict": ["lib.py"]}`
	const backup = config + ".agent-lsp-backup"
	files := dmPythonFiles()
	files[config] = userConfig
	e := newDMEnv(t, dmPythonServer(t), files)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	scoped := func(scope string) {
		t.Helper()
		if got := e.read(config); !strings.Contains(got, `"`+scope+`"`) || strings.Contains(got, "strict") {
			t.Errorf("config = %s, want it scoped to %s", got, scope)
		}
		if got := e.read(backup); got != userConfig {
			t.Errorf("backup = %s, want the user's", got)
		}
	}
	restored := func() {
		t.Helper()
		if got := e.read(config); got != userConfig {
			t.Errorf("config = %s, want the user's %s", got, userConfig)
		}
		if _, err := os.Stat(e.path(backup)); !os.IsNotExist(err) {
			t.Errorf("the backup is still there: %v", err)
		}
	}
	start := func(s *dmSession, scope string) {
		t.Helper()
		s.must("start_lsp", map[string]any{"root_dir": e.ws, "language_id": "python", "scope": scope})
		scoped(scope)
	}

	a := e.connect(ctx, "a")
	start(a, "one")
	a.close()
	scoped("one")

	b := e.connect(ctx, "b")
	start(b, "two")
	before := e.onlyDaemon().PID
	b.must("restart_lsp_server", map[string]any{})
	if e.onlyDaemon().PID == before {
		t.Fatal("restart_lsp_server kept the same broker; the test would not cover a restart")
	}
	scoped("two")
	b.close()
	if out, code := e.cli("daemon-stop", "--root-dir="+e.ws, "--language=python"); code != 0 {
		t.Fatalf("daemon-stop: exit %d: %s", code, out)
	}
	restored()

	c := e.connect(ctx, "c")
	for scope, recover := range map[string]func(){
		"three": func() { c.startLsp(e, "python") },
		"four":  func() { e.cli("daemon-stop", "--all") },
	} {
		start(c, scope)
		broker := e.onlyDaemon().PID
		for _, p := range append(dmChildren(broker), broker) {
			_ = syscall.Kill(p, syscall.SIGKILL)
		}
		if !dmWaitGone(broker, 10*time.Second) {
			t.Fatalf("broker PID %d survived SIGKILL", broker)
		}
		scoped(scope)
		recover()
		restored()
	}
}

// TestDaemonModeStopFrozenServer stops a daemon whose language server no longer
// answers, which is when users are told to run daemon-stop.
func TestDaemonModeStopFrozenServer(t *testing.T) {
	for _, blockedWrite := range []bool{false, true} {
		t.Run(fmt.Sprintf("blockedWrite=%v", blockedWrite), func(t *testing.T) {
			files := dmPythonFiles()
			// More than a pipe holds, so writing it to a frozen server blocks.
			files["big.py"] = strings.Repeat("x = 1\n", 200_000)
			e := newDMEnv(t, dmPythonServer(t), files)
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			s := e.connect(ctx, "a")
			s.must("start_lsp", map[string]any{"root_dir": e.ws, "language_id": "python", "scope": "one"})
			servers := dmFreeze(t, e.onlyDaemon().PID)
			if blockedWrite {
				go func() {
					_, _ = callTool(ctx, s.session, "open_document", map[string]any{"file_path": e.path("big.py"), "language_id": "python"})
				}()
				time.Sleep(2 * time.Second) // for the write to reach the server
			}
			if out, code := e.cli("daemon-stop", "--root-dir="+e.ws, "--language=python"); code != 0 {
				t.Errorf("daemon-stop: exit %d: %s", code, out)
			}
			if _, err := os.Stat(e.path("pyrightconfig.json")); !os.IsNotExist(err) {
				t.Errorf("the generated config is still there after daemon-stop: %v", err)
			}
			for _, p := range servers {
				if dmAlive(p) {
					t.Errorf("language server PID %d outlived its daemon", p)
				}
			}
		})
	}
}

// TestDaemonModeStopFrozenBroker checks that a daemon that does not stop is
// reported, and that no second one is started beside it.
func TestDaemonModeStopFrozenBroker(t *testing.T) {
	e := newDMEnv(t, dmPythonServer(t), dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")
	s.must("start_lsp", map[string]any{"root_dir": e.ws, "language_id": "python", "scope": "one"})
	d := e.waitForDaemon("broker ready", 60*time.Second, func(ds []dmDaemonInfo) bool { return len(ds) == 1 && ds[0].Ready })[0]
	_ = syscall.Kill(d.PID, syscall.SIGSTOP)
	t.Cleanup(func() { _ = syscall.Kill(d.PID, syscall.SIGCONT) })

	if out, isErr := s.call("restart_lsp_server", map[string]any{}); !isErr || !strings.Contains(out, "still running") {
		t.Errorf("restart_lsp_server: isError=%v: %s", isErr, out)
	}

	raw, err := os.ReadFile(d.path)
	if err != nil {
		t.Fatal(err)
	}
	outdated := regexp.MustCompile(`"protocol": \d+`).ReplaceAll(raw, []byte(`"protocol": 1`))
	if err := os.WriteFile(d.path, outdated, 0o644); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan int, 1)
	go func() {
		_, code := e.cli("daemon-stop", "--all")
		stopped <- code
	}()
	if out, isErr := s.call("start_lsp", map[string]any{"root_dir": e.ws, "language_id": "python"}); !isErr || !strings.Contains(out, "still running") {
		t.Errorf("start_lsp with an outdated broker that does not stop: isError=%v: %s", isErr, out)
	}
	if code := <-stopped; code != 1 {
		t.Errorf("daemon-stop --all: exit %d, want 1", code)
	}
	if got := e.onlyDaemon().PID; got != d.PID {
		t.Errorf("daemon PID = %d, want still %d", got, d.PID)
	}

	// The daemon keeps its scope until it does stop.
	if got := e.read("pyrightconfig.json"); !strings.Contains(got, `"one"`) {
		t.Errorf("config = %s, want it still scoped", got)
	}
	_ = syscall.Kill(d.PID, syscall.SIGCONT)
	if !dmWaitGone(d.PID, 10*time.Second) {
		t.Fatalf("broker PID %d did not stop", d.PID)
	}
	if _, err := os.Stat(e.path("pyrightconfig.json")); !os.IsNotExist(err) {
		t.Errorf("the generated config is still there after the daemon stopped: %v", err)
	}
}

// TestDaemonModeStopCannotRestore stops a daemon while the project is read-only.
func TestDaemonModeStopCannotRestore(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can write to a read-only directory")
	}
	const userConfig = `{"include": ["."]}`
	files := dmPythonFiles()
	files["pyrightconfig.json"] = userConfig
	e := newDMEnv(t, dmPythonServer(t), files)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")
	s.must("start_lsp", map[string]any{"root_dir": e.ws, "language_id": "python", "scope": "one"})
	if err := os.Chmod(e.ws, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(e.ws, 0o755) })
	if out, code := e.cli("daemon-stop", "--root-dir="+e.ws, "--language=python"); code != 1 || !strings.Contains(out, "could not be undone") {
		t.Errorf("daemon-stop: exit %d: %s", code, out)
	}
	if out, code := e.cli("daemon-stop", "--all"); code != 1 || !strings.Contains(out, "could not be undone") {
		t.Errorf("daemon-stop --all while the project is read-only: exit %d: %s", code, out)
	}
	if err := os.Chmod(e.ws, 0o755); err != nil {
		t.Fatal(err)
	}
	if out, code := e.cli("daemon-stop", "--all"); code != 0 {
		t.Errorf("daemon-stop --all: exit %d: %s", code, out)
	}
	if got := e.read("pyrightconfig.json"); got != userConfig {
		t.Errorf("config = %s, want the user's %s", got, userConfig)
	}
}

// TestDaemonModeScopeSlowStart gives up on a broker that takes too long to
// start. It is still running, so it keeps the scope until it exits.
func TestDaemonModeScopeSlowStart(t *testing.T) {
	const userConfig = `{"include": ["."]}`
	srv := dmServer{languageID: "python", extensions: []string{"py"}, command: []string{"sleep", "60"}}
	e := newDMEnv(t, srv, map[string]string{"pyrightconfig.json": userConfig})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s := e.connect(ctx, "a", "AGENT_LSP_BROKER_TIMEOUT_MS=1500")
	if out, isErr := s.call("start_lsp", map[string]any{"root_dir": e.ws, "language_id": "python", "scope": "one"}); !isErr {
		t.Fatalf("start_lsp: %s", out)
	}
	if got := e.read("pyrightconfig.json"); !strings.Contains(got, `"one"`) {
		t.Errorf("config = %s, want it still scoped", got)
	}
	files, _ := filepath.Glob(filepath.Join(e.daemonsDir(), "*", "daemon.pid"))
	if len(files) != 1 {
		t.Fatalf("daemon.pid files = %v, want one", files)
	}
	b, _ := os.ReadFile(files[0])
	broker, _ := strconv.Atoi(string(b))
	// Its language server dies, so the broker fails to start and exits.
	for _, p := range dmChildren(broker) {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
	if !dmWaitGone(broker, 10*time.Second) {
		t.Fatalf("broker PID %d is still running", broker)
	}
	if got := e.read("pyrightconfig.json"); got != userConfig {
		t.Errorf("config = %s, want the user's %s", got, userConfig)
	}
}

// TestDaemonModeScopeKilledDuringStart kills agent-lsp, and then the broker,
// while the broker still waits for its language server to initialize.
func TestDaemonModeScopeKilledDuringStart(t *testing.T) {
	const userConfig = `{"include": ["."]}`
	srv := dmServer{languageID: "python", extensions: []string{"py"}, command: []string{"sleep", "60"}}
	e := newDMEnv(t, srv, map[string]string{"pyrightconfig.json": userConfig})
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")
	go func() {
		_, _ = callTool(ctx, s.session, "start_lsp", map[string]any{"root_dir": e.ws, "language_id": "python", "scope": "one"})
	}()
	var broker int
	for broker == 0 || len(dmChildren(broker)) == 0 {
		if ctx.Err() != nil {
			t.Fatal("no broker with a language server appeared")
		}
		time.Sleep(50 * time.Millisecond)
		if files, _ := filepath.Glob(filepath.Join(e.daemonsDir(), "*", "daemon.pid")); len(files) == 1 {
			b, _ := os.ReadFile(files[0])
			broker, _ = strconv.Atoi(string(b))
		}
	}
	for _, p := range append(dmChildren(broker), s.cmd.Process.Pid, broker) {
		_ = syscall.Kill(p, syscall.SIGKILL)
	}
	if !dmWaitGone(broker, 10*time.Second) {
		t.Fatalf("broker PID %d survived SIGKILL", broker)
	}
	if got := e.read("pyrightconfig.json"); got == userConfig {
		t.Fatal("the scope was not in place yet; this test covers nothing")
	}
	e.cli("daemon-stop", "--all")
	if got := e.read("pyrightconfig.json"); got != userConfig {
		t.Errorf("config = %s, want the user's %s", got, userConfig)
	}
}

// dmFreeze suspends the language server under a broker, so that it stops
// answering, and returns its PIDs. Cleanup kills it.
func dmFreeze(t *testing.T, broker int) []int {
	t.Helper()
	servers := dmChildren(broker)
	if len(servers) == 0 {
		t.Fatalf("no language server process under broker PID %d", broker)
	}
	for _, p := range servers {
		_ = syscall.Kill(p, syscall.SIGSTOP)
		t.Cleanup(func() { _ = syscall.Kill(p, syscall.SIGKILL) })
	}
	return servers
}

// dmChildren returns the PIDs of pid's child processes (the language server
// under a broker).
func dmChildren(pid int) []int {
	out, _ := exec.Command("pgrep", "-P", strconv.Itoa(pid)).Output()
	var pids []int
	for _, f := range strings.Fields(string(out)) {
		if p, err := strconv.Atoi(f); err == nil {
			pids = append(pids, p)
		}
	}
	return pids
}

// TestDaemonModeOutdatedBroker checks that a broker registered with an older
// protocol is replaced when agent-lsp connects. The old broker is simulated
// by rewriting a running broker's daemon.json: the registry is all agent-lsp
// reads to decide, so this is the state an older agent-lsp leaves behind.
func TestDaemonModeOutdatedBroker(t *testing.T) {
	for _, tc := range []struct {
		name  string
		patch func(m map[string]any)
	}{
		{"no_protocol_field", func(m map[string]any) { delete(m, "protocol") }},
		{"protocol_1", func(m map[string]any) { m["protocol"] = 1 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := dmPythonServer(t)
			e := newDMEnv(t, srv, dmPythonFiles())
			ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
			defer cancel()

			s1 := e.connect(ctx, "old")
			s1.startLsp(e, "python")
			// Wait for ready: the broker rewrites daemon.json when it becomes
			// ready, which would undo the patch below.
			old := e.waitForDaemon("broker ready", 60*time.Second, func(ds []dmDaemonInfo) bool { return len(ds) == 1 && ds[0].Ready })[0]
			s1.close()

			raw, err := os.ReadFile(old.path)
			if err != nil {
				t.Fatal(err)
			}
			var m map[string]any
			if err := json.Unmarshal(raw, &m); err != nil {
				t.Fatal(err)
			}
			tc.patch(m)
			patched, _ := json.MarshalIndent(m, "", "  ")
			if err := os.WriteFile(old.path, patched, 0o644); err != nil {
				t.Fatal(err)
			}

			s2 := e.connect(ctx, "new")
			start := time.Now()
			s2.startLsp(e, "python")
			t.Logf("start_lsp with an outdated broker took %s", time.Since(start).Round(time.Millisecond))
			if !dmWaitGone(old.PID, 10*time.Second) {
				t.Errorf("outdated broker PID %d is still running", old.PID)
			}
			d := e.onlyDaemon()
			if d.PID == old.PID || d.Protocol != 3 {
				t.Errorf("registry after replacement: PID %d protocol %d; want a new broker with protocol 3 (old PID %d)", d.PID, d.Protocol, old.PID)
			}
			s2.must("open_document", map[string]any{"file_path": e.path("bad.py")})
			if out := coldDiagnostics(s2, e.path("bad.py"), isAssignErr); !isAssignErr(out) {
				t.Errorf("diagnostics through the replacement broker: %s", out)
			}
		})
	}
}

// TestDaemonModeServerSettings checks that the server entry's settings reach
// a daemon-run server: they are handed to the broker in a file
// (--settings-file), and pyright answers by them.
func TestDaemonModeServerSettings(t *testing.T) {
	srv := dmPythonServer(t)
	// Turn off pyright's bad-assignment rule. The undefined name stays an
	// error, so an empty answer cannot pass for the setting working.
	srv.settings = map[string]any{"python": map[string]any{"analysis": map[string]any{
		"diagnosticSeverityOverrides": map[string]any{"reportAssignmentType": "none"},
	}}}
	e := newDMEnv(t, srv, map[string]string{"bad.py": "count: int = \"not a number\"\nprint(undefined_name)\n"})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")
	s.startLsp(e, "python")
	d := e.onlyDaemon()

	settingsFile := filepath.Join(filepath.Dir(d.path), "server-settings.json")
	raw, err := os.ReadFile(settingsFile)
	if err != nil {
		t.Fatalf("no server-settings.json next to daemon.json: %v", err)
	}
	if !strings.Contains(string(raw), "reportAssignmentType") {
		t.Errorf("server-settings.json lacks the configured settings: %s", raw)
	}
	if info, err := os.Stat(settingsFile); err == nil && info.Mode().Perm()&0o077 != 0 {
		t.Errorf("server-settings.json is readable by others: %v", info.Mode().Perm())
	}
	if ps, err := exec.Command("ps", "-o", "args=", "-p", strconv.Itoa(d.PID)).Output(); err == nil {
		if !strings.Contains(string(ps), "--settings-file=") {
			t.Errorf("broker command line lacks --settings-file: %s", ps)
		}
		if strings.Contains(string(ps), "reportAssignmentType") {
			t.Errorf("settings leaked onto the broker command line: %s", ps)
		}
	}

	s.must("open_document", map[string]any{"file_path": e.path("bad.py")})
	out := coldDiagnostics(s, e.path("bad.py"), func(out string) bool { return strings.Contains(out, "undefined_name") })
	if !strings.Contains(out, "undefined_name") {
		t.Fatalf("the undefined name was not reported, so the settings check proves nothing: %s", out)
	}
	if isAssignErr(out) {
		t.Errorf("reportAssignmentType=none from the config did not reach the daemon's pyright: %s", out)
	}
}

// TestDaemonModeCLI drives daemon-status and daemon-stop against a broker
// started by start_lsp, and checks what the connected session sees after its
// broker is stopped.
func TestDaemonModeCLI(t *testing.T) {
	srv := dmPythonServer(t)
	e := newDMEnv(t, srv, dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()

	if out, code := e.cli("daemon-status"); code != 0 || !strings.Contains(out, "No active daemons") {
		t.Errorf("daemon-status with no broker: exit %d: %s", code, out)
	}

	s := e.connect(ctx, "a")
	s.startLsp(e, "python")
	d := e.onlyDaemon()
	out, code := e.cli("daemon-status")
	if code != 0 || !strings.Contains(out, "python") || !strings.Contains(out, e.ws) || !strings.Contains(out, strconv.Itoa(d.PID)) {
		t.Errorf("daemon-status does not list the python broker (PID %d, %s): exit %d: %s", d.PID, e.ws, code, out)
	}
	e.waitForDaemon("broker ready", 60*time.Second, func(ds []dmDaemonInfo) bool { return len(ds) == 1 && ds[0].Ready })
	if out, _ := e.cli("daemon-status"); !strings.Contains(out, "ready") {
		t.Errorf("daemon-status does not show the broker as ready: %s", out)
	}

	out, code = e.cli("daemon-stop", "--root-dir="+e.ws, "--language=python")
	if code != 0 || !strings.Contains(out, "Stopped") {
		t.Errorf("daemon-stop: exit %d: %s", code, out)
	}
	if !dmWaitGone(d.PID, 10*time.Second) {
		t.Fatalf("broker PID %d still running after daemon-stop", d.PID)
	}
	if ds := e.daemons(); len(ds) != 0 {
		t.Errorf("registry not cleaned up after daemon-stop: %+v", ds)
	}
	if out, _ := e.cli("daemon-status"); !strings.Contains(out, "No active daemons") {
		t.Errorf("daemon-status after daemon-stop: %s", out)
	}
	if out, code := e.cli("daemon-stop", "--root-dir="+e.ws, "--language=python"); code == 0 || !strings.Contains(out, "no running daemon") {
		t.Errorf("daemon-stop with nothing running: exit %d: %s", code, out)
	}

	// The session's broker is gone. A tool call must fail promptly (not hang
	// until the request timeout), and start_lsp must bring a broker back.
	callCtx, callCancel := context.WithTimeout(ctx, 60*time.Second)
	start := time.Now()
	r, err := callTool(callCtx, s.session, "go_to_definition", map[string]any{"file_path": e.path("main.py"), "line": 3, "column": 11})
	callCancel()
	took := time.Since(start).Round(time.Millisecond)
	var text string
	if err == nil {
		text, _ = textFromResult(r)
	}
	t.Logf("go_to_definition after the broker was stopped: %s, err=%v, isError=%v: %s", took, err, r != nil && r.IsError, text)
	if took > 10*time.Second {
		t.Errorf("a tool call on a session whose broker was stopped took %s; it should fail fast", took)
	}
	s.startLsp(e, "python")
	d2 := e.onlyDaemon()
	if d2.PID == d.PID {
		t.Fatal("start_lsp after daemon-stop did not start a new broker")
	}
	if out := s.must("go_to_definition", map[string]any{"file_path": e.path("main.py"), "line": 3, "column": 11}); !strings.Contains(out, "lib.py") {
		t.Errorf("go_to_definition after start_lsp brought a new broker: %s", out)
	}

	// --all stops it too.
	out, code = e.cli("daemon-stop", "--all")
	if code != 0 || !strings.Contains(out, "stopped python") {
		t.Errorf("daemon-stop --all: exit %d: %s", code, out)
	}
	if !dmWaitGone(d2.PID, 10*time.Second) {
		t.Errorf("broker PID %d still running after daemon-stop --all", d2.PID)
	}
}

// TestDaemonModeServerFailsToStart configures a language server that exits at
// once. start_lsp must fail, and should say why without waiting out the full
// broker start timeout.
func TestDaemonModeServerFailsToStart(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "aldmsrv")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	script := filepath.Join(dir, "broken-langserver")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho 'broken-langserver: cannot start: missing runtime' >&2\nexit 3\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	e := newDMEnv(t, dmServer{languageID: "python", extensions: []string{"py"}, command: []string{script, "--stdio"}}, dmPythonFiles())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")

	start := time.Now()
	out, isErr := s.call("start_lsp", map[string]any{"root_dir": e.ws, "language_id": "python"})
	took := time.Since(start)
	t.Logf("start_lsp with a server that exits at once: %s, isError=%v: %s", took.Round(time.Millisecond), isErr, out)
	if !isErr {
		t.Fatalf("start_lsp succeeded with a server that cannot start: %s", out)
	}
	if took > 15*time.Second {
		t.Errorf("start_lsp took %s to report a server that exits at once; the broker failed long before", took.Round(time.Second))
	}
	if !strings.Contains(out, "missing runtime") && !strings.Contains(out, "exit") && !strings.Contains(out, "broken-langserver") {
		t.Errorf("start_lsp error does not say why the server failed: %s", out)
	}
	if ds := e.daemons(); len(ds) != 0 {
		t.Errorf("a failed broker left a registry entry: %+v", ds)
	}
}

// --- TypeScript -------------------------------------------------------------

// TestDaemonModeTypeScript covers the other daemon language: definition,
// references and diagnostics after an edit through a typescript-language-server
// broker.
func TestDaemonModeTypeScript(t *testing.T) {
	srv := dmServer{languageID: "typescript", extensions: []string{"ts"}, command: dmTypeScriptServer(t)}
	e := newDMEnv(t, srv, map[string]string{
		"tsconfig.json": `{"compilerOptions": {"strict": true, "target": "es2020", "module": "commonjs"}, "include": ["*.ts"]}` + "\n",
		"lib.ts":        "export function greet(name: string): string {\n  return \"hello \" + name;\n}\n",
		"main.ts":       "import { greet } from \"./lib\";\n\nconst message: string = greet(\"world\");\nconsole.log(message);\n",
		"bad.ts":        "export const count: number = \"not a number\";\n",
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	s := e.connect(ctx, "a")
	s.startLsp(e, "typescript")
	if d := e.onlyDaemon(); d.Protocol != 3 || d.LanguageID != "typescript" {
		t.Errorf("registry: %+v", d)
	}

	// Polled: until tsserver has loaded the project it resolves greet only as
	// far as the import line, in direct mode as well as through a daemon.
	if out, ok := s.poll("go_to_definition", map[string]any{"file_path": e.path("main.ts"), "line": 3, "column": 25}, 60*time.Second,
		func(out string, isErr bool) bool { return !isErr && strings.Contains(out, "lib.ts") }); !ok {
		t.Errorf("definition of greet (main.ts 3:25) is not in lib.ts: %s", out)
	}
	out, ok := s.poll("find_references", map[string]any{"file_path": e.path("lib.ts"), "line": 1, "column": 17}, 90*time.Second,
		func(out string, isErr bool) bool { return !isErr && referencesFrom(out, "main.ts") })
	if !ok {
		t.Errorf("find_references on greet never listed main.ts: %s", out)
	}

	s.must("open_document", map[string]any{"file_path": e.path("bad.ts")})
	out = s.must("get_diagnostics", map[string]any{"file_path": e.path("bad.ts")})
	if !strings.Contains(out, "not assignable") {
		t.Fatalf("type error in bad.ts not reported through the daemon: %s", out)
	}
	e.write("bad.ts", "export const label: string = 42;\n")
	out = s.must("get_diagnostics", map[string]any{"file_path": e.path("bad.ts")})
	if !strings.Contains(out, "not assignable") || !strings.Contains(out, "number") || strings.Contains(out, "not a number") {
		t.Errorf("diagnostics after editing bad.ts are missing or stale: %s", out)
	}
}
