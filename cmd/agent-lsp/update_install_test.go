package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

type archiveEntry struct{ name, body string }

// releaseDocsFirst mirrors the v0.24.6 archive: documents ahead of the binary.
func releaseDocsFirst(bin string) []archiveEntry {
	return []archiveEntry{{"CHANGELOG.md", "# Changelog\n"}, {"README.md", "# agent-lsp\n"}, {"agent-lsp", bin}}
}

func tarGz(t *testing.T, entries []archiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		if err := tw.WriteHeader(&tar.Header{Name: e.name, Mode: 0o755, Size: int64(len(e.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipBytes(t *testing.T, entries []archiveEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		w, err := zw.Create(e.name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestExtractBinary_PicksTheBinaryByName(t *testing.T) {
	cases := []struct {
		asset, goos string
		data        []byte
	}{
		{"agent-lsp_darwin_arm64.tar.gz", "darwin", tarGz(t, releaseDocsFirst("BINARY"))},
		{"agent-lsp_windows_amd64.zip", "windows", zipBytes(t, []archiveEntry{{"CHANGELOG.md", "# Changelog\n"}, {"agent-lsp.exe", "BINARY"}})},
	}
	for _, c := range cases {
		dir := t.TempDir()
		archive := filepath.Join(dir, c.asset)
		if err := os.WriteFile(archive, c.data, 0o644); err != nil {
			t.Fatal(err)
		}
		got, err := extractBinary(archive, c.asset, c.goos, dir)
		if err != nil {
			t.Fatalf("%s: %v", c.asset, err)
		}
		if body, _ := os.ReadFile(got); string(body) != "BINARY" {
			t.Errorf("%s: extracted %q, want the binary", c.asset, body)
		}
	}
}

func TestExtractBinary_NoBinaryIsAnError(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "a.tar.gz")
	if err := os.WriteFile(archive, tarGz(t, []archiveEntry{{"CHANGELOG.md", "# Changelog\n"}}), 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := extractBinary(archive, "a.tar.gz", "linux", dir); err == nil {
		t.Fatalf("extracted %s from an archive with no binary", got)
	}
}

// installFixture serves a release and returns an "installed" binary to update.
func installFixture(t *testing.T, archive []byte, sum string) (*http.Client, *githubRelease, string) {
	t.Helper()
	const asset = "agent-lsp_linux_amd64.tar.gz"
	if sum == "" {
		h := sha256.Sum256(archive)
		sum = hex.EncodeToString(h[:])
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/checksums.txt" {
			_, _ = w.Write([]byte(sum + "  " + asset + "\n"))
			return
		}
		_, _ = w.Write(archive)
	}))
	t.Cleanup(srv.Close)
	installed := filepath.Join(t.TempDir(), "agent-lsp")
	if err := os.WriteFile(installed, []byte("OLD"), 0o755); err != nil {
		t.Fatal(err)
	}
	return srv.Client(), &githubRelease{TagName: "v9.9.9", Assets: []githubAsset{
		{Name: asset, BrowserDownloadURL: srv.URL + "/" + asset},
		{Name: "checksums.txt", BrowserDownloadURL: srv.URL + "/checksums.txt"},
	}}, installed
}

func TestInstallRelease(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses a shell script as the new binary")
	}
	good := "#!/bin/sh\nexit 0\n"
	cases := []struct {
		name, sum, wantErr string
		entries            []archiveEntry
	}{
		{"documents ahead of the binary", "", "", releaseDocsFirst(good)},
		{"binary only", "", "", []archiveEntry{{"agent-lsp", good}}},
		{"no binary", "", "does not contain", []archiveEntry{{"CHANGELOG.md", "# Changelog\n"}}},
		{"checksum mismatch", strings.Repeat("0", 64), "checksum mismatch", releaseDocsFirst(good)},
		{"binary that does not run", "", "does not run", []archiveEntry{{"agent-lsp", "# Changelog\n"}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client, release, installed := installFixture(t, tarGz(t, c.entries), c.sum)
			err := installRelease(client, release, "linux", "amd64", installed)
			body, _ := os.ReadFile(installed)
			if c.wantErr == "" {
				if err != nil || string(body) != good {
					t.Fatalf("err=%v installed=%q", err, body)
				}
			} else {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("err=%v, want %q", err, c.wantErr)
				}
				if string(body) != "OLD" {
					t.Fatalf("a failed update changed the installed binary: %q", body)
				}
			}
			if left, _ := os.ReadDir(filepath.Dir(installed)); len(left) != 1 {
				t.Errorf("temporary files left behind: %v", left)
			}
		})
	}
}

func TestReplaceExecutable_WindowsMovesTheOldBinaryAside(t *testing.T) {
	dir := t.TempDir()
	cur, next := filepath.Join(dir, "agent-lsp.exe"), filepath.Join(dir, "new.exe")
	_ = os.WriteFile(cur, []byte("OLD"), 0o755)
	_ = os.WriteFile(next, []byte("NEW"), 0o755)
	if err := replaceExecutable(next, cur, "windows"); err != nil {
		t.Fatal(err)
	}
	if body, _ := os.ReadFile(cur); string(body) != "NEW" {
		t.Fatalf("installed %q", body)
	}
	// A failed move restores the previous binary.
	if err := replaceExecutable(filepath.Join(dir, "missing.exe"), cur, "windows"); err == nil {
		t.Fatal("expected an error")
	}
	if body, _ := os.ReadFile(cur); string(body) != "NEW" {
		t.Fatalf("binary not restored: %q", body)
	}
}

// Old updaters install the first file in the archive (#87), so the release
// archives must keep holding the binary alone.
func TestReleaseArchivesHoldOnlyTheBinary(t *testing.T) {
	cfg := repoFile(t, ".goreleaser.yml")
	start := strings.Index(cfg, "\narchives:")
	end := strings.Index(cfg, "\nchecksum:")
	if start < 0 || end < start {
		t.Fatal("archives section not found in .goreleaser.yml")
	}
	var files []string
	inFiles := false
	for _, line := range strings.Split(cfg[start:end], "\n") {
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "files:":
			inFiles = true
		case inFiles && strings.HasPrefix(trimmed, "- "):
			files = append(files, strings.TrimPrefix(trimmed, "- "))
		}
	}
	if len(files) != 1 || files[0] != "none*" {
		t.Fatalf("archive files = %v, want [none*]: any extra file breaks `agent-lsp update` up to v0.24.6", files)
	}
}

// The token is used only after an anonymous request is rate limited.
func TestFetchLatestRelease_TokenOnlyWhenRateLimited(t *testing.T) {
	for _, c := range []struct {
		name, token string
		anonStatus  int
		wantAuth    []string
		wantErr     string
	}{
		{"anonymous works", "secret", http.StatusOK, []string{""}, ""},
		{"limited, token set", "secret", http.StatusForbidden, []string{"", "Bearer secret"}, ""},
		{"limited, no token", "", http.StatusTooManyRequests, []string{""}, "rate limit"},
		{"other failure", "secret", http.StatusInternalServerError, []string{""}, "status 500"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var seen []string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				auth := r.Header.Get("Authorization")
				seen = append(seen, auth)
				if auth == "" && c.anonStatus != http.StatusOK {
					w.WriteHeader(c.anonStatus)
					return
				}
				_, _ = w.Write([]byte(`{"tag_name":"v1.0.0"}`))
			}))
			defer srv.Close()
			old := releasesURL
			releasesURL = srv.URL
			defer func() { releasesURL = old }()
			t.Setenv("GITHUB_TOKEN", c.token)
			t.Setenv("GH_TOKEN", "")

			_, err := fetchLatestRelease(srv.Client())
			if c.wantErr == "" && err != nil || c.wantErr != "" && (err == nil || !strings.Contains(err.Error(), c.wantErr)) {
				t.Fatalf("err = %v, want %q", err, c.wantErr)
			}
			if strings.Join(seen, "|") != strings.Join(c.wantAuth, "|") {
				t.Errorf("Authorization headers = %q, want %q", seen, c.wantAuth)
			}
		})
	}
}
