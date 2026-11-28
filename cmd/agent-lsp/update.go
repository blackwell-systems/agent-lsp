package main

import (
	"archive/tar"
	"archive/zip"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// githubRelease represents the relevant fields from the GitHub Releases API.
type githubRelease struct {
	TagName string        `json:"tag_name"`
	Assets  []githubAsset `json:"assets"`
}

// githubAsset represents a single release asset.
type githubAsset struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
}

// releasesURL is a variable so tests can point it at a local server.
var releasesURL = "https://api.github.com/repos/blackwell-systems/agent-lsp/releases/latest"

// assetName returns the expected asset filename for the given OS and architecture.
func assetName(goos, goarch string) string {
	ext := ".tar.gz"
	if goos == "windows" {
		ext = ".zip"
	}
	return fmt.Sprintf("agent-lsp_%s_%s%s", goos, goarch, ext)
}

// stripVersionPrefix removes a leading "v" from a version string.
func stripVersionPrefix(v string) string {
	return strings.TrimPrefix(v, "v")
}

// fetchLatestRelease fetches the latest release metadata from GitHub.
//
// The request is anonymous. GitHub limits anonymous requests per IP address,
// which shared networks and CI runners exhaust, so when it is refused for that
// and GITHUB_TOKEN or GH_TOKEN is set, the request is repeated with the token.
// The token goes only to this API request, never to asset downloads.
func fetchLatestRelease(client *http.Client) (*githubRelease, error) {
	resp, err := requestRelease(client, "")
	if err != nil {
		return nil, err
	}
	limited := resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusTooManyRequests
	if limited {
		token := os.Getenv("GITHUB_TOKEN")
		if token == "" {
			token = os.Getenv("GH_TOKEN")
		}
		if token != "" {
			resp.Body.Close()
			if resp, err = requestRelease(client, token); err != nil {
				return nil, err
			}
		}
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		if limited {
			return nil, fmt.Errorf("GitHub API returned status %d (likely its rate limit; set GITHUB_TOKEN or try again later)", resp.StatusCode)
		}
		return nil, fmt.Errorf("GitHub API returned status %d", resp.StatusCode)
	}

	var release githubRelease
	if err := json.NewDecoder(resp.Body).Decode(&release); err != nil {
		return nil, fmt.Errorf("decoding release JSON: %w", err)
	}
	return &release, nil
}

func requestRelease(client *http.Client, token string) (*http.Response, error) {
	req, err := http.NewRequest("GET", releasesURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "agent-lsp/"+Version)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching latest release: %w", err)
	}
	return resp, nil
}

// findAsset locates the correct asset for the current platform.
func findAsset(assets []githubAsset, goos, goarch string) (*githubAsset, error) {
	want := assetName(goos, goarch)
	for i := range assets {
		if assets[i].Name == want {
			return &assets[i], nil
		}
	}
	return nil, fmt.Errorf("no asset found for %s/%s (expected %s)", goos, goarch, want)
}

// downloadToFile downloads a URL to a temporary file in dir and returns the path.
func downloadToFile(client *http.Client, url, dir string) (string, error) {
	resp, err := client.Get(url)
	if err != nil {
		return "", fmt.Errorf("downloading asset: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download returned status %d", resp.StatusCode)
	}

	tmp, err := os.CreateTemp(dir, "agent-lsp-update-*")
	if err != nil {
		return "", fmt.Errorf("creating temp file: %w", err)
	}

	if _, err := io.Copy(tmp, resp.Body); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return "", fmt.Errorf("writing download: %w", err)
	}
	tmp.Close()
	return tmp.Name(), nil
}

// maxBinarySize bounds what is extracted from a release archive.
const maxBinarySize = 512 << 20

// binaryName is the executable's name inside a release archive.
func binaryName(goos string) string {
	if goos == "windows" {
		return "agent-lsp.exe"
	}
	return "agent-lsp"
}

