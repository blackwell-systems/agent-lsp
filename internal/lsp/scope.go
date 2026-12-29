// scope.go generates temporary language-server configuration files that limit
// workspace indexing to a specific subdirectory. This enables agent-lsp to work
// on large monorepos without timeout failures from full-workspace reference queries.
//
// The generated config is placed in the workspace root and removed on server shutdown.
// A daemon outlives the session that scoped it, so its scope is recorded in its state
// directory (recordDaemonScope) and undone when the daemon stops.
//
// Each language server has its own config format:
//
//   - Python (pyright): pyrightconfig.json with "include" array
//   - TypeScript (tsserver): tsconfig.json with "include" array
//   - Java (jdtls): .settings/org.eclipse.jdt.core.prefs (not yet implemented)
//   - Go (gopls): no scoping needed (modules define boundaries)
//   - Rust (rust-analyzer): no scoping needed (Cargo.toml defines boundaries)
//
// Usage: call GenerateScopeConfig before Initialize. Call RemoveScopeConfig on Shutdown.
package lsp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
)

// ScopeConfig holds the state needed to clean up generated config files.
type ScopeConfig struct {
	GeneratedFiles []string          `json:"generated_files"`           // absolute paths of files we created
	BackedUpFiles  map[string]string `json:"backed_up_files,omitempty"` // original path -> backup path (if we overwrote)
	Content        []byte            `json:"content"`                   // what we wrote to GeneratedFiles
}

// GenerateScopeConfig creates a language-server-specific configuration file
// that limits indexing to the given scope paths within rootDir.
// Returns a ScopeConfig for cleanup, or nil if no scoping was needed.
//
// scopePaths are relative to rootDir (e.g., "langchain_core/runnables").
// languageID determines which config format to generate.
func GenerateScopeConfig(rootDir string, languageID string, scopePaths []string) (*ScopeConfig, error) {
	if len(scopePaths) == 0 {
		return nil, nil
	}

	switch languageID {
	case "python":
		return generatePyrightScope(rootDir, scopePaths)
	case "typescript", "typescriptreact", "javascript", "javascriptreact":
		return generateTSScope(rootDir, scopePaths)
	default:
		// Languages like Go, Rust, C/C++ don't need workspace scoping;
		// their servers respect module/project boundaries natively.
		logging.Log(logging.LevelDebug, fmt.Sprintf("scope: no config needed for language %q", languageID))
		return nil, nil
	}
}

// RemoveScopeConfig removes any generated config files and restores backups.
// A file that is no longer the one sc wrote is left alone, with its backup: the
// user, or another session's scope, has replaced it since. It returns false when
// a file could not be read, put back or removed, which is worth another try later.
func RemoveScopeConfig(sc *ScopeConfig) bool {
	if sc == nil {
		return true
	}
	done := true
	for _, path := range sc.GeneratedFiles {
		data, err := readRegularFile(path)
		if err != nil && !os.IsNotExist(err) && !errors.Is(err, errNotRegular) {
			logging.Log(logging.LevelWarning, fmt.Sprintf("scope: failed to read %s: %v", path, err))
			done = false
			continue
		}
		if !os.IsNotExist(err) && (err != nil || !bytes.Equal(data, sc.Content)) {
			logging.Log(logging.LevelWarning, fmt.Sprintf("scope: %s was changed since it was generated; leaving it in place", path))
			continue
		}
		if backup, ok := sc.BackedUpFiles[path]; ok {
			// Restore the original file.
			if err := os.Rename(backup, path); err != nil {
				logging.Log(logging.LevelWarning, fmt.Sprintf("scope: failed to restore backup %s: %v", backup, err))
				// Without a backup there is nothing to try again.
				done = done && os.IsNotExist(err)
			}
		} else {
			// Remove our generated file.
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				logging.Log(logging.LevelWarning, fmt.Sprintf("scope: failed to remove %s: %v", path, err))
				done = false
			}
		}
	}
	return done
}

// daemonScopeFile holds a daemon's ScopeConfig in its state directory.
const daemonScopeFile = "scope.json"

