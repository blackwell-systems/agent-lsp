//go:build !windows

package main_test

// End-to-end tests for multi-server mode: one agent-lsp process routing to
// several language servers, configured with --config or --merge-config.
//
// The language tests in multi_lang_test.go start one server per agent-lsp
// process, so they never exercise routing between servers, workspace-wide
// fan-out, or the lifecycle of several servers sharing one process. These
// tests run Go (gopls), Python (pyright-langserver), TypeScript and
// JavaScript (typescript-language-server, two entries sharing one binary, as
// auto-detection configures them) behind one agent-lsp.
//
// agent-lsp heals a dead server on the next per-file call (auto-init), so a
// tool answering after a lifecycle step does not prove the server survived
// it. The lifecycle tests therefore check process identity (child and broker
// PIDs) and get_server_capabilities, which lists only initialized servers,
// before any per-file call.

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
	"syscall"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// msLang describes one language of the multi-server fixture.
type msLang struct {
	id      string // language_id in the config
	defFile string // file defining symbol
	useFile string // file calling symbol from another file
	badFile string // file with a type error
	symbol  string // unique workspace-wide symbol name defined in defFile
	// badMsg are substrings, any of which identifies badFile's type error.
	badMsg []string
}

// msFixture is a temporary workspace with files in four languages.
type msFixture struct {
	root  string
	langs []msLang
}

func (f msFixture) path(rel string) string { return filepath.Join(f.root, rel) }

func (f msFixture) lang(id string) msLang {
	for _, l := range f.langs {
		if l.id == id {
			return l
		}
	}
	panic("no fixture language " + id)
}

var msFixtureFiles = map[string]string{
	// go.mod also marks the workspace root that auto-init infers for every
	// file in it, whatever its language.
	"go.mod":   "module example.com/msfix\n\ngo 1.21\n",
	"geo.go":   "package msfix\n\n// GoArea returns the area of a rectangle.\nfunc GoArea(w, h int) int {\n\treturn w * h\n}\n",
	"gouse.go": "package msfix\n\n// GoTotal sums two areas.\nfunc GoTotal() int {\n\treturn GoArea(2, 3) + GoArea(4, 5)\n}\n",
	// The Go type error lives in its own package so it leaves msfix clean.
	"gobad/gobad.go": "package gobad\n\n// BadGo has the wrong type.\nvar BadGo int = \"not a number\"\n",

	"pygeo.py": "def py_perimeter(w: int, h: int) -> int:\n    return 2 * (w + h)\n",
	"pyuse.py": "from pygeo import py_perimeter\n\nPY_RESULT = py_perimeter(1, 2)\n",
	"pybad.py": "count: int = \"not a number\"\n",

	"tsgeo.ts": "export function tsVolume(a: number): number {\n  return a * a * a;\n}\n",
	"tsuse.ts": "import { tsVolume } from \"./tsgeo\";\n\nexport const tsResult = tsVolume(3);\n",
	"tsbad.ts": "export const tsBad: number = \"not a number\";\n",

	"jsgeo.js": "export function jsGreet(name) {\n  return \"hi \" + name;\n}\n",
	"jsuse.js": "import { jsGreet } from \"./jsgeo.js\";\n\nexport const jsResult = jsGreet(\"x\");\n",
	"jsbad.js": "// @ts-check\n/** @type {number} */\nexport const jsBad = \"not a number\";\n",
}

