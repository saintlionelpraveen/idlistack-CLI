// Package app provides a file-system abstraction for project scanning.
// Inspired by Railpack's app.App — instead of calling os.Stat() everywhere,
// providers use a clean API: HasFile(), ReadJSON(), FindFiles(), etc.
package app

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// App represents a scanned project directory, pre-indexed for fast lookups.
type App struct {
	Source string          // Absolute path to project root
	files  map[string]bool // Pre-scanned file index (relative paths → true)
	dirs   map[string]bool // Pre-scanned directory index
}

var skipScanDirs = map[string]bool{
	"node_modules": true, ".git": true, ".venv": true, "venv": true,
	".idlistack": true, "__pycache__": true, ".next": true,
	"target": true, ".cargo": true, ".gradle": true,
	"dist": true, "build": true, "vendor": true,
	".pnpm-store": true,
}

// NewApp scans the project directory and builds an index of all files.
// It skips common ignore directories (node_modules, .git, .venv, etc.)
func NewApp(source string) (*App, error) {
	absSource, err := filepath.Abs(source)
	if err != nil {
		return nil, err
	}

	app := &App{
		Source: absSource,
		files:  make(map[string]bool),
		dirs:   make(map[string]bool),
	}

	err = filepath.WalkDir(absSource, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}

		rel, _ := filepath.Rel(absSource, path)
		if rel == "." {
			return nil
		}

		if d.IsDir() {
			if skipScanDirs[d.Name()] {
				return filepath.SkipDir
			}
			app.dirs[rel] = true
			return nil
		}

		app.files[rel] = true
		return nil
	})

	return app, err
}

// HasFile checks if a file exists in the project (relative path).
func (a *App) HasFile(name string) bool {
	if a.files[name] {
		return true
	}
	// Fallback for symlinks or unscanned files
	info, err := os.Stat(filepath.Join(a.Source, name))
	return err == nil && !info.IsDir()
}

// HasDir checks if a directory exists in the project (relative path).
func (a *App) HasDir(name string) bool {
	return a.dirs[name]
}

// ReadFile reads a file's content from the project directory.
func (a *App) ReadFile(name string) ([]byte, error) {
	return os.ReadFile(filepath.Join(a.Source, name))
}

// ReadJSON reads a JSON file and unmarshals it into the given struct.
func (a *App) ReadJSON(name string, v any) error {
	data, err := a.ReadFile(name)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, v)
}
