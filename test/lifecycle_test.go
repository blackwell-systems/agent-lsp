//go:build !windows

package main_test

// lifecycle_test.go drives agent-lsp end to end through the language server
// lifecycle: starting on the first file tool call, a server that crashes
// mid-session, restart_lsp_server and start_lsp as recovery paths, files that
// change on disk behind the server, open_document / close_document, and
// whether the language server processes agent-lsp starts are gone after it
// re-roots or exits. Each test runs agent-lsp with gopls (and pyright where
// noted) on a temporary copy of test/fixtures/go, so files can be edited
// freely.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Fixture positions (1-indexed) in test/fixtures/go.
const (
	lcGreetLine   = 12 // main.go: func (p Person) Greet() string {
	lcGreetColumn = 17
	lcGreetBody   = `return fmt.Sprintf("Hello, %s", p.Name)`
	lcGreetDecl   = `func (p Person) Greet() string`
	lcTypeError   = "cannot use 42"
	lcUndefGreet  = "Greet undefined"
)

// lcUtilSource is an extra package added to the fixture copy, so auto-start
// can be asked about a file below the module root.
const lcUtilSource = "package sub\n\n// Util returns one.\nfunc Util() int { return 1 }\n"

// lcGopls returns the gopls path, or skips (fails in CI) when it is missing.
func lcGopls(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("gopls")
	if err != nil {
		skipOrFailInCI(t, "gopls not installed")
	}
	return p
}

// lcFixture copies test/fixtures/go into a fresh temporary directory, adds
// sub/util.go, and returns the copy's path with symlinks resolved (macOS
// temp dirs live behind /var -> /private/var).
func lcFixture(t *testing.T) string {
	t.Helper()
	dst, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	src := filepath.Join(testDir(t), "fixtures", "go")
	err = filepath.Walk(src, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if info.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), b, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dst, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, "sub", "util.go"), []byte(lcUtilSource), 0o644); err != nil {
		t.Fatal(err)
	}
	return dst
}

// lcRewrite replaces old with new in path, failing if old is absent.
func lcRewrite(t *testing.T, path, old, new string) {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), old) {
		t.Fatalf("%s does not contain %q", path, old)
	}
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(string(b), old, new)), 0o644); err != nil {
		t.Fatal(err)
	}
}

var (
	lcGoEnvOnce sync.Once
	lcGoEnv     []string
)

// lcGoEnvVars returns GOCACHE, GOMODCACHE and GOPATH as the test process sees
// them. agent-lsp runs with a temporary HOME; without these gopls would build
// a cold cache under it.
func lcGoEnvVars() []string {
	lcGoEnvOnce.Do(func() {
		out, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE", "GOPATH").Output()
		if err != nil {
			return
		}
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		for i, name := range []string{"GOCACHE", "GOMODCACHE", "GOPATH"} {
			if i < len(lines) && strings.TrimSpace(lines[i]) != "" {
				lcGoEnv = append(lcGoEnv, name+"="+strings.TrimSpace(lines[i]))
			}
		}
	})
	return lcGoEnv
}

// lcAgent is one agent-lsp process under test with its MCP session.
type lcAgent struct {
	t       *testing.T
	ctx     context.Context
	session *mcp.ClientSession
	cmd     *exec.Cmd
	pid     int
	// seen records every descendant process observed while agent-lsp ran
	// (pid -> command line). Descendants are reparented when their parent
	// exits, so leaks are found by checking these PIDs, not by walking the
	// tree again after exit.
	seen   map[int]string
	closed bool
}

type lcOptions struct {
	// args are agent-lsp's command-line arguments.
	args []string
	env  []string
	// terminate is how long session.Close waits after closing stdin before
	// sending SIGTERM (zero: the SDK default).
	terminate time.Duration
}

// lcGoSingle is single-server mode with gopls.
func lcGoSingle(gopls string) lcOptions { return lcOptions{args: []string{"go", gopls}} }

// lcGoConfig is config-file mode with one gopls entry; the file is written to dir.
func lcGoConfig(t *testing.T, gopls string) lcOptions {
	t.Helper()
	cfg := filepath.Join(t.TempDir(), "agent-lsp.json")
	conf, _ := json.Marshal(map[string]any{"servers": []any{map[string]any{
		"language_id": "go", "extensions": []string{"go"}, "command": []string{gopls},
	}}})
	if err := os.WriteFile(cfg, conf, 0o644); err != nil {
		t.Fatal(err)
	}
	return lcOptions{args: []string{"--config", cfg}}
}

// lcStart launches agent-lsp with a temporary HOME and working directory and
// connects an MCP client. Cleanup closes the session and kills any recorded
// descendant still running, so a failing test leaves nothing behind.
func lcStart(t *testing.T, ctx context.Context, opts lcOptions) *lcAgent {
	t.Helper()
	bin := getMultilangBinary(t)
	if bin == "" {
		t.Fatal("could not build agent-lsp")
	}
	// A short HOME under /tmp keeps a daemon socket path valid if anything
	// does start a broker; none of these tests should.
	home, err := os.MkdirTemp("/tmp", "allc")
	if err != nil {
		t.Fatal(err)
	}
	cwd := t.TempDir()
	cmd := exec.Command(bin, opts.args...)
	cmd.Dir = cwd
	cmd.Env = append(os.Environ(), "HOME="+home, "AGENT_LSP_OUTPUT_FORMAT=json")
	cmd.Env = append(cmd.Env, lcGoEnvVars()...)
	cmd.Env = append(cmd.Env, opts.env...)
	transport := &mcp.CommandTransport{Command: cmd, TerminateDuration: opts.terminate}
	session, err := mcp.NewClient(&mcp.Implementation{Name: "lifecycle-test", Version: "1"}, nil).Connect(ctx, transport, nil)
	if err != nil {
		os.RemoveAll(home)
		t.Fatalf("connect to agent-lsp: %v", err)
	}
	a := &lcAgent{t: t, ctx: ctx, session: session, cmd: cmd, pid: cmd.Process.Pid, seen: map[int]string{}}
	t.Cleanup(func() {
		if !a.closed {
			_ = session.Close()
		}
		for pid, command := range a.seen {
			if lcAliveAs(pid, command) {
				t.Logf("cleanup: killing leftover descendant %d (%s)", pid, command)
				_ = syscall.Kill(pid, syscall.SIGKILL)
			}
		}
		stopDaemons(home)
		os.RemoveAll(home)
	})
	return a
}