// newMSFixture writes the four-language workspace into a fresh directory.
// The path has symlinks resolved so that roots agent-lsp infers from file
// paths compare equal to the root the test passes (macOS temp dirs live
// under the /var -> /private/var symlink).
func newMSFixture(t *testing.T) msFixture {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for rel, content := range msFixtureFiles {
		p := filepath.Join(root, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	notAssignable := []string{"not assignable", "is incompatible"}
	return msFixture{root: root, langs: []msLang{
		{id: "go", defFile: "geo.go", useFile: "gouse.go", badFile: "gobad/gobad.go", symbol: "GoArea", badMsg: []string{"cannot use"}},
		{id: "javascript", defFile: "jsgeo.js", useFile: "jsuse.js", badFile: "jsbad.js", symbol: "jsGreet", badMsg: notAssignable},
		{id: "python", defFile: "pygeo.py", useFile: "pyuse.py", badFile: "pybad.py", symbol: "py_perimeter", badMsg: notAssignable},
		{id: "typescript", defFile: "tsgeo.ts", useFile: "tsuse.ts", badFile: "tsbad.ts", symbol: "tsVolume", badMsg: notAssignable},
	}}
}

// msServers holds the resolved paths of the three language server binaries.
type msServers struct {
	gopls, pyright, tsls string
}

// msRequireServers finds gopls, pyright-langserver and
// typescript-language-server, skipping (failing in CI) when one is missing.
func msRequireServers(t *testing.T) msServers {
	t.Helper()
	var s msServers
	for _, b := range []struct {
		name string
		dst  *string
	}{{"gopls", &s.gopls}, {"pyright-langserver", &s.pyright}, {"typescript-language-server", &s.tsls}} {
		p, err := exec.LookPath(b.name)
		if err != nil {
			skipOrFailInCI(t, "%s not installed", b.name)
			return s
		}
		*b.dst = p
	}
	return s
}

// msConfigEntries returns the server entries auto-detection would produce
// for these four languages, in its (alphabetical) order: TypeScript and
// JavaScript are two entries that share one binary.
func msConfigEntries(s msServers) []map[string]any {
	return []map[string]any{
		{"language_id": "go", "extensions": []string{"go"}, "command": []string{s.gopls}},
		{"language_id": "javascript", "extensions": []string{"js", "jsx", "mjs", "cjs"}, "command": []string{s.tsls, "--stdio"}},
		{"language_id": "python", "extensions": []string{"py", "pyw"}, "command": []string{s.pyright, "--stdio"}},
		{"language_id": "typescript", "extensions": []string{"ts", "tsx"}, "command": []string{s.tsls, "--stdio"}},
	}
}

// msWriteConfig writes {"servers": entries} to a file outside any workspace.
func msWriteConfig(t *testing.T, entries []map[string]any) string {
	t.Helper()
	data, err := json.Marshal(map[string]any{"servers": entries})
	if err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(t.TempDir(), "agent-lsp.json")
	if err := os.WriteFile(p, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// msHarness is one running agent-lsp process and its MCP session.
type msHarness struct {
	t       *testing.T
	ctx     context.Context
	session *mcp.ClientSession
	cmd     *exec.Cmd
	home    string
}

// sub returns a copy of h that reports to t, for use in a subtest.
func (h *msHarness) sub(t *testing.T) *msHarness {
	c := *h
	c.t = t
	return &c
}

// msGoEnv carries the Go toolchain's cache locations into agent-lsp's
// environment, so gopls does not start with cold caches under the
// temporary HOME.
func msGoEnv() []string {
	out, err := exec.Command("go", "env", "GOCACHE", "GOMODCACHE", "GOPATH").Output()
	if err != nil {
		return nil
	}
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) != 3 {
		return nil
	}
	return []string{"GOCACHE=" + lines[0], "GOMODCACHE=" + lines[1], "GOPATH=" + lines[2]}
}

// msStartAgent starts agent-lsp with args (e.g. --config file) under a short
// temporary HOME and working directory, with JSON tool output. Cleanup ends
// the session, stops any daemon broker started under HOME, and removes HOME.
func msStartAgent(t *testing.T, timeout time.Duration, extraEnv []string, args ...string) *msHarness {
	t.Helper()
	bin := getMultilangBinary(t)
	if bin == "" {
		t.Fatal("could not build agent-lsp")
	}
	// A short HOME keeps daemon unix socket paths under the ~104 byte limit,
	// and keeps any daemon this test starts apart from real ones.
	home, err := os.MkdirTemp("/tmp", "alms")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	cmd := exec.Command(bin, args...)
	cmd.Dir = home
	cmd.Env = append(os.Environ(), "HOME="+home, "AGENT_LSP_OUTPUT_FORMAT=json")
	cmd.Env = append(cmd.Env, msGoEnv()...)
	cmd.Env = append(cmd.Env, extraEnv...)
	session, err := mcp.NewClient(&mcp.Implementation{Name: "multi-server-test", Version: "1"}, nil).
		Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		cancel()
		os.RemoveAll(home)
		t.Fatalf("connect: %v", err)
	}
	h := &msHarness{t: t, ctx: ctx, session: session, cmd: cmd, home: home}
	t.Cleanup(func() {
		// Everything this test started descends from agent-lsp or from a
		// broker registered under HOME (brokers detach from agent-lsp).
		roots := []int{cmd.Process.Pid}
		for _, d := range h.daemons() {
			roots = append(roots, d.PID)
		}
		tree := msDescendants(t, roots)
		_ = session.Close()
		cancel()
		msStopDaemons(home)
		msExpectGone(t, 15*time.Second, "processes started by the test, after cleanup", tree)
		os.RemoveAll(home)
	})
	return h
}

// msDescendants returns the PIDs of roots and all their descendants.
func msDescendants(t *testing.T, roots []int) []int {
	t.Helper()
	procs := msProcesses(t)
	in := map[int]bool{}
	for _, r := range roots {
		in[r] = true
	}
	for changed := true; changed; {
		changed = false
		for _, p := range procs {
			if in[p.ppid] && !in[p.pid] {
				in[p.pid] = true
				changed = true
			}
		}
	}
	var out []int
	for pid := range in {
		out = append(out, pid)
	}
	sort.Ints(out)
	return out
}

// callItems runs a tool and returns the text of each content item, and
// whether the result was an error. A transport failure fails the test.
func (h *msHarness) callItems(name string, args map[string]any) ([]string, bool) {
	h.t.Helper()
	res, err := callTool(h.ctx, h.session, name, args)
	if err != nil {
		h.t.Fatalf("%s %v: %v", name, args, err)
	}
	var items []string
	for _, c := range res.Content {
		if tc, ok := c.(*mcp.TextContent); ok {
			items = append(items, tc.Text)
		}
	}
	return items, res.IsError
}

// call is callItems with the items joined by newlines.
func (h *msHarness) call(name string, args map[string]any) (string, bool) {
	h.t.Helper()
	items, isErr := h.callItems(name, args)
	return strings.Join(items, "\n"), isErr
}

// mustCall is call that fails the test on an error result.
func (h *msHarness) mustCall(name string, args map[string]any) string {
	h.t.Helper()
	out, isErr := h.call(name, args)
	if isErr {
		h.t.Fatalf("%s %v returned an error: %s", name, args, out)
	}
	return out
}

// poll calls name with args until ok accepts the output or timeout passes,
// and returns the last output and whether ok accepted it. Servers index
// asynchronously, so a first answer can be empty without anything being
// wrong; a routing bug does not become right by waiting.
func (h *msHarness) poll(timeout time.Duration, name string, args map[string]any, ok func(out string, isErr bool) bool) (string, bool) {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		out, isErr := h.call(name, args)
		if ok(out, isErr) {
			return out, true
		}
		if time.Now().After(deadline) || h.ctx.Err() != nil {
			return out, false
		}
		time.Sleep(500 * time.Millisecond)
	}
}

// msContainsAny reports whether s contains any of subs.
func msContainsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}

// msPos returns the 1-based line and column of the first (or, with last,
// the last) occurrence of needle in file.
func msPos(t *testing.T, file, needle string, last bool) (int, int) {
	t.Helper()
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	i := strings.Index(string(data), needle)
	if last {
		i = strings.LastIndex(string(data), needle)
	}
	if i < 0 {
		t.Fatalf("%q not in %s", needle, file)
	}
	before := string(data[:i])
	return strings.Count(before, "\n") + 1, i - (strings.LastIndex(before, "\n") + 1) + 1
}

// ---- processes ----

// msProc is one process from ps.
type msProc struct {
	pid, ppid int
	stat, cmd string
}

func msProcesses(t *testing.T) []msProc {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,stat=,command=").Output()
	if err != nil {
		t.Fatalf("ps: %v", err)
	}
	var procs []msProc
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
		procs = append(procs, msProc{pid: pid, ppid: ppid, stat: f[2], cmd: strings.Join(f[3:], " ")})
	}
	return procs
}

