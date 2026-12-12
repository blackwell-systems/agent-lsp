package main

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sort"
	"strings"
)

// doctorReportFlag makes doctor print a Markdown block to paste into an
// issue: agent-lsp's version and platform, the agent-lsp environment
// variables in effect, and each language server's status.
const doctorReportFlag = "--report"

// reportEnv describes the environment for the report.
type reportEnv struct {
	version, goos, goarch, executable, home string
	environ                                 []string
}

func currentReportEnv() reportEnv {
	exe, _ := os.Executable()
	home, _ := os.UserHomeDir()
	return reportEnv{
		version:    Version,
		goos:       runtime.GOOS,
		goarch:     runtime.GOARCH,
		executable: exe,
		home:       home,
		environ:    os.Environ(),
	}
}

// formatDoctorReport renders results as a Markdown block for an issue. The
// home directory is shown as ~, and variables whose names suggest a secret
// are shown only as set, so the block can be pasted as is.
func formatDoctorReport(results []DoctorResult, env reportEnv) string {
	tidy := func(s string) string {
		if env.home != "" && env.home != "/" {
			s = strings.ReplaceAll(s, env.home, "~")
		}
		return strings.ReplaceAll(s, "|", `\|`)
	}

	var b strings.Builder
	b.WriteString("### agent-lsp doctor report\n\n")
	b.WriteString("| | |\n|---|---|\n")
	fmt.Fprintf(&b, "| agent-lsp | %s |\n", tidy(env.version))
	fmt.Fprintf(&b, "| Platform | %s/%s |\n", env.goos, env.goarch)
	if env.executable != "" {
		fmt.Fprintf(&b, "| Executable | `%s` |\n", tidy(env.executable))
	}

	vars := reportVariables(env.environ)
	b.WriteString("\n**Environment:** ")
	if len(vars) == 0 {
		b.WriteString("no agent-lsp variables set\n")
	} else {
		for i, v := range vars {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "`%s`", tidy(v))
		}
		b.WriteString("\n")
	}

	b.WriteString("\n**Language servers:**\n\n")
	if len(results) == 0 {
		b.WriteString("none found\n")
		return b.String()
	}
	b.WriteString("| Language | Binary | Status | Server | Capabilities |\n|---|---|---|---|---|\n")
	for _, r := range results {
		status, server := r.Status, r.ServerName
		if v := displayServerVersion(r.ServerVersion); v != "" {
			server += " " + v
		}
		if r.Status == "failed" {
			status = "failed: " + r.Error
			server = ""
		}
		caps := ""
		if r.Status != "failed" {
			caps = fmt.Sprint(len(r.Capabilities))
		}
		fmt.Fprintf(&b, "| %s | `%s` | %s | %s | %s |\n",
			tidy(r.LanguageID), tidy(resolveBinary(r.Binary)), tidy(oneLine(status)), tidy(server), caps)
	}
	return b.String()
}

// reportVariables lists the AGENT_LSP_* variables (and LOG_LEVEL) that are
// set, sorted, with the values of those whose names suggest a secret hidden.
func reportVariables(environ []string) []string {
	var out []string
	for _, kv := range environ {
		name, value, _ := strings.Cut(kv, "=")
		if !strings.HasPrefix(name, "AGENT_LSP_") && name != "LOG_LEVEL" {
			continue
		}
		if secretName(name) {
			value = "(set)"
		}
		out = append(out, name+"="+value)
	}
	sort.Strings(out)
	return out
}

func secretName(name string) bool {
	upper := strings.ToUpper(name)
	for _, word := range []string{"TOKEN", "KEY", "SECRET", "PASSWORD"} {
		if strings.Contains(upper, word) {
			return true
		}
	}
	return false
}

// oneLine collapses whitespace so a multi-line error fits a table cell.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// stripReportFlag removes --report from args and reports whether it was there.
func stripReportFlag(args []string) ([]string, bool) {
	out := make([]string, 0, len(args))
	found := false
	for _, a := range args {
		if a == doctorReportFlag {
			found = true
			continue
		}
		out = append(out, a)
	}
	return out, found
}

// displayServerVersion shortens a server's reported version for display.
// gopls reports its whole build info as JSON; the "Version" field is the
// part a reader needs.
func displayServerVersion(v string) string {
	v = strings.TrimSpace(v)
	if !strings.HasPrefix(v, "{") {
		return v
	}
	var info struct {
		Version string `json:"Version"`
	}
	if json.Unmarshal([]byte(v), &info) == nil && info.Version != "" {
		return info.Version
	}
	return ""
}

// resolveBinary returns the path a bare command name resolves to on PATH,
// which is what a report reader needs to know (several copies of a server
// are often installed).
func resolveBinary(bin string) string {
	if bin == "" || strings.ContainsAny(bin, `/\`) {
		return bin
	}
	if p, err := exec.LookPath(bin); err == nil {
		return p
	}
	return bin
}