// extractBinary extracts the executable named for goos from a release archive
// (.tar.gz, or .zip for Windows) to a temporary file in dir. The entry is chosen
// by name: an archive without it is an error, never a reason to install some
// other file in its place (#87).
func extractBinary(archivePath, assetFile, goos, dir string) (string, error) {
	want := binaryName(goos)
	switch {
	case strings.HasSuffix(assetFile, ".tar.gz"):
		return extractFromTarGz(archivePath, want, dir)
	case strings.HasSuffix(assetFile, ".zip"):
		return extractFromZip(archivePath, want, dir)
	}
	return "", fmt.Errorf("unsupported archive %s", assetFile)
}

func extractFromTarGz(tarPath, want, dir string) (string, error) {
	f, err := os.Open(tarPath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	gz, err := gzip.NewReader(f)
	if err != nil {
		return "", fmt.Errorf("opening gzip: %w", err)
	}
	defer gz.Close()

	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return "", fmt.Errorf("archive does not contain %s", want)
		}
		if err != nil {
			return "", fmt.Errorf("reading tar: %w", err)
		}
		if hdr.Typeflag != tar.TypeReg || path.Base(hdr.Name) != want {
			continue
		}
		return writeExtracted(tr, dir)
	}
}

func extractFromZip(zipPath, want, dir string) (string, error) {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return "", fmt.Errorf("opening zip: %w", err)
	}
	defer zr.Close()

	for _, entry := range zr.File {
		if !entry.Mode().IsRegular() || path.Base(entry.Name) != want {
			continue
		}
		rc, err := entry.Open()
		if err != nil {
			return "", fmt.Errorf("reading zip: %w", err)
		}
		defer rc.Close()
		return writeExtracted(rc, dir)
	}
	return "", fmt.Errorf("archive does not contain %s", want)
}

// writeExtracted copies r to a new executable temporary file in dir. The name
// ends in .exe on Windows so the file can be run for verification.
func writeExtracted(r io.Reader, dir string) (string, error) {
	pattern := "agent-lsp-extracted-*"
	if runtime.GOOS == "windows" {
		pattern += ".exe"
	}
	tmp, err := os.CreateTemp(dir, pattern)
	if err != nil {
		return "", err
	}
	n, err := io.Copy(tmp, io.LimitReader(r, maxBinarySize+1))
	if cErr := tmp.Close(); err == nil {
		err = cErr
	}
	if err == nil && (n == 0 || n > maxBinarySize) {
		err = fmt.Errorf("unexpected binary size %d", n)
	}
	if err == nil {
		err = os.Chmod(tmp.Name(), 0o755)
	}
	if err != nil {
		os.Remove(tmp.Name())
		return "", fmt.Errorf("extracting binary: %w", err)
	}
	return tmp.Name(), nil
}

// verifyChecksum checks the file against its line in the release's
// checksums.txt ("<sha256>  <asset name>").
func verifyChecksum(filePath, assetFile, checksums string) error {
	var want string
	for _, line := range strings.Split(checksums, "\n") {
		if fields := strings.Fields(line); len(fields) == 2 && fields[1] == assetFile {
			want = strings.ToLower(fields[0])
		}
	}
	if want == "" {
		return fmt.Errorf("checksums.txt has no entry for %s", assetFile)
	}
	f, err := os.Open(filePath)
	if err != nil {
		return err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("checksum mismatch for %s: got %s, want %s", assetFile, got, want)
	}
	return nil
}