// msServerKind names what a command line runs, or "" for anything else.
func msServerKind(cmd string) string {
	switch {
	case strings.Contains(cmd, "daemon-broker"):
		return "broker"
	case strings.Contains(cmd, "typescript-language-server"):
		return "tsls"
	case strings.Contains(cmd, "pyright"):
		return "pyright"
	case strings.Contains(cmd, "gopls"):
		return "gopls"
	}
	return ""
}

// msChildren returns the PIDs of parent's live (non-zombie) child processes
// that run a language server or broker, by kind.
func msChildren(t *testing.T, parent int) map[string][]int {
	t.Helper()
	kids := map[string][]int{}
	for _, p := range msProcesses(t) {
		if p.ppid != parent || strings.HasPrefix(p.stat, "Z") {
			continue
		}
		if k := msServerKind(p.cmd); k != "" {
			kids[k] = append(kids[k], p.pid)
		}
	}
	for _, pids := range kids {
		sort.Ints(pids)
	}
	return kids
}

// msCounts turns a kind -> PIDs map into kind -> count.
func msCounts(kids map[string][]int) map[string]int {
	c := map[string]int{}
	for k, pids := range kids {
		c[k] = len(pids)
	}
	return c
}

// expectChildren waits up to timeout for agent-lsp's language server and
// broker children to number exactly want by kind, and returns their PIDs.
// Shut-down servers take a moment to exit, so a surplus is only a leak once
// it persists.
func (h *msHarness) expectChildren(timeout time.Duration, want map[string]int) map[string][]int {
	h.t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		kids := msChildren(h.t, h.cmd.Process.Pid)
		if fmt.Sprint(msCounts(kids)) == fmt.Sprint(want) {
			return kids
		}
		if time.Now().After(deadline) {
			h.t.Errorf("agent-lsp's language server children: got %v, want %v", kids, want)
			return kids
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// msAllPIDs flattens a kind -> PIDs map.
func msAllPIDs(kids map[string][]int) []int {
	var all []int
	for _, pids := range kids {
		all = append(all, pids...)
	}
	sort.Ints(all)
	return all
}

// msAlive reports whether pid is a live (non-zombie) process.
func msAlive(t *testing.T, pid int) bool {
	for _, p := range msProcesses(t) {
		if p.pid == pid {
			return !strings.HasPrefix(p.stat, "Z")
		}
	}
	return false
}

// msExpectGone waits up to timeout for every pid to exit, and reports the
// ones still running.
func msExpectGone(t *testing.T, timeout time.Duration, what string, pids []int) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		var alive []int
		for _, pid := range pids {
			if msAlive(t, pid) {
				alive = append(alive, pid)
			}
		}
		if len(alive) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("%s: processes still running after %s: %v", what, timeout, alive)
			return
		}
		time.Sleep(250 * time.Millisecond)
	}
}

// msDaemon is one broker's registry entry.
type msDaemon struct {
	RootDir    string `json:"root_dir"`
	LanguageID string `json:"language_id"`
	PID        int    `json:"pid"`
}

// daemons returns the brokers registered under HOME, keyed by
// language_id + "@" + root_dir.
func (h *msHarness) daemons() map[string]msDaemon {
	out := map[string]msDaemon{}
	files, _ := filepath.Glob(filepath.Join(h.home, ".cache", "agent-lsp", "daemons", "*", "daemon.json"))
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var d msDaemon
		if json.Unmarshal(data, &d) == nil {
			out[d.LanguageID+"@"+d.RootDir] = d
		}
	}
	return out
}

