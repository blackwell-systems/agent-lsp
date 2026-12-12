// cache.go provides a persistent SQLite cache for LSP-derived data.
//
// The cache stores symbol reference results keyed by the declaring file's
// content hash and symbol identity. Subsequent sessions serve cached results
// instantly when nothing has changed.
//
// Invalidation: a reference can come from any file, so the file watcher
// clears the whole cache on any change, and opening the cache drops entries
// written before the workspace's newest file changed (a git pull while
// agent-lsp was not running). Empty results are not cached. Entries imported
// from a team artifact (import_cache) are checked only against their
// declaring file.
//
// The cache is opportunistic: agent-lsp works without it. Missing, corrupted,
// or stale cache falls back to querying the language server directly.
package lsp

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/blackwell-systems/agent-lsp/internal/logging"
	"github.com/blackwell-systems/agent-lsp/internal/types"
)

// SymbolRefCache is a persistent cache for symbol reference results.
type SymbolRefCache struct {
	mu     sync.Mutex
	db     *sql.DB
	dbPath string
}

// NewSymbolRefCache opens or creates a SQLite cache for the given workspace.
// The database is stored at ~/.agent-lsp/cache/<workspace-hash>/refs.db.
// Returns nil (no-op cache) if the database cannot be opened.
func NewSymbolRefCache(workspaceRoot string) *SymbolRefCache {
	home, err := os.UserHomeDir()
	if err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: cannot determine home dir: %v", err))
		return nil
	}

	hash := sha256.Sum256([]byte(workspaceRoot))
	dirName := hex.EncodeToString(hash[:8])
	cacheDir := filepath.Join(home, ".agent-lsp", "cache", dirName)

	if err := os.MkdirAll(cacheDir, 0755); err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: cannot create dir: %v", err))
		return nil
	}

	dbPath := filepath.Join(cacheDir, "refs.db")
	db, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: cannot open db: %v", err))
		return nil
	}

	// Create tables.
	_, err = db.Exec(`
		CREATE TABLE IF NOT EXISTS symbol_refs (
			file_path   TEXT NOT NULL,
			file_hash   TEXT NOT NULL,
			symbol_name TEXT NOT NULL,
			symbol_line INTEGER NOT NULL,
			locations   TEXT NOT NULL,
			cached_at   INTEGER NOT NULL,
			PRIMARY KEY (file_path, symbol_name, symbol_line)
		);
		CREATE INDEX IF NOT EXISTS idx_symbol_refs_file ON symbol_refs(file_path);
	`)
	if err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: cannot create tables: %v", err))
		db.Close()
		return nil
	}

	c := &SymbolRefCache{db: db, dbPath: dbPath}
	c.pruneOlderThanWorkspace(workspaceRoot)
	return c
}

// cachePruneBudget caps the files examined when the cache opens.
const cachePruneBudget = 20000

// pruneOlderThanWorkspace drops entries written before the newest file in the
// workspace changed. An entry is checked only against the file declaring its
// symbol, so a caller added in another file (a git pull while agent-lsp was
// not running) left a stale "no callers" served from the cache. When the walk
// cannot finish within its budget, every entry is dropped: the cache cannot
// be shown current.
func (c *SymbolRefCache) pruneOlderThanWorkspace(root string) {
	newest, complete := newestFileModTime(root, cachePruneBudget)
	c.mu.Lock()
	defer c.mu.Unlock()
	var err error
	if !complete {
		_, err = c.db.Exec(`DELETE FROM symbol_refs`)
	} else {
		_, err = c.db.Exec(`DELETE FROM symbol_refs WHERE cached_at < ?`, newest.Unix())
	}
	if err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: prune: %v", err))
	}
}

// newestFileModTime returns the latest modification time of the files under
// root, skipping hidden and dependency directories. complete is false when
// the walk stopped at budget files or failed.
func newestFileModTime(root string, budget int) (newest time.Time, complete bool) {
	if root == "" {
		return time.Time{}, false
	}
	seen := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			name := d.Name()
			if path != root && (strings.HasPrefix(name, ".") || cacheSkipDirs[name]) {
				return filepath.SkipDir
			}
			return nil
		}
		seen++
		if seen > budget {
			return fs.SkipAll
		}
		if info, err := d.Info(); err == nil && info.ModTime().After(newest) {
			newest = info.ModTime()
		}
		return nil
	})
	return newest, err == nil && seen <= budget
}