// recordDaemonScope hands sc over to the daemon for rootDir and languageID,
// whose cleanup undoes it (see cleanupDaemonDir). When that daemon has yet to
// start, this process claims its state directory until the broker does.
func recordDaemonScope(rootDir, languageID string, sc *ScopeConfig) error {
	if sc == nil {
		return nil
	}
	data, err := json.Marshal(sc)
	if err != nil {
		return fmt.Errorf("scope: failed to record the scope for the daemon: %w", err)
	}
	dir := DaemonDir(rootDir, languageID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("scope: failed to record the scope for the daemon: %w", err)
	}
	if !daemonDirInUse(dir) {
		if err := claimDaemonDir(dir); err != nil {
			return fmt.Errorf("scope: failed to record the scope for the daemon: %w", err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, daemonScopeFile), data, 0o600); err != nil {
		return fmt.Errorf("scope: failed to record the scope for the daemon: %w", err)
	}
	_ = os.RemoveAll(heldScopeDir(rootDir, languageID))
	return nil
}

// readDaemonScope returns the scope recorded in a daemon's state directory, or
// nil when there is none.
func readDaemonScope(dir string) *ScopeConfig {
	path := filepath.Join(dir, daemonScopeFile)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil
	}
	var sc ScopeConfig
	if err == nil {
		err = json.Unmarshal(data, &sc)
	}
	if err != nil {
		logging.Log(logging.LevelWarning, fmt.Sprintf("scope: unreadable %s: %v", path, err))
		return nil
	}
	return &sc
}

// heldScopeDir is where holdDaemonScope keeps a daemon's scope. It is a state
// directory like a daemon's, so the scope is undone if its owner dies.
func heldScopeDir(rootDir, languageID string) string {
	return DaemonDir(rootDir, languageID) + "-restart"
}

// holdDaemonScope takes a daemon's scope, if it has one, away from it, so that
// the daemon can be replaced without undoing the scope. This process holds it
// until recordDaemonScope hands it to the next daemon.
func holdDaemonScope(rootDir, languageID string) (*ScopeConfig, error) {
	dir, held := DaemonDir(rootDir, languageID), heldScopeDir(rootDir, languageID)
	sc := readDaemonScope(dir)
	if sc == nil {
		return nil, nil
	}
	err := os.MkdirAll(held, 0o700)
	if err == nil {
		err = claimDaemonDir(held)
	}
	if err == nil {
		err = os.Rename(filepath.Join(dir, daemonScopeFile), filepath.Join(held, daemonScopeFile))
	}
	if err != nil {
		return nil, fmt.Errorf("scope: failed to keep the scope for the next daemon: %w", err)
	}
	return sc, nil
}

// returnDaemonScope gives sc, taken with holdDaemonScope, back to the daemon,
// which did not stop. It is undone here if the daemon has stopped after all.
func returnDaemonScope(rootDir, languageID string, sc *ScopeConfig) {
	if sc == nil {
		return
	}
	dir, held := DaemonDir(rootDir, languageID), heldScopeDir(rootDir, languageID)
	if err := os.Rename(filepath.Join(held, daemonScopeFile), filepath.Join(dir, daemonScopeFile)); err != nil {
		undoFailedStart(rootDir, languageID, sc)
		return
	}
	_ = os.RemoveAll(held)
}

// undoFailedStart undoes sc, the scope of a server that did not start, and
// removes what recordDaemonScope and holdDaemonScope left for it. A record that
// stayed behind would undo the next scope with the same paths.
//
// A broker that is still running, because the start was cancelled or took too
// long, keeps the scope: the next start may connect to it.
func undoFailedStart(rootDir, languageID string, sc *ScopeConfig) {
	if sc == nil {
		return
	}
	dir, held := DaemonDir(rootDir, languageID), heldScopeDir(rootDir, languageID)
	recorded := readDaemonScope(dir)
	ours := recorded != nil && bytes.Equal(recorded.Content, sc.Content)
	pid, err := daemonDirOwner(dir)
	othersDir := err == nil && pid != os.Getpid() && processAlive(pid)
	if ours && othersDir {
		return
	}
	undone := RemoveScopeConfig(sc)
	if undone {
		_ = os.Remove(filepath.Join(held, daemonScopeFile))
	}
	cleanup(held)
	// Another session may have recorded its own scope there since.
	if othersDir || (recorded != nil && !ours) {
		return
	}
	if undone {
		_ = os.Remove(filepath.Join(dir, daemonScopeFile))
	}
	_ = cleanupDaemonDir(dir)
}

// undoDaemonScopes undoes the scopes daemons have recorded for configPath, also
// those of another session or, for tsconfig.json, another language. A new scope
// would otherwise take a generated config for the user's and back it up.
func undoDaemonScopes(configPath string) {
	for _, dir := range daemonDirs() {
		sc := readDaemonScope(dir)
		if sc == nil || len(sc.GeneratedFiles) != 1 {
			continue
		}
		path := sc.GeneratedFiles[0]
		if filepath.Base(path) != filepath.Base(configPath) || !sameRoot(filepath.Dir(path), filepath.Dir(configPath)) {
			continue
		}
		if RemoveScopeConfig(sc) {
			_ = os.Remove(filepath.Join(dir, daemonScopeFile))
		}
	}
}