// msStopDaemons stops every daemon broker registered under home and waits
// for each to exit, killing one that is still running after a few seconds.
func msStopDaemons(home string) {
	files, _ := filepath.Glob(filepath.Join(home, ".cache", "agent-lsp", "daemons", "*", "daemon.json"))
	var pids []int
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		var d msDaemon
		if json.Unmarshal(data, &d) == nil && d.PID > 0 {
			if syscall.Kill(d.PID, syscall.SIGTERM) == nil {
				pids = append(pids, d.PID)
			}
		}
	}
	for _, pid := range pids {
		deadline := time.Now().Add(5 * time.Second)
		for syscall.Kill(pid, 0) == nil && time.Now().Before(deadline) {
			time.Sleep(100 * time.Millisecond)
		}
		if syscall.Kill(pid, 0) == nil {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// ---- tool checks ----

// capabilityServers returns the server names get_server_capabilities reports:
// the all_servers entries, or the one top-level server.
func (h *msHarness) capabilityServers() []string {
	h.t.Helper()
	items, isErr := h.callItems("get_server_capabilities", map[string]any{})
	if isErr || len(items) == 0 {
		h.t.Errorf("get_server_capabilities failed: %v", items)
		return nil
	}
	for _, extra := range items[1:] {
		if strings.Contains(extra, "not initialized") {
			h.t.Errorf("get_server_capabilities: %s", extra)
		}
	}
	var caps struct {
		ServerName string `json:"server_name"`
		AllServers []struct {
			ServerName string `json:"server_name"`
		} `json:"all_servers"`
	}
	if err := json.Unmarshal([]byte(items[0]), &caps); err != nil {
		h.t.Errorf("get_server_capabilities: not JSON: %v: %.400s", err, items[0])
		return nil
	}
	if len(caps.AllServers) == 0 {
		return []string{caps.ServerName}
	}
	var names []string
	for _, s := range caps.AllServers {
		names = append(names, s.ServerName)
	}
	sort.Strings(names)
	return names
}

// expectCapabilityServers checks get_server_capabilities reports want
// initialized servers.
func (h *msHarness) expectCapabilityServers(want int) {
	h.t.Helper()
	names := h.capabilityServers()
	h.t.Logf("get_server_capabilities servers: %q", names)
	if len(names) != want {
		h.t.Errorf("get_server_capabilities reports %d initialized servers %v, want %d", len(names), names, want)
	}
}

// checkDefinition checks go_to_definition from the use file resolves into
// the defining file (in the fixture's root, not another one).
func (h *msHarness) checkDefinition(f msFixture, l msLang) {
	h.t.Helper()
	use := f.path(l.useFile)
	line, col := msPos(h.t, use, l.symbol, true)
	want := f.path(l.defFile)
	if out, ok := h.poll(30*time.Second, "go_to_definition", map[string]any{"file_path": use, "line": line, "column": col}, func(out string, isErr bool) bool {
		return !isErr && strings.Contains(out, want)
	}); !ok {
		h.t.Errorf("[%s] go_to_definition %s:%d:%d did not resolve into %s: %.400s", l.id, use, line, col, want, out)
	}
}

// checkLanguage runs the per-file tools for one language and checks that
// each reached a server that understands the file: symbols, cross-file
// definition and references, and the bad file's type error.
func (h *msHarness) checkLanguage(f msFixture, l msLang) {
	h.t.Helper()
	t := h.t
	def, bad := f.path(l.defFile), f.path(l.badFile)

	if out, ok := h.poll(30*time.Second, "list_symbols", map[string]any{"file_path": def}, func(out string, isErr bool) bool {
		return !isErr && strings.Contains(out, l.symbol)
	}); !ok {
		t.Errorf("[%s] list_symbols %s: %s not listed: %.400s", l.id, l.defFile, l.symbol, out)
	}

	h.checkDefinition(f, l)

	// symbol+"(" skips a mention in a doc comment and lands on the definition.
	line, col := msPos(t, def, l.symbol+"(", false)
	if out, ok := h.poll(45*time.Second, "find_references", map[string]any{"file_path": def, "line": line, "column": col, "include_declaration": true}, func(out string, isErr bool) bool {
		return !isErr && strings.Contains(out, f.path(l.useFile))
	}); !ok {
		t.Errorf("[%s] find_references %s:%d:%d did not include %s: %.400s", l.id, l.defFile, line, col, l.useFile, out)
	}

	if out, ok := h.poll(45*time.Second, "get_diagnostics", map[string]any{"file_path": bad}, func(out string, isErr bool) bool {
		return !isErr && msContainsAny(out, l.badMsg)
	}); !ok {
		t.Errorf("[%s] get_diagnostics %s did not report the type error (%q): %.400s", l.id, l.badFile, l.badMsg, out)
	}
}

// msDiagSection is one server's part of a get_diagnostics result.
type msDiagSection struct {
	server string              // from the "## Server:" line; "" when there is one section
	files  map[string][]string // file path -> diagnostic messages
	hints  []string            // non-JSON lines (next-step hints)
}

// msParseDiagnostics splits a get_diagnostics result (JSON output format)
// into per-server sections.
func msParseDiagnostics(items []string) ([]msDiagSection, error) {
	var sections []msDiagSection
	cur := -1
	for _, item := range items {
		if name, ok := strings.CutPrefix(item, "## Server: "); ok {
			sections = append(sections, msDiagSection{server: strings.TrimSpace(name), files: map[string][]string{}})
			cur = len(sections) - 1
			continue
		}
		if cur < 0 {
			sections = append(sections, msDiagSection{files: map[string][]string{}})
			cur = 0
		}
		s := &sections[cur]
		i := strings.Index(item, "{")
		if i < 0 {
			s.hints = append(s.hints, item)
			continue
		}
		var m map[string][]struct {
			Message string `json:"message"`
		}
		dec := json.NewDecoder(strings.NewReader(item[i:]))
		if err := dec.Decode(&m); err != nil {
			return nil, fmt.Errorf("decoding %.200q: %w", item, err)
		}
		for uri, diags := range m {
			p := strings.TrimPrefix(uri, "file://")
			if _, seen := s.files[p]; !seen {
				s.files[p] = []string{}
			}
			for _, d := range diags {
				s.files[p] = append(s.files[p], d.Message)
			}
		}
		if rest := strings.TrimSpace(item[i+int(dec.InputOffset()):]); rest != "" {
			s.hints = append(s.hints, rest)
		}
	}
	return sections, nil
}

// checkWorkspaceDiagnostics checks get_diagnostics without a file asks every
// server that has langs bad files open, and reports their type errors.
// Call it only after each bad file's error was observed through the
// per-file call.
//
// Every call must list each bad file under its own path (the fan-out
// reached its server), and must not report TypeScript and JavaScript files
// from one server (they are configured as two). Each type error must be
// reported by at least one of a few calls: typescript-language-server
// sometimes answers a reopened document with an interim empty list that
// get_diagnostics accepts as settled (a false all-clear, pinned down by
// TestMultiServerDiagnosticsSlowTypeCheck), more often when four servers
// load the machine. Retrying keeps that bug from making this test flaky
// without hiding a fan-out that drops a server, which fails every call (#90).
func (h *msHarness) checkWorkspaceDiagnostics(f msFixture, langs []msLang) {
	h.t.Helper()
	t := h.t
	const attempts = 8
	seen := map[string]bool{}
	for attempt := 1; ; attempt++ {
		items, _ := h.callItems("get_diagnostics", map[string]any{})
		sections, err := msParseDiagnostics(items)
		if err != nil {
			t.Errorf("get_diagnostics without a file: %v", err)
			return
		}
		t.Logf("get_diagnostics without a file (call %d):\n%s", attempt, msSummarize(sections))
		for _, s := range sections {
			var ts, js bool
			for p := range s.files {
				ts = ts || strings.HasSuffix(p, ".ts")
				js = js || strings.HasSuffix(p, ".js")
			}
			if ts && js {
				t.Errorf("one server section (%q) reports both .ts and .js files; TypeScript and JavaScript are separate servers: %v", s.server, s.files)
			}
		}
		var missing []string
		for _, l := range langs {
			bad := f.path(l.badFile)
			listed, reported := false, false
			for _, s := range sections {
				msgs, ok := s.files[bad]
				listed = listed || ok
				for _, msg := range msgs {
					reported = reported || msContainsAny(msg, l.badMsg)
				}
			}
			if !listed {
				t.Errorf("get_diagnostics without a file did not ask the %s server: %s is not listed; it reported:\n%s", l.id, l.badFile, msSummarize(sections))
				return
			}
			seen[l.badFile] = seen[l.badFile] || reported
			if !seen[l.badFile] {
				missing = append(missing, l.badFile)
			}
		}
		if len(missing) == 0 {
			return
		}
		if attempt == attempts {
			t.Errorf("get_diagnostics without a file never reported the type errors in %v in %d calls; the last reported:\n%s", missing, attempts, msSummarize(sections))
			return
		}
		t.Logf("type errors in %v not yet reported after call %d (known false all-clear, see TestMultiServerDiagnosticsSlowTypeCheck); retrying", missing, attempt)
	}
}

// msSummarize renders sections compactly for failure messages: each
// server, its files (base names) and how many diagnostics each has, and
// its hints.
func msSummarize(sections []msDiagSection) string {
	var b strings.Builder
	for _, s := range sections {
		fmt.Fprintf(&b, "  server %q:", s.server)
		var files []string
		for p, msgs := range s.files {
			files = append(files, fmt.Sprintf("%s=%d", filepath.Base(p), len(msgs)))
		}
		sort.Strings(files)
		fmt.Fprintf(&b, " %s; hints %q\n", strings.Join(files, " "), s.hints)
	}
	return b.String()
}

// openBadFiles opens each language's bad file and waits until the per-file
// get_diagnostics call reports its error.
func (h *msHarness) openBadFiles(f msFixture, langs []msLang) {
	h.t.Helper()
	for _, l := range langs {
		bad := f.path(l.badFile)
		h.mustCall("open_document", map[string]any{"file_path": bad})
		if out, ok := h.poll(45*time.Second, "get_diagnostics", map[string]any{"file_path": bad}, func(out string, isErr bool) bool {
			return !isErr && msContainsAny(out, l.badMsg)
		}); !ok {
			h.t.Errorf("[%s] get_diagnostics %s did not report the type error: %.400s", l.id, l.badFile, out)
		}
	}
}

// checkFindSymbol checks that find_symbol, a workspace-level query, finds
// each language's unique symbol in its defining file.
func (h *msHarness) checkFindSymbol(f msFixture) {
	h.t.Helper()
	for _, l := range f.langs {
		// Servers answer workspace/symbol only for projects they have loaded;
		// tsserver needs an open file of the project.
		h.mustCall("open_document", map[string]any{"file_path": f.path(l.defFile)})
	}
	for _, l := range f.langs {
		if out, ok := h.poll(45*time.Second, "find_symbol", map[string]any{"query": l.symbol}, func(out string, isErr bool) bool {
			return !isErr && strings.Contains(out, l.symbol) && strings.Contains(out, f.path(l.defFile))
		}); !ok {
			h.t.Errorf("[%s] find_symbol %q did not find it in %s: %.600s", l.id, l.symbol, l.defFile, out)
		}
	}
}

// checkBlastRadius checks blast_radius on each language's defining file
// reaches that language's server and finds the caller in the use file.
func (h *msHarness) checkBlastRadius(f msFixture) {
	h.t.Helper()
	for _, l := range f.langs {
		if out, ok := h.poll(45*time.Second, "blast_radius", map[string]any{"changed_files": []string{f.path(l.defFile)}}, func(out string, isErr bool) bool {
			return !isErr && strings.Contains(out, l.symbol) && strings.Contains(out, f.path(l.useFile))
		}); !ok {
			h.t.Errorf("[%s] blast_radius %s: %s or its caller in %s missing: %.600s", l.id, l.defFile, l.symbol, l.useFile, out)
		}
	}
}

// msFourServers is the child process set start_lsp without language_id runs
// for the fixture's config: TypeScript and JavaScript each have their own.
var msFourServers = map[string]int{"gopls": 1, "pyright": 1, "tsls": 2}

// ---- tests ----

// TestMultiServerRouting starts four servers with --config and start_lsp
// (no language_id), then checks per-file routing, workspace-wide fan-out,
// and that exactly one process runs per configured server for the whole
// session: TypeScript and JavaScript share a binary, and starting or using
// one must not stop or restart the other. Ending the session must stop
// every server.
func TestMultiServerRouting(t *testing.T) {
	servers := msRequireServers(t)
	f := newMSFixture(t)
	h := msStartAgent(t, 6*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))

	if out := h.mustCall("start_lsp", map[string]any{"root_dir": f.root}); !strings.Contains(out, "started") {
		t.Fatalf("start_lsp: %s", out)
	}
	started := h.expectChildren(10*time.Second, msFourServers)
	h.expectCapabilityServers(4)

	for _, l := range f.langs {
		t.Run(l.id, func(t *testing.T) { h.sub(t).checkLanguage(f, l) })
	}
	t.Run("find_symbol", func(t *testing.T) { h.sub(t).checkFindSymbol(f) })
	t.Run("blast_radius", func(t *testing.T) { h.sub(t).checkBlastRadius(f) })
	t.Run("workspace_diagnostics", func(t *testing.T) {
		hh := h.sub(t)
		hh.openBadFiles(f, f.langs)
		hh.checkWorkspaceDiagnostics(f, f.langs)
	})

	// The same processes start_lsp started: nothing restarted or stopped a
	// server along the way.
	if now := h.expectChildren(5*time.Second, msFourServers); fmt.Sprint(now) != fmt.Sprint(started) {
		t.Errorf("language server processes changed during the session: started %v, now %v", started, now)
	}

	_ = h.session.Close()
	msExpectGone(t, 15*time.Second, "servers after the MCP session ended", msAllPIDs(started))
}

// TestMultiServerWorkspaceDiagnosticsNonDefaultServer is the regression
// test for get_diagnostics without a file asking only the default server
// (gopls, first in the config) and answering "No errors. Safe to proceed."
// while another server's open file had errors (#90). Only pybad.py is
// open at first, so the default server has nothing open.
func TestMultiServerWorkspaceDiagnosticsNonDefaultServer(t *testing.T) {
	servers := msRequireServers(t)
	f := newMSFixture(t)
	h := msStartAgent(t, 4*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))
	if out := h.mustCall("start_lsp", map[string]any{"root_dir": f.root}); !strings.Contains(out, "started") {
		t.Fatalf("start_lsp: %s", out)
	}
	py := f.lang("python")
	h.openBadFiles(f, []msLang{py})
	h.checkWorkspaceDiagnostics(f, []msLang{py})

	// A clean file open on the default server must not hide the error either.
	h.mustCall("open_document", map[string]any{"file_path": f.path("geo.go")})
	h.poll(30*time.Second, "get_diagnostics", map[string]any{"file_path": f.path("geo.go")}, func(out string, isErr bool) bool {
		return !isErr && strings.Contains(out, "Safe to proceed")
	})
	h.checkWorkspaceDiagnostics(f, []msLang{py})
}