// call runs a tool and returns all of its text content joined by newlines,
// the first content item alone, and whether it was an error result.
func (a *lcAgent) call(name string, args map[string]any) (all, first string, isErr bool) {
	a.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	r, err := callTool(a.ctx, a.session, name, args)
	if err != nil {
		a.t.Fatalf("%s: %v", name, err)
	}
	var parts []string
	for _, c := range r.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			parts = append(parts, tc.Text)
		}
	}
	if len(parts) > 0 {
		first = parts[0]
	}
	return strings.Join(parts, "\n"), first, r.IsError
}

// mustCall runs a tool, fails the test on an error result, and returns the
// first content item.
func (a *lcAgent) mustCall(name string, args map[string]any) string {
	a.t.Helper()
	all, first, isErr := a.call(name, args)
	if isErr {
		a.t.Fatalf("%s %v: error result: %s", name, args, all)
	}
	return first
}

// close closes the MCP session (stdin EOF, then SIGTERM after the transport's
// terminate duration) and returns how long it took.
func (a *lcAgent) close() time.Duration {
	start := time.Now()
	_ = a.session.Close()
	a.closed = true
	return time.Since(start)
}

// lcProc is one row of the process table.
type lcProc struct {
	pid, ppid int
	stat      string
	command   string
}

// lcProcTable reads the process table with ps, which takes the same flags on
// Linux and macOS.
func lcProcTable(t *testing.T) []lcProc {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,stat=,command=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	var procs []lcProc
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) < 4 {
			continue
		}
		pid, err1 := strconv.Atoi(f[0])
		ppid, err2 := strconv.Atoi(f[1])
		if err1 != nil || err2 != nil {
			continue
		}
		procs = append(procs, lcProc{pid: pid, ppid: ppid, stat: f[2], command: strings.Join(f[3:], " ")})
	}
	return procs
}

// descendants returns the live processes below agent-lsp and records them in
// a.seen. Zombies awaiting their parent's wait are left out.
func (a *lcAgent) descendants() []lcProc {
	a.t.Helper()
	procs := lcProcTable(a.t)
	in := map[int]bool{a.pid: true}
	var out []lcProc
	for changed := true; changed; {
		changed = false
		for _, p := range procs {
			if in[p.ppid] && !in[p.pid] {
				in[p.pid] = true
				changed = true
				if strings.HasPrefix(p.stat, "Z") {
					continue
				}
				out = append(out, p)
				a.seen[p.pid] = p.command
			}
		}
	}
	return out
}

// servers returns agent-lsp's direct children whose command contains name:
// the language server processes it started.
func (a *lcAgent) servers(name string) []lcProc {
	a.t.Helper()
	var out []lcProc
	for _, p := range a.descendants() {
		if p.ppid == a.pid && strings.Contains(p.command, name) {
			out = append(out, p)
		}
	}
	return out
}

// oneServer returns the single language server process agent-lsp runs,
// failing if there is not exactly one.
func (a *lcAgent) oneServer(name string) lcProc {
	a.t.Helper()
	s := a.servers(name)
	if len(s) != 1 {
		a.t.Fatalf("want exactly one %s process under agent-lsp (PID %d), got %d: %v", name, a.pid, len(s), s)
	}
	return s[0]
}