// checkRuns executes the new binary with --version, so a file that cannot run
// on this machine is never installed.
func checkRuns(binPath string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if out, err := exec.CommandContext(ctx, binPath, "--version").CombinedOutput(); err != nil {
		return fmt.Errorf("the downloaded binary does not run: %w %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// replaceExecutable moves newPath over execPath. Windows cannot overwrite a
// running executable but can rename it, so there the old one is moved aside
// first and restored if the move fails.
func replaceExecutable(newPath, execPath, goos string) error {
	if goos != "windows" {
		return os.Rename(newPath, execPath)
	}
	old := execPath + ".old"
	_ = os.Remove(old) // left over from an earlier update
	if err := os.Rename(execPath, old); err != nil {
		return fmt.Errorf("moving the current binary aside: %w", err)
	}
	if err := os.Rename(newPath, execPath); err != nil {
		if rErr := os.Rename(old, execPath); rErr != nil {
			return fmt.Errorf("%w (and restoring %s failed: %v)", err, old, rErr)
		}
		return err
	}
	_ = os.Remove(old) // fails while the old process runs; removed next time
	return nil
}

// installRelease downloads the platform's asset, verifies it and replaces
// execPath with the binary inside. execPath is untouched unless every step
// before the final replacement succeeds.
func installRelease(client *http.Client, release *githubRelease, goos, goarch, execPath string) error {
	asset, err := findAsset(release.Assets, goos, goarch)
	if err != nil {
		return err
	}
	var sumsURL string
	for _, a := range release.Assets {
		if a.Name == "checksums.txt" {
			sumsURL = a.BrowserDownloadURL
		}
	}
	if sumsURL == "" {
		return fmt.Errorf("release %s has no checksums.txt", release.TagName)
	}
	execDir := filepath.Dir(execPath)

	sumsPath, err := downloadToFile(client, sumsURL, execDir)
	if err != nil {
		return err
	}
	defer os.Remove(sumsPath)
	sums, err := os.ReadFile(sumsPath)
	if err != nil {
		return err
	}

	fmt.Printf("Downloading %s...\n", asset.Name)
	dlPath, err := downloadToFile(client, asset.BrowserDownloadURL, execDir)
	if err != nil {
		return err
	}
	defer os.Remove(dlPath)
	if err := verifyChecksum(dlPath, asset.Name, string(sums)); err != nil {
		return err
	}

	newBinary, err := extractBinary(dlPath, asset.Name, goos, execDir)
	if err != nil {
		return err
	}
	defer os.Remove(newBinary) // no-op once it has been moved into place
	if err := checkRuns(newBinary); err != nil {
		return err
	}
	if err := replaceExecutable(newBinary, execPath, goos); err != nil {
		return fmt.Errorf("replacing binary: %w", err)
	}
	return nil
}

func runUpdate(args []string) {
	fs := flag.NewFlagSet("update", flag.ExitOnError)
	checkOnly := fs.Bool("check", false, "Check for updates without downloading")
	force := fs.Bool("force", false, "Update even if already on the latest version")
	if err := fs.Parse(args); err != nil {
		os.Exit(1)
	}

	client := &http.Client{}
	release, err := fetchLatestRelease(client)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\n", err)
		os.Exit(1)
	}

	currentVersion := stripVersionPrefix(Version)
	latestVersion := stripVersionPrefix(release.TagName)

	if *checkOnly {
		fmt.Printf("Current version: %s\n", currentVersion)
		fmt.Printf("Latest version:  %s\n", latestVersion)
		if currentVersion == latestVersion {
			fmt.Println("You are up to date.")
		} else {
			fmt.Println("An update is available.")
		}
		return
	}

	if currentVersion == latestVersion && !*force {
		fmt.Printf("Already up to date (v%s).\n", currentVersion)
		return
	}

	// Resolve the path of the running binary.
	execPath, err := os.Executable()
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving executable path: %v\n", err)
		os.Exit(1)
	}
	execPath, err = filepath.EvalSymlinks(execPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Error resolving symlinks: %v\n", err)
		os.Exit(1)
	}

	if err := installRelease(client, release, runtime.GOOS, runtime.GOARCH, execPath); err != nil {
		fmt.Fprintf(os.Stderr, "Error: %v\nThe installed agent-lsp was not changed.\n", err)
		os.Exit(1)
	}

	fmt.Printf("Updated agent-lsp: v%s -> v%s\n", currentVersion, latestVersion)
}