// TestMultiServerDiagnosticsSlowTypeCheck pins a false all-clear: a
// TypeScript file whose semantic check takes over a second (deep tuple
// types, valid for tsc) plus one type error gets "No errors. Safe to
// proceed." from get_diagnostics, with and without file_path.
//
// Suspected cause (from source and timing): get_diagnostics reopens each
// document (didClose, didOpen); typescript-language-server publishes an
// empty, unversioned list for the close and another after the syntax pass,
// well before the semantic error. Any unversioned publication after the
// mark counts as covering the reopened document, so after the 500ms quiet
// window the empty list is returned as settled. The same happens with the
// fixture's trivial tsbad.ts and jsbad.js when four servers load the
// machine (a third of repeated calls in one run). Not specific to
// multi-server mode: one configured server does the same with this file.
func TestMultiServerDiagnosticsSlowTypeCheck(t *testing.T) {
	servers := msRequireServers(t)
	f := newMSFixture(t)
	var b strings.Builder
	b.WriteString("type Build<N extends number, A extends 0[] = []> = A[\"length\"] extends N ? A : Build<N, [...A, 0]>;\n")
	for i := 0; i < 10; i++ {
		fmt.Fprintf(&b, "export const v%d: Build<%d>[\"length\"] = %d;\n", i, 900+i, 900+i)
	}
	b.WriteString("export const slowBad: number = \"not a number\";\n")
	file := f.path("tsslow.ts")
	if err := os.WriteFile(file, []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	h := msStartAgent(t, 4*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))
	h.mustCall("start_lsp", map[string]any{"root_dir": f.root})
	h.mustCall("open_document", map[string]any{"file_path": file})

	const calls = 3
	var falseClear []string
	for _, args := range []map[string]any{{"file_path": file}, {}} {
		for i := 0; i < calls; i++ {
			out, _ := h.call("get_diagnostics", args)
			if !strings.Contains(out, "not assignable") {
				falseClear = append(falseClear, fmt.Sprintf("args %v call %d: %.300s", args, i+1, out))
			}
		}
	}
	if len(falseClear) > 0 {
		t.Errorf("get_diagnostics missed tsslow.ts's type error in %d of %d calls:\n%s", len(falseClear), 2*calls, strings.Join(falseClear, "\n"))
	}
}