// lcAliveAs reports whether pid is running (not a zombie) with the given
// command line. Comparing the command guards against PID reuse.
func lcAliveAs(pid int, command string) bool {
	out, err := exec.Command("ps", "-o", "stat=,command=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	f := strings.Fields(strings.TrimSpace(string(out)))
	if len(f) < 2 || strings.HasPrefix(f[0], "Z") {
		return false
	}
	return strings.Join(f[1:], " ") == command
}

// lcAlive reports whether pid is running and not a zombie.
func lcAlive(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	if err != nil {
		return false
	}
	stat := strings.TrimSpace(string(out))
	return stat != "" && !strings.HasPrefix(stat, "Z")
}

// lcWaitGone polls until none of procs is running, and returns those that
// still are when timeout passes.
func lcWaitGone(procs map[int]string, timeout time.Duration) map[int]string {
	deadline := time.Now().Add(timeout)
	for {
		left := map[int]string{}
		for pid, command := range procs {
			if lcAliveAs(pid, command) {
				left[pid] = command
			}
		}
		if len(left) == 0 || time.Now().After(deadline) {
			return left
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// lcKill SIGKILLs a language server process agent-lsp started and waits
// until it has exited and been reaped.
func (a *lcAgent) lcKill(p lcProc) {
	a.t.Helper()
	if p.ppid != a.pid {
		a.t.Fatalf("refusing to kill %d: not a child of this test's agent-lsp (%d)", p.pid, a.pid)
	}
	if err := syscall.Kill(p.pid, syscall.SIGKILL); err != nil {
		a.t.Fatalf("kill %d: %v", p.pid, err)
	}
	// Wait on the process state, not the command line: macOS ps can show a
	// live process as "(gopls)", which lcAliveAs reads as gone, so the
	// wait could return before the kill had landed.
	for deadline := time.Now().Add(10 * time.Second); lcAlive(p.pid); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(deadline) {
			a.t.Fatalf("killed %d but it is still running", p.pid)
		}
	}
}

// waitCrashNoticed polls until agent-lsp reports the killed server as gone.
// The process is reaped at once, but agent-lsp marks the client exited only
// when the server's stderr closes too, which a child of the server holding
// it can delay by up to cmd.WaitDelay (2s); TestLifecycleCrashWindow covers
// that window. get_server_capabilities is read-only and never restarts the
// server, so polling it does not disturb the state under test.
func (a *lcAgent) waitCrashNoticed() {
	a.t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, _, isErr := a.call("get_server_capabilities", nil); isErr {
			return
		}
		if time.Now().After(deadline) {
			a.t.Fatal("agent-lsp still reports the killed language server as running after 15s")
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// lcStderrHolder writes a wrapper that starts a background child holding the
// server's stderr open, then execs gopls in its own process. gopls's own
// telemetry child does the same for a variable time; the wrapper makes the
// window between the server's death and agent-lsp noticing it last the full
// cmd.WaitDelay (2s) every time.
func lcStderrHolder(t *testing.T, gopls string) string {
	t.Helper()
	wrapper := filepath.Join(t.TempDir(), "gopls")
	script := "#!/bin/sh\nsleep 60 </dev/null >/dev/null &\nexec '" + gopls + "' \"$@\"\n"
	if err := os.WriteFile(wrapper, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return wrapper
}

// lcDiag is one diagnostic from get_diagnostics' JSON output.
type lcDiag struct {
	Message  string `json:"message"`
	Severity int    `json:"severity"`
}

// diagnostics runs get_diagnostics (for file, or all open documents when
// file is empty) and returns the decoded map from URI to diagnostics plus
// the full text, including the next-step hint.
func (a *lcAgent) diagnostics(file string) (map[string][]lcDiag, string) {
	a.t.Helper()
	args := map[string]any{}
	if file != "" {
		args["file_path"] = file
	}
	all, first, isErr := a.call("get_diagnostics", args)
	if isErr {
		a.t.Fatalf("get_diagnostics %v: %s", args, all)
	}
	m := map[string][]lcDiag{}
	if err := json.Unmarshal([]byte(first), &m); err != nil {
		a.t.Fatalf("get_diagnostics %v: not JSON: %v: %s", args, err, all)
	}
	return m, all
}

// lcMessages returns every diagnostic message in m.
func lcMessages(m map[string][]lcDiag) []string {
	var out []string
	for _, ds := range m {
		for _, d := range ds {
			out = append(out, d.Message)
		}
	}
	sort.Strings(out)
	return out
}

func lcHasMessage(m map[string][]lcDiag, substr string) bool {
	for _, msg := range lcMessages(m) {
		if strings.Contains(msg, substr) {
			return true
		}
	}
	return false
}

// waitDiagnostics polls get_diagnostics for file until ok accepts the result
// or timeout passes. It returns whether ok was satisfied and the last output.
func (a *lcAgent) waitDiagnostics(file string, timeout time.Duration, ok func(map[string][]lcDiag) bool) (bool, string) {
	a.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		m, text := a.diagnostics(file)
		if ok(m) {
			return true, text
		}
		if time.Now().After(deadline) {
			return false, text
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// expectDiagnostic fails unless get_diagnostics for file reports substr
// within timeout.
func (a *lcAgent) expectDiagnostic(file, substr string, timeout time.Duration, why string) bool {
	a.t.Helper()
	ok, text := a.waitDiagnostics(file, timeout, func(m map[string][]lcDiag) bool { return lcHasMessage(m, substr) })
	if !ok {
		a.t.Errorf("%s: get_diagnostics(%s) never reported %q within %s; last output: %s", why, filepath.Base(file), substr, timeout, text)
	}
	return ok
}

// expectClean fails unless get_diagnostics for file reports no diagnostics
// within timeout.
func (a *lcAgent) expectClean(file string, timeout time.Duration, why string) bool {
	a.t.Helper()
	ok, text := a.waitDiagnostics(file, timeout, func(m map[string][]lcDiag) bool { return len(lcMessages(m)) == 0 })
	if !ok {
		a.t.Errorf("%s: get_diagnostics(%s) still reports problems after %s: %s", why, filepath.Base(file), timeout, text)
	}
	return ok
}

// symbolNames decodes list_symbols' JSON output and returns the top-level names.
func (a *lcAgent) symbolNames(file string) []string {
	a.t.Helper()
	out := a.mustCall("list_symbols", map[string]any{"file_path": file})
	var syms []struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal([]byte(out), &syms); err != nil {
		a.t.Fatalf("list_symbols %s: not JSON: %v: %s", file, err, out)
	}
	var names []string
	for _, s := range syms {
		names = append(names, s.Name)
	}
	return names
}

// expectSymbols fails unless list_symbols on file includes every name in want.
func (a *lcAgent) expectSymbols(file string, want ...string) {
	a.t.Helper()
	names := a.symbolNames(file)
	for _, w := range want {
		if !containsName(names, w) {
			a.t.Errorf("list_symbols %s: want %q among %v", filepath.Base(file), w, names)
		}
	}
}

// expectGreetHover fails unless inspect_symbol on main.go's Greet describes it.
func (a *lcAgent) expectGreetHover(ws string) {
	a.t.Helper()
	out := a.mustCall("inspect_symbol", map[string]any{
		"file_path": filepath.Join(ws, "main.go"), "line": lcGreetLine, "column": lcGreetColumn,
	})
	if !strings.Contains(out, "Greet() string") {
		a.t.Errorf("inspect_symbol on Greet: want its signature, got %s", out)
	}
}

// workspaceRoots returns the roots list_workspace_folders reports.
func (a *lcAgent) workspaceRoots() []string {
	a.t.Helper()
	out := a.mustCall("list_workspace_folders", nil)
	var r struct {
		Folders []struct {
			Name string `json:"name"`
		} `json:"workspace_folders"`
	}
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		a.t.Fatalf("list_workspace_folders: not JSON: %v: %s", err, out)
	}
	var roots []string
	for _, f := range r.Folders {
		roots = append(roots, f.Name)
	}
	return roots
}

func (a *lcAgent) expectRoot(want, why string) {
	a.t.Helper()
	roots := a.workspaceRoots()
	if len(roots) != 1 || roots[0] != want {
		a.t.Errorf("%s: workspace root is %v, want [%s]", why, roots, want)
	}
}

// lcModes are the two process layouts that run gopls directly: single-server
// (agent-lsp go gopls) and config-file mode.
func lcModes(t *testing.T, gopls string) map[string]lcOptions {
	return map[string]lcOptions{"single": lcGoSingle(gopls), "config": lcGoConfig(t, gopls)}
}

func lcSortedModes(m map[string]lcOptions) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// TestLifecycleAutoStart calls file tools before any start_lsp. Each of
// list_symbols, inspect_symbol and get_diagnostics must start the server on
// its own, rooted at the module root (the go.mod directory) even when the
// first file is in a subpackage, and later calls in the same module must
// reuse that server.
func TestLifecycleAutoStart(t *testing.T) {
	gopls := lcGopls(t)
	modes := lcModes(t, gopls)
	firstCalls := []struct {
		name string
		call func(a *lcAgent, util string)
	}{
		{"list_symbols", func(a *lcAgent, util string) { a.expectSymbols(util, "Util") }},
		{"inspect_symbol", func(a *lcAgent, util string) {
			out := a.mustCall("inspect_symbol", map[string]any{"file_path": util, "line": 4, "column": 6})
			if !strings.Contains(out, "func Util() int") {
				a.t.Errorf("inspect_symbol on Util: want its signature, got %s", out)
			}
		}},
		{"get_diagnostics", func(a *lcAgent, util string) {
			m, text := a.diagnostics(util)
			if len(lcMessages(m)) != 0 || !strings.Contains(text, "No errors") {
				a.t.Errorf("get_diagnostics on a clean file before start_lsp: %s", text)
			}
		}},
	}
	for _, mode := range lcSortedModes(modes) {
		for _, fc := range firstCalls {
			t.Run(mode+"/"+fc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer cancel()
				ws := lcFixture(t)
				a := lcStart(t, ctx, modes[mode])
				if s := a.servers("gopls"); len(s) != 0 {
					t.Fatalf("gopls is running before any tool call: %v", s)
				}
				fc.call(a, filepath.Join(ws, "sub", "util.go"))
				a.expectRoot(ws, "auto-start from sub/util.go")
				first := a.oneServer("gopls")
				// Another file in the same module reuses the running server.
				a.expectSymbols(filepath.Join(ws, "main.go"), "Person", "main")
				a.expectGreetHover(ws)
				if again := a.oneServer("gopls"); again.pid != first.pid {
					t.Errorf("a second file in the same module started a new gopls (%d, was %d)", again.pid, first.pid)
				}
			})
		}
	}
}

// TestLifecycleCrashRecovery kills the gopls process mid-session and checks
// each way back: restart_lsp_server, a plain start_lsp, and the next file
// tool call. After recovery there must be exactly one live gopls, the
// documents open before the crash must be back, and answers must reflect the
// files on disk, including edits made after the crash.
func TestLifecycleCrashRecovery(t *testing.T) {
	gopls := lcGopls(t)
	modes := lcModes(t, gopls)
	recoveries := []struct {
		name    string
		recover func(a *lcAgent, ws string)
	}{
		{"restart_lsp_server", func(a *lcAgent, ws string) {
			out := a.mustCall("restart_lsp_server", nil)
			if !strings.Contains(out, "Re-opened 2 document(s)") {
				a.t.Errorf("restart_lsp_server after a crash: want both open documents re-opened, got %s", out)
			}
		}},
		{"start_lsp", func(a *lcAgent, ws string) {
			a.mustCall("start_lsp", map[string]any{"root_dir": ws})
		}},
		{"file_tool", func(a *lcAgent, ws string) {
			a.expectSymbols(filepath.Join(ws, "main.go"), "Person", "main")
		}},
	}
	for _, mode := range lcSortedModes(modes) {
		for _, rc := range recoveries {
			t.Run(mode+"/"+rc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
				defer cancel()
				ws := lcFixture(t)
				mainGo, greeterGo := filepath.Join(ws, "main.go"), filepath.Join(ws, "greeter.go")
				a := lcStart(t, ctx, modes[mode])
				a.mustCall("start_lsp", map[string]any{"root_dir": ws})
				a.mustCall("open_document", map[string]any{"file_path": mainGo})
				a.mustCall("open_document", map[string]any{"file_path": greeterGo})
				a.expectClean("", 30*time.Second, "before the crash")

				old := a.oneServer("gopls")
				a.lcKill(old)
				a.waitCrashNoticed()

				rc.recover(a, ws)

				now := a.oneServer("gopls")
				if now.pid == old.pid {
					t.Fatalf("gopls PID unchanged (%d) after recovery", now.pid)
				}
				a.mustCall("get_server_capabilities", nil)
				a.expectGreetHover(ws)
				a.expectSymbols(greeterGo, "Greeter", "NewGreeter")

				// The server must be live and reading current content: a type
				// error written to disk after recovery shows up, then clears.
				lcRewrite(t, mainGo, lcGreetBody, "return 42")
				a.expectDiagnostic(mainGo, lcTypeError, 30*time.Second, "type error written after recovery")
				lcRewrite(t, mainGo, "return 42", lcGreetBody)
				a.expectClean(mainGo, 30*time.Second, "after fixing the type error")

				// Both documents open before the crash are open again.
				m, text := a.diagnostics("")
				if len(m) != 2 {
					t.Errorf("get_diagnostics over open documents after recovery: want main.go and greeter.go, got %s", text)
				}
				if len(a.servers("gopls")) != 1 {
					t.Errorf("more than one gopls after recovery: %v", a.servers("gopls"))
				}
			})
		}
	}
}

// TestLifecycleCrashWindow kills gopls while a child of it holds its stderr
// open, so agent-lsp has not yet marked the client exited, and calls tools
// at once. A query must fail rather than return an empty answer, and
// start_lsp must leave a running server rather than report success with
// none.
func TestLifecycleCrashWindow(t *testing.T) {
	gopls := lcGopls(t)
	wrapper := lcStderrHolder(t, gopls)
	modes := map[string]lcOptions{"single": lcGoSingle(wrapper), "config": lcGoConfig(t, wrapper)}
	for _, mode := range lcSortedModes(modes) {
		t.Run(mode+"/find_symbol", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			ws := lcFixture(t)
			a := lcStart(t, ctx, modes[mode])
			a.mustCall("start_lsp", map[string]any{"root_dir": ws})
			a.expectSymbols(filepath.Join(ws, "main.go"), "Person")
			if out := a.mustCall("find_symbol", map[string]any{"query": "Person"}); !strings.Contains(out, "Person") {
				t.Fatalf("find_symbol before the crash: %s", out)
			}
			a.lcKill(a.oneServer("gopls"))
			all, _, isErr := a.call("find_symbol", map[string]any{"query": "Person"})
			if !isErr {
				t.Errorf("find_symbol right after gopls was killed: want an error result, got a successful answer: %s", all)
			}
		})
		t.Run(mode+"/start_lsp", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			ws := lcFixture(t)
			a := lcStart(t, ctx, modes[mode])
			a.mustCall("start_lsp", map[string]any{"root_dir": ws})
			a.expectSymbols(filepath.Join(ws, "main.go"), "Person")
			a.lcKill(a.oneServer("gopls"))
			out := a.mustCall("start_lsp", map[string]any{"root_dir": ws})
			if s := a.servers("gopls"); len(s) != 1 {
				t.Errorf("start_lsp right after gopls was killed answered %q, but %d gopls processes run under agent-lsp", out, len(s))
			}
		})
	}
}

// TestLifecycleCrashErrorIsClear kills gopls and calls tools that do not
// restart it. Their error must say the language server exited, not suggest
// that start_lsp was never called.
func TestLifecycleCrashErrorIsClear(t *testing.T) {
	gopls := lcGopls(t)
	modes := lcModes(t, gopls)
	for _, mode := range lcSortedModes(modes) {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			ws := lcFixture(t)
			a := lcStart(t, ctx, modes[mode])
			a.mustCall("start_lsp", map[string]any{"root_dir": ws})
			a.expectSymbols(filepath.Join(ws, "main.go"), "Person")
			a.lcKill(a.oneServer("gopls"))
			a.waitCrashNoticed()

			for _, c := range []struct {
				tool string
				args map[string]any
			}{
				{"get_server_capabilities", nil},
				{"find_symbol", map[string]any{"query": "Person"}},
				{"did_change_watched_files", map[string]any{"changes": []any{map[string]any{"uri": "file://" + filepath.Join(ws, "main.go"), "type": 2}}}},
			} {
				all, _, isErr := a.call(c.tool, c.args)
				t.Logf("%s after crash: isError=%v: %s", c.tool, isErr, all)
				if !isErr {
					t.Errorf("%s after gopls was killed: want an error result, got %s", c.tool, all)
					continue
				}
				if !strings.Contains(strings.ToLower(all), "exited") {
					t.Errorf("%s after gopls was killed: the error does not say the server exited: %s", c.tool, all)
				}
			}
		})
	}
}

// TestLifecycleRestartReflectsDisk restarts a healthy server after the file
// changed on disk behind it: the fresh server must see the current content,
// in both directions (error introduced, error fixed).
func TestLifecycleRestartReflectsDisk(t *testing.T) {
	gopls := lcGopls(t)
	modes := lcModes(t, gopls)
	for _, mode := range lcSortedModes(modes) {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			ws := lcFixture(t)
			mainGo := filepath.Join(ws, "main.go")
			a := lcStart(t, ctx, modes[mode])
			a.mustCall("start_lsp", map[string]any{"root_dir": ws})
			a.mustCall("open_document", map[string]any{"file_path": mainGo})
			a.expectClean("", 30*time.Second, "before any edit")
			before := a.oneServer("gopls")

			lcRewrite(t, mainGo, lcGreetBody, "return 42")
			out := a.mustCall("restart_lsp_server", nil)
			if !strings.Contains(out, "Re-opened 1 document(s)") {
				t.Errorf("restart_lsp_server: want the open document re-opened, got %s", out)
			}
			after := a.oneServer("gopls")
			if after.pid == before.pid {
				t.Errorf("restart_lsp_server kept the same gopls process (%d)", after.pid)
			}
			if left := lcWaitGone(map[int]string{before.pid: before.command}, 10*time.Second); len(left) > 0 {
				t.Errorf("the gopls replaced by restart_lsp_server is still running: %v", left)
			}
			a.expectDiagnostic("", lcTypeError, 30*time.Second, "error written before restart")

			lcRewrite(t, mainGo, "return 42", lcGreetBody)
			a.mustCall("restart_lsp_server", nil)
			a.expectClean("", 30*time.Second, "error fixed before restart")
			a.expectGreetHover(ws)

			// get_diagnostics re-reads the file it is asked about, so the checks
			// above cannot tell the restart's replay from that re-read. Here
			// the queried file is greeter.go and the change is in main.go,
			// which is open: only a replay that reads main.go from disk lets
			// the fresh server see it.
			greeterGo := filepath.Join(ws, "greeter.go")
			a.mustCall("open_document", map[string]any{"file_path": greeterGo})
			a.expectClean(greeterGo, 30*time.Second, "greeter.go before the cross-file change")
			lcRewrite(t, mainGo, "Greet()", "Greet2()")
			if out := a.mustCall("restart_lsp_server", nil); !strings.Contains(out, "Re-opened 2 document(s)") {
				t.Errorf("restart_lsp_server: want both open documents re-opened, got %s", out)
			}
			a.expectDiagnostic(greeterGo, lcUndefGreet, 30*time.Second, "Greet renamed on disk in open main.go, then restart")
			lcRewrite(t, mainGo, "Greet2()", "Greet()")
			a.mustCall("restart_lsp_server", nil)
			a.expectClean(greeterGo, 30*time.Second, "rename undone on disk, then restart")
		})
	}
}