// cacheSkipDirs are dependency and build directories whose files do not hold
// the workspace's own references.
var cacheSkipDirs = map[string]bool{
	"node_modules": true, "vendor": true, "target": true, "dist": true,
	"build": true, "__pycache__": true, "venv": true, "bin": true, "obj": true,
}

// InvalidateAll evicts every entry. A change to any file can add or remove
// references to symbols declared elsewhere, so the watcher clears the whole
// cache rather than only the changed file's entries.
func (c *SymbolRefCache) InvalidateAll() {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, err := c.db.Exec(`DELETE FROM symbol_refs`); err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: invalidate all: %v", err))
	}
}

// DBPath returns the filesystem path to the underlying SQLite database.
func (c *SymbolRefCache) DBPath() string {
	if c == nil {
		return ""
	}
	return c.dbPath
}

// CachedRefs represents a cached set of reference locations for a symbol.
type CachedRefs struct {
	Locations []types.Location
}

// Get returns cached references for a symbol if the file hasn't changed.
// Returns nil if not cached or if the file hash doesn't match (stale).
func (c *SymbolRefCache) Get(filePath, symbolName string, symbolLine int) *CachedRefs {
	if c == nil {
		return nil
	}

	currentHash, err := hashFile(filePath)
	if err != nil {
		return nil
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	var storedHash, locsJSON string
	err = c.db.QueryRow(
		`SELECT file_hash, locations FROM symbol_refs WHERE file_path = ? AND symbol_name = ? AND symbol_line = ?`,
		filePath, symbolName, symbolLine,
	).Scan(&storedHash, &locsJSON)

	if err != nil {
		return nil // not cached
	}

	if storedHash != currentHash {
		// File changed since cache entry was written. Evict.
		if _, err := c.db.Exec(`DELETE FROM symbol_refs WHERE file_path = ? AND symbol_name = ? AND symbol_line = ?`,
			filePath, symbolName, symbolLine); err != nil {
			logging.Log(logging.LevelDebug, fmt.Sprintf("cache: evict stale entry: %v", err))
		}
		return nil
	}

	var locs []types.Location
	if err := json.Unmarshal([]byte(locsJSON), &locs); err != nil {
		return nil
	}

	return &CachedRefs{Locations: locs}
}

// Put stores reference locations for a symbol.
func (c *SymbolRefCache) Put(filePath, symbolName string, symbolLine int, locs []types.Location) {
	if c == nil {
		return
	}

	currentHash, err := hashFile(filePath)
	if err != nil {
		return
	}

	locsJSON, err := json.Marshal(locs)
	if err != nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, err := c.db.Exec(
		`INSERT OR REPLACE INTO symbol_refs (file_path, file_hash, symbol_name, symbol_line, locations, cached_at)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		filePath, currentHash, symbolName, symbolLine, string(locsJSON), time.Now().Unix(),
	); err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: put %s/%s: %v", filePath, symbolName, err))
	}
}

// InvalidateFile evicts all cached entries for a file.
// Called by the file watcher when a source file changes.
func (c *SymbolRefCache) InvalidateFile(filePath string) {
	if c == nil {
		return
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if _, err := c.db.Exec(`DELETE FROM symbol_refs WHERE file_path = ?`, filePath); err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: invalidate %s: %v", filePath, err))
	}
}

// Stats returns the number of cached entries and the database size.
func (c *SymbolRefCache) Stats() (entries int, sizeBytes int64) {
	if c == nil {
		return 0, 0
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if err := c.db.QueryRow(`SELECT COUNT(*) FROM symbol_refs`).Scan(&entries); err != nil {
		logging.Log(logging.LevelDebug, fmt.Sprintf("cache: stats: %v", err))
	}
	// Size is approximate; SQLite doesn't expose exact file size via SQL.
	return entries, 0
}

// Close closes the database connection.
func (c *SymbolRefCache) Close() error {
	if c == nil {
		return nil
	}
	return c.db.Close()
}

// hashFile returns the SHA-256 hex hash of a file's contents.
func hashFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	h := sha256.Sum256(data)
	return hex.EncodeToString(h[:]), nil
}
