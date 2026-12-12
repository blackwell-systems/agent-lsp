package main

import (
	"reflect"
	"strings"
	"testing"
)

func TestFormatDoctorReport(t *testing.T) {
	env := reportEnv{
		version: "0.27.1", goos: "linux", goarch: "amd64",
		executable: "/home/ada/.local/bin/agent-lsp", home: "/home/ada",
		environ: []string{
			"PATH=/usr/bin",
			"AGENT_LSP_OUTPUT_FORMAT=json",
			"AGENT_LSP_TOKEN=hunter2",
			"AGENT_LSP_AUDIT_LOG=/home/ada/logs/audit.jsonl",
			"LOG_LEVEL=debug",
		},
	}
	results := []DoctorResult{
		{LanguageID: "go", Binary: "/home/ada/go/bin/gopls", Status: "ok", ServerName: "gopls", ServerVersion: "v0.24.0", Capabilities: []string{"hoverProvider", "definitionProvider"}},
		{LanguageID: "python", Binary: "no-such-langserver", Status: "failed", Error: "executable not found\nin PATH"},
	}
	got := formatDoctorReport(results, env)

	for _, want := range []string{
		"| agent-lsp | 0.27.1 |",
		"| Platform | linux/amd64 |",
		"`~/.local/bin/agent-lsp`",
		"`AGENT_LSP_AUDIT_LOG=~/logs/audit.jsonl`",
		"`AGENT_LSP_TOKEN=(set)`",
		"`LOG_LEVEL=debug`",
		"| go | `~/go/bin/gopls` | ok | gopls v0.24.0 | 2 |",
		"| python | `no-such-langserver` | failed: executable not found in PATH |  |  |",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("report missing %q:\n%s", want, got)
		}
	}
	for _, leak := range []string{"hunter2", "/home/ada", "PATH=/usr/bin"} {
		if strings.Contains(got, leak) {
			t.Errorf("report contains %q:\n%s", leak, got)
		}
	}
}

func TestFormatDoctorReport_NoServers(t *testing.T) {
	got := formatDoctorReport(nil, reportEnv{version: "0.27.1", goos: "freebsd", goarch: "amd64"})
	if !strings.Contains(got, "none found") || !strings.Contains(got, "no agent-lsp variables set") {
		t.Errorf("unexpected report:\n%s", got)
	}
}

func TestStripReportFlag(t *testing.T) {
	args, found := stripReportFlag([]string{"go:gopls", "--report"})
	if !found || !reflect.DeepEqual(args, []string{"go:gopls"}) {
		t.Errorf("stripReportFlag = %v, %v", args, found)
	}
	if _, found := stripReportFlag([]string{"go:gopls"}); found {
		t.Error("found --report where there is none")
	}
}

func TestDisplayServerVersion(t *testing.T) {
	for in, want := range map[string]string{
		"1.1.408": "1.1.408",
		`{"GoVersion":"go1.27.3","Path":"golang.org/x/tools/gopls","Version":"v0.24.0"}`: "v0.24.0",
		`{"Path":"x"}`: "",
		"":             "",
	} {
		if got := displayServerVersion(in); got != want {
			t.Errorf("displayServerVersion(%q) = %q, want %q", in, got, want)
		}
	}
}