// TestLifecycleExternalEdits changes files on disk without telling agent-lsp
// and checks that get_diagnostics sees the change: in the queried file, in a
// file that depends on an unopened file, in a file that depends on an open
// one, with the watcher off and an explicit did_change_watched_files, and
// after edits made through agent-lsp's own apply_edit and rename_symbol.
func TestLifecycleExternalEdits(t *testing.T) {
	gopls := lcGopls(t)
	const settle = 20 * time.Second
	renameOnDisk := func(t *testing.T, ws string) func() {
		mainGo := filepath.Join(ws, "main.go")
		lcRewrite(t, mainGo, "Greet()", "Greet2()")
		return func() { lcRewrite(t, mainGo, "Greet2()", "Greet()") }
	}

	t.Run("same_file", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		ws := lcFixture(t)
		mainGo := filepath.Join(ws, "main.go")
		a := lcStart(t, ctx, lcGoSingle(gopls))
		a.mustCall("start_lsp", map[string]any{"root_dir": ws})
		a.mustCall("open_document", map[string]any{"file_path": mainGo})
		a.expectClean(mainGo, settle, "before the edit")
		lcRewrite(t, mainGo, lcGreetBody, "return 42")
		a.expectDiagnostic(mainGo, lcTypeError, settle, "type error written to the open file on disk")
		lcRewrite(t, mainGo, "return 42", lcGreetBody)
		a.expectClean(mainGo, settle, "type error fixed on disk")
	})

	// greeter.go calls Person.Greet, declared in main.go. main.go is never
	// opened, so gopls reads it from disk once the watcher reports the change.
	t.Run("dependency_not_open", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		ws := lcFixture(t)
		greeterGo := filepath.Join(ws, "greeter.go")
		a := lcStart(t, ctx, lcGoSingle(gopls))
		a.mustCall("start_lsp", map[string]any{"root_dir": ws})
		a.expectClean(greeterGo, settle, "before the edit")
		undo := renameOnDisk(t, ws)
		a.expectDiagnostic(greeterGo, lcUndefGreet, settle, "Greet renamed on disk in unopened main.go")
		undo()
		a.expectClean(greeterGo, settle, "rename undone on disk")
	})

	// The same edit, but main.go was opened earlier (an agent that queried it
	// with any file tool has it open). agent-lsp's open documents mirror the
	// disk, so the change must reach the server for greeter.go to see it.
	t.Run("dependency_open", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		ws := lcFixture(t)
		mainGo, greeterGo := filepath.Join(ws, "main.go"), filepath.Join(ws, "greeter.go")
		a := lcStart(t, ctx, lcGoSingle(gopls))
		a.mustCall("start_lsp", map[string]any{"root_dir": ws})
		a.expectSymbols(mainGo, "Person") // opens main.go, as agents do
		a.expectClean(greeterGo, settle, "before the edit")
		undo := renameOnDisk(t, ws)
		defer undo()
		if !a.expectDiagnostic(greeterGo, lcUndefGreet, settle, "Greet renamed on disk in main.go, which agent-lsp has open") {
			// Diagnose for the report: does an explicit notification help
			// (no: the server keeps the open buffer), and does the server
			// know once agent-lsp re-reads main.go (yes)?
			a.mustCall("did_change_watched_files", map[string]any{"changes": []any{
				map[string]any{"uri": "file://" + mainGo, "type": 2},
			}})
			m, _ := a.diagnostics(greeterGo)
			t.Logf("after an explicit did_change_watched_files for main.go: get_diagnostics(greeter.go) has the error=%v", lcHasMessage(m, lcUndefGreet))
			m, text := a.diagnostics("")
			t.Logf("get_diagnostics over all open documents (re-reads main.go too): has error=%v: %s", lcHasMessage(m, lcUndefGreet), text)
		}
	})

	t.Run("watcher_disabled_explicit_notify", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		ws := lcFixture(t)
		mainGo, greeterGo := filepath.Join(ws, "main.go"), filepath.Join(ws, "greeter.go")
		opts := lcGoSingle(gopls)
		opts.env = []string{"AGENT_LSP_DISABLE_WATCHER=1"}
		a := lcStart(t, ctx, opts)
		a.mustCall("start_lsp", map[string]any{"root_dir": ws})
		a.expectClean(greeterGo, settle, "before the edit")
		notify := func() {
			a.mustCall("did_change_watched_files", map[string]any{"changes": []any{
				map[string]any{"uri": "file://" + mainGo, "type": 2},
			}})
		}
		undo := renameOnDisk(t, ws)
		notify()
		a.expectDiagnostic(greeterGo, lcUndefGreet, settle, "Greet renamed on disk, then did_change_watched_files")
		undo()
		notify()
		a.expectClean(greeterGo, settle, "rename undone, then did_change_watched_files")
	})

	t.Run("apply_edit", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		ws := lcFixture(t)
		mainGo, greeterGo := filepath.Join(ws, "main.go"), filepath.Join(ws, "greeter.go")
		a := lcStart(t, ctx, lcGoSingle(gopls))
		a.mustCall("start_lsp", map[string]any{"root_dir": ws})
		a.mustCall("open_document", map[string]any{"file_path": mainGo})
		a.mustCall("open_document", map[string]any{"file_path": greeterGo})
		a.expectClean("", settle, "before the edit")

		edit := func(old, new string) {
			a.mustCall("apply_edit", map[string]any{"file_path": mainGo, "old_text": old, "new_text": new})
		}
		edit(lcGreetBody, "return 42")
		a.expectDiagnostic(mainGo, lcTypeError, settle, "type error made with apply_edit")
		edit("return 42", lcGreetBody)
		a.expectClean(mainGo, settle, "type error undone with apply_edit")

		// A cross-file break made through apply_edit reaches the dependent file.
		edit(lcGreetDecl, "func (p Person) Greet2() string")
		a.expectDiagnostic(greeterGo, lcUndefGreet, settle, "Greet renamed in main.go with apply_edit")
		edit("func (p Person) Greet2() string", lcGreetDecl)
		a.expectClean(greeterGo, settle, "rename undone with apply_edit")
	})

	t.Run("rename_symbol", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
		defer cancel()
		ws := lcFixture(t)
		mainGo, greeterGo := filepath.Join(ws, "main.go"), filepath.Join(ws, "greeter.go")
		a := lcStart(t, ctx, lcGoSingle(gopls))
		a.mustCall("start_lsp", map[string]any{"root_dir": ws})
		a.mustCall("open_document", map[string]any{"file_path": mainGo})
		a.mustCall("open_document", map[string]any{"file_path": greeterGo})
		a.expectClean("", settle, "before the rename")

		out := a.mustCall("rename_symbol", map[string]any{
			"file_path": mainGo, "line": lcGreetLine, "column": lcGreetColumn, "new_name": "Salute",
		})
		if !strings.Contains(out, "Renamed to") {
			t.Fatalf("rename_symbol: %s", out)
		}
		for _, f := range []string{mainGo, greeterGo} {
			b, _ := os.ReadFile(f)
			if !strings.Contains(string(b), "Salute()") || strings.Contains(string(b), "Greet()") {
				t.Errorf("%s after rename_symbol Greet -> Salute:\n%s", filepath.Base(f), b)
			}
		}
		a.expectClean("", settle, "after rename_symbol")
		a.expectClean(greeterGo, settle, "greeter.go after rename_symbol")
		hover := a.mustCall("inspect_symbol", map[string]any{"file_path": mainGo, "line": lcGreetLine, "column": lcGreetColumn})
		if !strings.Contains(hover, "Salute() string") {
			t.Errorf("inspect_symbol at the renamed method: want Salute's signature, got %s", hover)
		}
	})
}