// TestMultiServerReRoot calls start_lsp without language_id on one root and
// then on another. Every server must move to the new root: all four answer
// for the new root's files, with locations in the new root, and the first
// root's processes are stopped rather than left running (each holds its
// workspace in memory).
func TestMultiServerReRoot(t *testing.T) {
	servers := msRequireServers(t)
	a, b := newMSFixture(t), newMSFixture(t)
	h := msStartAgent(t, 6*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))

	h.mustCall("start_lsp", map[string]any{"root_dir": a.root})
	first := h.expectChildren(10*time.Second, msFourServers)
	for _, l := range a.langs {
		h.checkDefinition(a, l)
	}

	h.mustCall("start_lsp", map[string]any{"root_dir": b.root})
	// Before any per-file call (which would start a missing server).
	h.expectCapabilityServers(4)
	second := h.expectChildren(15*time.Second, msFourServers)
	for _, pid := range msAllPIDs(first) {
		for _, p := range msAllPIDs(second) {
			if pid == p {
				t.Errorf("process %d from the first root still serves after re-rooting: first %v, second %v", pid, first, second)
			}
		}
	}
	msExpectGone(t, 15*time.Second, "first root's servers after re-rooting", msAllPIDs(first))

	// Only the new root's files from here: a call on an old-root file would
	// re-root that language through auto-init.
	for _, l := range b.langs {
		t.Run(l.id, func(t *testing.T) { h.sub(t).checkLanguage(b, l) })
	}
	t.Run("workspace_diagnostics", func(t *testing.T) {
		hh := h.sub(t)
		hh.openBadFiles(b, b.langs)
		hh.checkWorkspaceDiagnostics(b, b.langs)
	})
	if now := h.expectChildren(5*time.Second, msFourServers); fmt.Sprint(now) != fmt.Sprint(second) {
		t.Errorf("language server processes changed after re-rooting: %v, now %v", second, now)
	}

	// Mixed modes: start_lsp with language_id typescript moves TypeScript to
	// a daemon broker. Its direct process must stop; JavaScript's (same
	// binary) must keep running and answering.
	h.mustCall("start_lsp", map[string]any{"root_dir": b.root, "language_id": "typescript"})
	h.expectCapabilityServers(4)
	mixed := h.expectChildren(15*time.Second, map[string]int{"gopls": 1, "pyright": 1, "tsls": 1, "broker": 1})
	if len(mixed["tsls"]) == 1 {
		kept := false
		for _, pid := range second["tsls"] {
			kept = kept || pid == mixed["tsls"][0]
		}
		if !kept {
			t.Errorf("the remaining direct typescript-language-server %d is not one of the two started before (%v): JavaScript's server was restarted", mixed["tsls"][0], second["tsls"])
		}
	}
	for _, id := range []string{"typescript", "javascript"} {
		h.checkDefinition(b, b.lang(id))
	}
	h.expectChildren(5*time.Second, map[string]int{"gopls": 1, "pyright": 1, "tsls": 1, "broker": 1})
}

// TestMultiServerRestartDefault checks restart_lsp_server in multi-server
// mode restarts only the current server (gopls, the default after
// start_lsp) and leaves the other three running and answering.
func TestMultiServerRestartDefault(t *testing.T) {
	servers := msRequireServers(t)
	f := newMSFixture(t)
	h := msStartAgent(t, 4*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))
	h.mustCall("start_lsp", map[string]any{"root_dir": f.root})
	before := h.expectChildren(10*time.Second, msFourServers)

	h.mustCall("restart_lsp_server", map[string]any{})
	h.expectCapabilityServers(4)
	after := h.expectChildren(15*time.Second, msFourServers)
	if fmt.Sprint(after["gopls"]) == fmt.Sprint(before["gopls"]) {
		t.Errorf("restart_lsp_server did not restart gopls, the default server: %v", after["gopls"])
	}
	for _, k := range []string{"pyright", "tsls"} {
		if fmt.Sprint(after[k]) != fmt.Sprint(before[k]) {
			t.Errorf("restart_lsp_server restarted %s, which is not the default server: before %v, after %v", k, before[k], after[k])
		}
	}
	msExpectGone(t, 15*time.Second, "gopls replaced by restart_lsp_server", before["gopls"])
	for _, l := range f.langs {
		h.checkDefinition(f, l)
	}
}

