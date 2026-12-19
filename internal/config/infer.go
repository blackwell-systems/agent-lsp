package config

import (
	"os"
	"path/filepath"
	"strings"
)

// inferWorkspaceRoot walks the directory tree from filePath upward, searching
// for workspace root markers in priority order:
//
//	go.mod        → language "go"
//	gleam.toml    → language "gleam"
//	package.json  → language "typescript"
//	Cargo.toml    → language "rust"
//	pyproject.toml or setup.py → language "python"
//	lakefile.toml or lakefile.lean → language "lean4"
//	cabal.project, stack.yaml or a .cabal file → language "haskell"
//	.git          → language "" (fallback)
//
// Returns ("", "", nil) when no marker is found at or above the file's directory.
// Returns (root, languageID, nil) on success.
// Returns ("", "", err) only for unexpected os.Stat or os.Getwd errors.
// InferWorkspaceRoot is the exported entry point for inferWorkspaceRoot.
// See inferWorkspaceRoot for full documentation.
func InferWorkspaceRoot(filePath string) (root, languageID string, err error) {
	return inferWorkspaceRoot(filePath)
}

func inferWorkspaceRoot(filePath string) (root, languageID string, err error) {
	// Determine the starting directory.
	info, statErr := os.Stat(filePath)
	var dir string
	if statErr == nil && info.IsDir() {
		dir = filePath
	} else {
		dir = filepath.Dir(filePath)
	}

	// Markers checked in priority order; .git is last (fallback).
	type marker struct {
		name string
		lang string
	}
	markers := []marker{
		{"go.mod", "go"},
		{"gleam.toml", "gleam"},
		{"package.json", "typescript"},
		{"Cargo.toml", "rust"},
		{"pyproject.toml", "python"},
		{"setup.py", "python"},
		{"Package.swift", "swift"},
		{"build.zig", "zig"},
		{"build.gradle.kts", "kotlin"},
		{"settings.gradle.kts", "kotlin"},
		{"build.gradle", "java"},
		{"pom.xml", "java"},
		{"build.sbt", "scala"},
		{".terraform.lock.hcl", "terraform"},
		{"lakefile.toml", "lean4"},
		{"lakefile.lean", "lean4"},
		{"cabal.project", "haskell"},
		{"stack.yaml", "haskell"},
		{"*.cabal", "haskell"},
		{"Gemfile", "ruby"},
		{"composer.json", "php"},
		{".git", ""},
	}

	for {
		for _, m := range markers {
			candidate := filepath.Join(dir, m.name)
			if strings.HasPrefix(m.name, "*") {
				// Named after the package, as in mypkg.cabal.
				if found, _ := filepath.Glob(candidate); len(found) > 0 {
					return dir, m.lang, nil
				}
				continue
			}
			_, statErr := os.Stat(candidate)
			if statErr == nil {
				// Marker found.
				return dir, m.lang, nil
			}
			if !os.IsNotExist(statErr) {
				// Unexpected I/O error.
				return "", "", statErr
			}
		}

		// Move to parent directory.
		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached filesystem root with no marker found.
			return "", "", nil
		}
		dir = parent
	}
}