// TestLifecycleOpenCloseDocument round-trips open_document and
// close_document and checks what get_diagnostics over open documents covers.
func TestLifecycleOpenCloseDocument(t *testing.T) {
	gopls := lcGopls(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ws := lcFixture(t)
	mainGo, greeterGo := filepath.Join(ws, "main.go"), filepath.Join(ws, "greeter.go")
	mainURI := "file://" + mainGo
	a := lcStart(t, ctx, lcGoSingle(gopls))
	a.mustCall("start_lsp", map[string]any{"root_dir": ws})

	if m, text := a.diagnostics(""); len(m) != 0 || !strings.Contains(text, "No documents are open") {
		t.Errorf("get_diagnostics with nothing open: want the no-documents hint, got %s", text)
	}

	if out := a.mustCall("open_document", map[string]any{"file_path": mainGo}); !strings.Contains(out, "Document opened") {
		t.Errorf("open_document: %s", out)
	}
	a.mustCall("open_document", map[string]any{"file_path": mainGo}) // twice is harmless
	a.mustCall("open_document", map[string]any{"file_path": greeterGo})
	m, text := a.diagnostics("")
	if _, ok := m[mainURI]; !ok || len(m) != 2 {
		t.Errorf("get_diagnostics over open documents: want main.go and greeter.go, got %s", text)
	}

	if out := a.mustCall("close_document", map[string]any{"file_path": mainGo}); !strings.Contains(out, "Document closed") {
		t.Errorf("close_document: %s", out)
	}
	m, text = a.diagnostics("")
	if _, ok := m[mainURI]; ok || len(m) != 1 {
		t.Errorf("get_diagnostics after closing main.go: want greeter.go only, got %s", text)
	}
	a.mustCall("close_document", map[string]any{"file_path": greeterGo})
	if m, text := a.diagnostics(""); len(m) != 0 || !strings.Contains(text, "No documents are open") {
		t.Errorf("get_diagnostics after closing everything: want the no-documents hint, got %s", text)
	}
	// Closing a document that is not open is not an error.
	if all, _, isErr := a.call("close_document", map[string]any{"file_path": mainGo}); isErr {
		t.Errorf("close_document on a document that is not open: %s", all)
	}

	// A closed document is read fresh from disk when queried again.
	lcRewrite(t, mainGo, lcGreetBody, "return 42")
	a.expectDiagnostic(mainGo, lcTypeError, 20*time.Second, "closed main.go edited on disk")
	lcRewrite(t, mainGo, "return 42", lcGreetBody)
	a.expectClean(mainGo, 20*time.Second, "closed main.go fixed on disk")

	// Bad paths are refused with an error result.
	outside := filepath.Join(lcFixture(t), "main.go")
	if all, _, isErr := a.call("open_document", map[string]any{"file_path": outside}); !isErr {
		t.Errorf("open_document outside the workspace root: want an error, got %s", all)
	}
	if all, _, isErr := a.call("open_document", map[string]any{"file_path": filepath.Join(ws, "missing.go")}); !isErr {
		t.Errorf("open_document on a missing file: want an error, got %s", all)
	}
	if len(a.servers("gopls")) != 1 {
		t.Errorf("want one gopls after the round trips, got %v", a.servers("gopls"))
	}
}

// TestLifecycleSingleServerReroot calls start_lsp with a different root in
// single-server mode (agent-lsp go gopls). The server must move to the new
// root, as it does in config mode, without leaving the old process behind.
func TestLifecycleSingleServerReroot(t *testing.T) {
	gopls := lcGopls(t)
	cases := []struct {
		name   string
		reroot func(a *lcAgent, ws2 string)
	}{
		{"start_lsp", func(a *lcAgent, ws2 string) {
			a.mustCall("start_lsp", map[string]any{"root_dir": ws2})
		}},
		{"start_lsp_language_id", func(a *lcAgent, ws2 string) {
			a.mustCall("start_lsp", map[string]any{"root_dir": ws2, "language_id": "go"})
		}},
		{"restart_lsp_server_root_dir", func(a *lcAgent, ws2 string) {
			a.mustCall("restart_lsp_server", map[string]any{"root_dir": ws2})
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			ws1, ws2 := lcFixture(t), lcFixture(t)
			a := lcStart(t, ctx, lcGoSingle(gopls))
			a.mustCall("start_lsp", map[string]any{"root_dir": ws1})
			a.expectSymbols(filepath.Join(ws1, "main.go"), "Person")
			old := a.oneServer("gopls")

			c.reroot(a, ws2)

			a.expectRoot(ws2, c.name+" with a new root")
			if all, _, isErr := a.call("list_symbols", map[string]any{"file_path": filepath.Join(ws2, "main.go")}); isErr {
				t.Errorf("list_symbols in the new root after %s: %s", c.name, all)
			}
			if s := a.servers("gopls"); len(s) != 1 {
				t.Errorf("want one gopls after re-rooting, got %v", s)
			}
			// Only meaningful once the server did move: until then the old
			// process is legitimately the current one.
			if roots := a.workspaceRoots(); len(roots) == 1 && roots[0] == ws2 {
				if left := lcWaitGone(map[int]string{old.pid: old.command}, 10*time.Second); len(left) > 0 {
					t.Errorf("the gopls for the old root is still running after re-rooting: %v", left)
				}
			}
		})
	}
}

// TestLifecycleFileOutsideRoot asks a running server about a file in another
// module. agent-lsp does not re-root on its own (start_lsp is the documented
// way to switch projects): the call must fail with an error naming the
// current root, start nothing, and leave the running server answering.
func TestLifecycleFileOutsideRoot(t *testing.T) {
	gopls := lcGopls(t)
	modes := lcModes(t, gopls)
	for _, mode := range lcSortedModes(modes) {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			ws1, ws2 := lcFixture(t), lcFixture(t)
			a := lcStart(t, ctx, modes[mode])
			a.mustCall("start_lsp", map[string]any{"root_dir": ws1})
			a.expectSymbols(filepath.Join(ws1, "main.go"), "Person")
			before := a.oneServer("gopls")

			all, _, isErr := a.call("list_symbols", map[string]any{"file_path": filepath.Join(ws2, "main.go")})
			if !isErr || !strings.Contains(all, "outside workspace root") || !strings.Contains(all, ws1) {
				t.Errorf("list_symbols on a file in another module: want an error naming the current root, got isError=%v: %s", isErr, all)
			}
			if after := a.oneServer("gopls"); after.pid != before.pid {
				t.Errorf("a file outside the root replaced gopls (%d -> %d)", before.pid, after.pid)
			}
			a.expectRoot(ws1, "after a call outside the root")
			a.expectGreetHover(ws1)
		})
	}
}