// TestMultiServerDaemonServersNamed checks that servers running in daemon
// brokers are named in get_diagnostics without a file, which heads each
// server's part with "## Server: <name>". Without names an agent cannot tell
// which server reported what (TypeScript and JavaScript both run in brokers
// when started by language_id or auto-init). Direct clients fall back to
// the binary name when the server sends no serverInfo; daemon clients have
// neither (NewDaemonClient sets no server path or name).
func TestMultiServerDaemonServersNamed(t *testing.T) {
	servers := msRequireServers(t)
	f := newMSFixture(t)
	h := msStartAgent(t, 4*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))
	langs := []msLang{f.lang("python"), f.lang("typescript")}
	for _, l := range langs {
		h.mustCall("start_lsp", map[string]any{"root_dir": f.root, "language_id": l.id})
	}
	if n := len(h.daemons()); n != 2 {
		t.Fatalf("want python and typescript in daemon brokers, have %d brokers: %v", n, h.daemons())
	}
	h.openBadFiles(f, langs)

	items, _ := h.callItems("get_diagnostics", map[string]any{})
	sections, err := msParseDiagnostics(items)
	if err != nil {
		t.Fatal(err)
	}
	if len(sections) != 2 {
		t.Errorf("want one get_diagnostics section per server (2), got:\n%s", msSummarize(sections))
	}
	for _, s := range sections {
		if s.server == "" {
			var files []string
			for p := range s.files {
				files = append(files, filepath.Base(p))
			}
			sort.Strings(files)
			t.Errorf("get_diagnostics without a file: the section for %v has no server name (\"## Server: \")", files)
		}
	}
}

// TestMultiServerCapabilitiesNamed checks every all_servers entry of
// get_server_capabilities names its server. pyright-langserver and
// typescript-language-server send no serverInfo, so their entries carry
// server_name "" (two of them for TypeScript and JavaScript), and an agent
// cannot tell the entries apart. get_diagnostics falls back to the binary
// name in the same situation.
func TestMultiServerCapabilitiesNamed(t *testing.T) {
	servers := msRequireServers(t)
	f := newMSFixture(t)
	h := msStartAgent(t, 3*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))
	h.mustCall("start_lsp", map[string]any{"root_dir": f.root})
	names := h.capabilityServers()
	if len(names) != 4 {
		t.Fatalf("want 4 servers in all_servers, got %q", names)
	}
	unnamed := 0
	for _, name := range names {
		if name == "" {
			unnamed++
		}
	}
	if unnamed > 0 {
		t.Errorf("get_server_capabilities: %d of 4 all_servers entries have no server_name: %q", unnamed, names)
	}
}

// TestMultiServerStartByLanguage starts each server with start_lsp and
// language_id: gopls directly, the others in daemon brokers. Starting
// JavaScript must not stop TypeScript (they share a binary), in either
// order, and get_server_capabilities must count every started server
// before any per-file call could restart a stopped one.
func TestMultiServerStartByLanguage(t *testing.T) {
	servers := msRequireServers(t)
	a, b := newMSFixture(t), newMSFixture(t)
	h := msStartAgent(t, 6*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))

	start := func(root, lang string) {
		t.Helper()
		if out := h.mustCall("start_lsp", map[string]any{"root_dir": root, "language_id": lang}); !strings.Contains(out, "started") {
			t.Fatalf("start_lsp %s %s: %s", lang, root, out)
		}
	}

	start(a.root, "go")
	h.expectCapabilityServers(1)
	start(a.root, "typescript")
	h.expectCapabilityServers(2)
	tsBroker := h.daemons()["typescript@"+a.root]
	start(a.root, "javascript")
	h.expectCapabilityServers(3)
	if now := h.daemons()["typescript@"+a.root]; now.PID == 0 || now.PID != tsBroker.PID || !msAlive(t, now.PID) {
		t.Errorf("starting javascript replaced or stopped the typescript broker: before %+v, after %+v", tsBroker, now)
	}
	start(a.root, "python")
	h.expectCapabilityServers(4)
	if n := len(h.daemons()); n != 3 {
		t.Errorf("want 3 daemon brokers (javascript, python, typescript), have %d: %v", n, h.daemons())
	}
	h.expectChildren(10*time.Second, map[string]int{"gopls": 1, "broker": 3})
	before := h.daemons()

	for _, l := range a.langs {
		t.Run(l.id, func(t *testing.T) { h.sub(t).checkLanguage(a, l) })
	}
	t.Run("workspace_diagnostics", func(t *testing.T) {
		hh := h.sub(t)
		hh.openBadFiles(a, a.langs)
		hh.checkWorkspaceDiagnostics(a, a.langs)
	})
	if after := h.daemons(); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("brokers changed while tools ran: before %v, after %v", before, after)
	}
	h.expectCapabilityServers(4)

	// The reverse order on a second root: javascript first, then typescript.
	start(b.root, "javascript")
	jsBroker := h.daemons()["javascript@"+b.root]
	start(b.root, "typescript")
	if now := h.daemons()["javascript@"+b.root]; now.PID == 0 || now.PID != jsBroker.PID || !msAlive(t, now.PID) {
		t.Errorf("starting typescript replaced or stopped the javascript broker: before %+v, after %+v", jsBroker, now)
	}
	h.expectCapabilityServers(4)
	for _, id := range []string{"javascript", "typescript"} {
		h.checkDefinition(b, b.lang(id))
	}
	if now := h.daemons()["javascript@"+b.root]; now.PID != jsBroker.PID {
		t.Errorf("the javascript broker was restarted while tools ran: before %+v, after %+v", jsBroker, now)
	}

	// Brokers outlive agent-lsp by design; stopping one must stop its server.
	var brokerServers []int
	for _, d := range h.daemons() {
		for _, pids := range msChildren(t, d.PID) {
			brokerServers = append(brokerServers, pids...)
		}
	}
	_ = h.session.Close()
	msStopDaemons(h.home)
	msExpectGone(t, 15*time.Second, "language servers after their brokers were stopped", brokerServers)
}