// generatePyrightScope creates a pyrightconfig.json that limits pyright's analysis
// to the specified paths.
func generatePyrightScope(rootDir string, scopePaths []string) (*ScopeConfig, error) {
	// Normalize scope paths: ensure they use forward slashes and are relative.
	includes := make([]string, 0, len(scopePaths))
	for _, p := range scopePaths {
		p = strings.TrimPrefix(p, rootDir)
		p = strings.TrimPrefix(p, "/")
		p = filepath.ToSlash(p)
		includes = append(includes, p)
	}

	config := map[string]any{
		"include":                   includes,
		"reportMissingImports":      false,
		"reportMissingModuleSource": false,
		"pythonVersion":             "3.11",
		"typeCheckingMode":          "basic",
	}

	return writeScopeConfig(filepath.Join(rootDir, "pyrightconfig.json"), config)
}

// generateTSScope creates a tsconfig.json that limits TypeScript's analysis
// to the specified paths.
func generateTSScope(rootDir string, scopePaths []string) (*ScopeConfig, error) {
	// Normalize scope paths with glob patterns for TypeScript.
	includes := make([]string, 0, len(scopePaths))
	for _, p := range scopePaths {
		p = strings.TrimPrefix(p, rootDir)
		p = strings.TrimPrefix(p, "/")
		p = filepath.ToSlash(p)
		// Add glob suffix if it's a directory path.
		if !strings.Contains(filepath.Base(p), ".") {
			p = p + "/**/*"
		}
		includes = append(includes, p)
	}

	config := map[string]any{
		"compilerOptions": map[string]any{
			"target":       "ES2020",
			"module":       "commonjs",
			"strict":       false,
			"skipLibCheck": true,
		},
		"include": includes,
		"exclude": []string{"node_modules"},
	}

	return writeScopeConfig(filepath.Join(rootDir, "tsconfig.json"), config)
}

// writeScopeConfig writes config to configPath, first moving the user's own
// file, if there is one, to a backup that RemoveScopeConfig restores.
//
// A backup that already exists is never overwritten. An earlier scope that was
// not cleaned up (agent-lsp was killed, or the generated config was changed)
// left it, and it holds the only copy of the user's file.
func writeScopeConfig(configPath string, config map[string]any) (*ScopeConfig, error) {
	undoDaemonScopes(configPath)
	name := filepath.Base(configPath)
	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("scope: failed to marshal %s: %w", name, err)
	}

	backupPath := configPath + ".agent-lsp-backup"
	_, err = os.Lstat(backupPath)
	hasBackup := err == nil
	if err != nil && !os.IsNotExist(err) {
		return nil, fmt.Errorf("scope: failed to check for a backup of %s: %w", name, err)
	}

	// Lstat: a dangling symlink is the user's too, and is backed up as it is.
	if _, err := os.Lstat(configPath); err == nil {
		if !hasBackup {
			if err := os.Rename(configPath, backupPath); err != nil {
				return nil, fmt.Errorf("scope: failed to backup existing %s: %w", name, err)
			}
			hasBackup = true
		} else if !isGeneratedConfig(configPath, data) {
			return nil, fmt.Errorf("scope: both %s and its backup %s exist, and %s was not generated by agent-lsp; keep the one you want as %s and remove the other", configPath, filepath.Base(backupPath), name, name)
		}
	}

	sc := &ScopeConfig{
		GeneratedFiles: []string{configPath},
		BackedUpFiles:  make(map[string]string),
		Content:        data,
	}
	if hasBackup {
		sc.BackedUpFiles[configPath] = backupPath
	}

	if err := os.WriteFile(configPath, data, 0644); err != nil {
		// The file may be half written; put the user's back.
		if hasBackup {
			_ = os.Rename(backupPath, configPath)
		} else {
			_ = os.Remove(configPath)
		}
		return nil, fmt.Errorf("scope: failed to write %s: %w", name, err)
	}

	logging.Log(logging.LevelDebug, fmt.Sprintf("scope: generated %s scoped to %v", name, config["include"]))
	return sc, nil
}

// isGeneratedConfig reports whether the file at path is a scope config, that
// is, whether it differs from generated in its include paths at most.
func isGeneratedConfig(path string, generated []byte) bool {
	data, err := readRegularFile(path)
	if err != nil {
		return false
	}
	var got, want map[string]any
	if json.Unmarshal(data, &got) != nil || json.Unmarshal(generated, &want) != nil {
		return false
	}
	delete(got, "include")
	delete(want, "include")
	return reflect.DeepEqual(got, want)
}

var errNotRegular = errors.New("not a regular file")

// readRegularFile is os.ReadFile for a regular file only. agent-lsp writes
// nothing else, reading a pipe or device could block, and following a symlink
// could lead to overwriting a file outside the workspace.
func readRegularFile(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is %w", path, errNotRegular)
	}
	return os.ReadFile(path)
}