// TestLifecycleStartLspBadRoot calls start_lsp with a root that does not
// exist. The call must fail, and the session must still answer for the
// previous root afterwards (directly, or by starting again on the next file
// tool call).
func TestLifecycleStartLspBadRoot(t *testing.T) {
	gopls := lcGopls(t)
	modes := lcModes(t, gopls)
	for _, mode := range lcSortedModes(modes) {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			ws := lcFixture(t)
			a := lcStart(t, ctx, modes[mode])
			a.mustCall("start_lsp", map[string]any{"root_dir": ws})
			a.expectSymbols(filepath.Join(ws, "main.go"), "Person")

			missing := filepath.Join(ws, "does-not-exist")
			if all, _, isErr := a.call("start_lsp", map[string]any{"root_dir": missing}); !isErr {
				t.Errorf("start_lsp with a missing root_dir: want an error result, got %s", all)
			}
			a.expectSymbols(filepath.Join(ws, "main.go"), "Person", "main")
			a.expectGreetHover(ws)
			if s := a.servers("gopls"); len(s) != 1 {
				t.Errorf("want one gopls after the failed start_lsp, got %v", s)
			}
		})
	}
}

// TestLifecycleProcessHygiene checks that agent-lsp leaves no language server
// processes behind: after re-rooting many times (each start_lsp path and
// restart_lsp_server, in config mode, where start_lsp re-roots), and after
// agent-lsp exits on stdin EOF or SIGTERM. Only descendants of the agent-lsp
// started here are considered. The re-root case is the discriminating one:
// gopls and pyright also exit on their own when their stdin closes, so the
// exit cases guard against a regression rather than prove the cleanup.
func TestLifecycleProcessHygiene(t *testing.T) {
	gopls := lcGopls(t)

	t.Run("reroot_config", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		roots := []string{lcFixture(t), lcFixture(t), lcFixture(t)}
		a := lcStart(t, ctx, lcGoConfig(t, gopls))
		var prev []lcProc
		step := func(what string, do func()) {
			t.Helper()
			do()
			cur := a.oneServer("gopls")
			old := map[int]string{}
			for _, p := range prev {
				if p.pid != cur.pid {
					old[p.pid] = p.command
				}
			}
			if left := lcWaitGone(old, 10*time.Second); len(left) > 0 {
				t.Errorf("after %s, replaced gopls processes are still running: %v", what, left)
			}
			prev = append(prev, cur)
		}
		for i, r := range append(roots, roots[0]) {
			r := r
			step(fmt.Sprintf("start_lsp #%d", i+1), func() { a.mustCall("start_lsp", map[string]any{"root_dir": r}) })
		}
		for i := 0; i < 2; i++ {
			step("start_lsp language_id=go", func() {
				a.mustCall("start_lsp", map[string]any{"root_dir": roots[1], "language_id": "go"})
			})
		}
		for i := 0; i < 2; i++ {
			step("restart_lsp_server", func() { a.mustCall("restart_lsp_server", nil) })
		}
		// Everything ever started below agent-lsp, other than the current
		// server and its helpers, is gone.
		cur := a.oneServer("gopls")
		live := map[int]bool{}
		for _, p := range a.descendants() {
			live[p.pid] = true
		}
		stale := map[int]string{}
		for pid, command := range a.seen {
			if !live[pid] {
				stale[pid] = command
			}
		}
		if left := lcWaitGone(stale, 10*time.Second); len(left) > 0 {
			t.Errorf("processes from earlier roots survive (current gopls %d): %v", cur.pid, left)
		}
	})

	type server struct {
		name  string
		match string
		opts  func(t *testing.T) (lcOptions, string)
	}
	servers := []server{
		{"gopls_single", "gopls", func(t *testing.T) (lcOptions, string) { return lcGoSingle(gopls), lcFixture(t) }},
		{"gopls_config", "gopls", func(t *testing.T) (lcOptions, string) { return lcGoConfig(t, gopls), lcFixture(t) }},
		{"pyright_single", "pyright", func(t *testing.T) (lcOptions, string) {
			pyright, err := exec.LookPath("pyright-langserver")
			if err != nil {
				skipOrFailInCI(t, "pyright-langserver not installed")
			}
			ws, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(ws, "app.py"), []byte("def greet(name: str) -> str:\n    return 'hi ' + name\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			// Single-server mode, and start_lsp without language_id: runs
			// pyright directly, never through a daemon broker.
			return lcOptions{args: []string{"python", pyright, "--stdio"}}, ws
		}},
	}
	exits := []struct {
		name string
		exit func(t *testing.T, a *lcAgent)
	}{
		{"stdin_eof", func(t *testing.T, a *lcAgent) {
			// terminate is set long (60s), so an exit within agent-lsp's own
			// shutdown budget (5s graceful timeout) proves EOF alone did it.
			took := a.close()
			t.Logf("agent-lsp exited %s after stdin closed", took.Round(time.Millisecond))
			if took > 10*time.Second {
				t.Errorf("agent-lsp took %s to exit after stdin closed", took.Round(time.Millisecond))
			}
		}},
		{"sigterm", func(t *testing.T, a *lcAgent) {
			if err := syscall.Kill(a.pid, syscall.SIGTERM); err != nil {
				t.Fatal(err)
			}
			deadline := time.Now().Add(20 * time.Second)
			for lcAlive(a.pid) && time.Now().Before(deadline) {
				time.Sleep(100 * time.Millisecond)
			}
			if lcAlive(a.pid) {
				t.Errorf("agent-lsp still running 20s after SIGTERM")
			}
		}},
	}
	for _, s := range servers {
		for _, e := range exits {
			t.Run(s.name+"/"+e.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
				defer cancel()
				opts, ws := s.opts(t)
				opts.terminate = 60 * time.Second
				a := lcStart(t, ctx, opts)
				a.mustCall("start_lsp", map[string]any{"root_dir": ws})
				entries, _ := os.ReadDir(ws)
				for _, ent := range entries {
					if !ent.IsDir() && (strings.HasSuffix(ent.Name(), ".go") || strings.HasSuffix(ent.Name(), ".py")) {
						a.mustCall("open_document", map[string]any{"file_path": filepath.Join(ws, ent.Name())})
					}
				}
				a.diagnostics("")
				srv := a.oneServer(s.match)
				a.descendants()
				t.Logf("descendants of agent-lsp %d before exit (server %d): %v", a.pid, srv.pid, a.seen)

				e.exit(t, a)

				start := time.Now()
				if left := lcWaitGone(a.seen, 15*time.Second); len(left) > 0 {
					t.Errorf("after agent-lsp exited (%s), its descendants are still running: %v", e.name, left)
				}
				t.Logf("descendants gone %s after agent-lsp exited", time.Since(start).Round(time.Millisecond))
			})
		}
	}
}