// TestMultiServerAutoInit calls tools before any start_lsp. Each file's
// server must start on demand (the workspace root inferred from go.mod),
// without stopping the servers already started for other languages.
func TestMultiServerAutoInit(t *testing.T) {
	servers := msRequireServers(t)
	f := newMSFixture(t)
	h := msStartAgent(t, 6*time.Minute, nil, "--config", msWriteConfig(t, msConfigEntries(servers)))

	for i, l := range f.langs {
		def := f.path(l.defFile)
		if out, ok := h.poll(30*time.Second, "list_symbols", map[string]any{"file_path": def}, func(out string, isErr bool) bool {
			return !isErr && strings.Contains(out, l.symbol)
		}); !ok {
			t.Errorf("[%s] list_symbols %s before start_lsp: %.400s", l.id, l.defFile, out)
		}
		h.expectCapabilityServers(i + 1)
	}
	// auto-init starts Python, TypeScript and JavaScript through
	// StartForLanguage, which runs them in daemon brokers.
	kids := h.expectChildren(10*time.Second, map[string]int{"gopls": 1, "broker": 3})

	for _, l := range f.langs {
		t.Run(l.id, func(t *testing.T) { h.sub(t).checkLanguage(f, l) })
	}
	t.Run("find_symbol", func(t *testing.T) { h.sub(t).checkFindSymbol(f) })
	t.Run("workspace_diagnostics", func(t *testing.T) {
		hh := h.sub(t)
		hh.openBadFiles(f, f.langs)
		hh.checkWorkspaceDiagnostics(f, f.langs)
	})
	if now := h.expectChildren(5*time.Second, map[string]int{"gopls": 1, "broker": 3}); fmt.Sprint(now) != fmt.Sprint(kids) {
		t.Errorf("servers changed while tools ran: %v, now %v", kids, now)
	}
}

// TestMultiServerMergeConfig runs --merge-config with an override for one
// auto-detected language (python, pointed at a distinctly named link to
// pyright-langserver) and checks the override is what runs while the other
// languages stay auto-detected. PATH holds only the servers under test, so
// auto-detection (and start_lsp, which starts every configured server) does
// not pick up whatever else the machine has installed.
func TestMultiServerMergeConfig(t *testing.T) {
	servers := msRequireServers(t)
	bin := t.TempDir()
	link := func(name, target string) {
		t.Helper()
		if err := os.Symlink(target, filepath.Join(bin, name)); err != nil {
			t.Fatal(err)
		}
	}
	link("gopls", servers.gopls)
	link("pyright-langserver", servers.pyright)
	link("typescript-language-server", servers.tsls)
	for _, tool := range []string{"node", "go"} {
		p, err := exec.LookPath(tool)
		if err != nil {
			skipOrFailInCI(t, "%s not on PATH", tool)
			return
		}
		link(tool, p)
	}
	override := filepath.Join(bin, "ms-override-pyright")
	link("ms-override-pyright", servers.pyright)

	f := newMSFixture(t)
	cfg := msWriteConfig(t, []map[string]any{
		{"language_id": "python", "extensions": []string{"py", "pyw"}, "command": []string{override, "--stdio"}},
	})
	h := msStartAgent(t, 5*time.Minute, []string{"PATH=" + bin}, "--merge-config", cfg)

	if out := h.mustCall("start_lsp", map[string]any{"root_dir": f.root}); !strings.Contains(out, "started") {
		t.Fatalf("start_lsp: %s", out)
	}
	kids := h.expectChildren(10*time.Second, msFourServers)
	h.expectCapabilityServers(4)
	var pyCmd string
	for _, p := range msProcesses(t) {
		for _, pid := range kids["pyright"] {
			if p.pid == pid {
				pyCmd = p.cmd
			}
		}
	}
	if !strings.Contains(pyCmd, "ms-override-pyright") {
		t.Errorf("python server is not the --merge-config override: %q", pyCmd)
	}
	for _, l := range f.langs {
		h.checkDefinition(f, l)
	}
}

// TestMultiServerSettings checks a server entry's settings reach that
// server: pyright answers workspace/configuration for python.analysis with
// them. A severity override that turns on a diagnostic pyright leaves off
// by default is the observable: with the setting, the unnecessary
// "# type: ignore" comment is an error; without it, nothing is reported.
func TestMultiServerSettings(t *testing.T) {
	servers := msRequireServers(t)
	f := newMSFixture(t)
	file := f.path("pyignore.py")
	if err := os.WriteFile(file, []byte("value: int = 1  # type: ignore\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	const marker = "Unnecessary"

	run := func(t *testing.T, settings map[string]any) string {
		entries := msConfigEntries(servers)
		if settings != nil {
			entries[2]["settings"] = settings // python
		}
		h := msStartAgent(t, 3*time.Minute, nil, "--config", msWriteConfig(t, entries))
		h.mustCall("start_lsp", map[string]any{"root_dir": f.root})
		h.mustCall("open_document", map[string]any{"file_path": file})
		// pyright can publish an empty result for the file before it applies
		// the configuration it asked for, so an early all-clear is not the
		// answer: watch for the marker for a bounded time either way.
		clear := 0
		out, _ := h.poll(20*time.Second, "get_diagnostics", map[string]any{"file_path": file}, func(out string, isErr bool) bool {
			if strings.Contains(out, "Safe to proceed") {
				clear++
			}
			return !isErr && strings.Contains(out, marker)
		})
		t.Logf("settings %v: %d all-clear answers before the final one", settings != nil, clear)
		return out
	}

	with := run(t, map[string]any{"python": map[string]any{"analysis": map[string]any{
		"diagnosticSeverityOverrides": map[string]any{"reportUnnecessaryTypeIgnoreComment": "error"},
	}}})
	if !strings.Contains(with, marker) {
		t.Errorf("with the severity override in settings, pyright did not report the unnecessary type: ignore: %.600s", with)
	}
	without := run(t, nil)
	if strings.Contains(without, marker) {
		t.Errorf("without settings pyright reported the unnecessary type: ignore, so this test does not show settings reaching the server: %.600s", without)
	}
}
