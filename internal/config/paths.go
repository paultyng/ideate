package config

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// isolatedDir returns a throwaway dir for bindings builds (which run the app
// on the build machine) and panics under go test, so neither touches real
// user data when the env var is unset.
func isolatedDir(envVar, name string) (string, bool) {
	if bindingsBuild {
		return filepath.Join(os.TempDir(), "ideate-bindings", name), true
	}
	if testing.Testing() {
		panic(envVar + " must be set in tests")
	}
	return "", false
}

// DefaultIdeasDir returns the directory for storing ideas.
// Respects IDEATE_IDEAS_DIR env var for dev/test isolation.
func DefaultIdeasDir() string {
	if dir := os.Getenv("IDEATE_IDEAS_DIR"); dir != "" {
		return dir
	}
	if dir, ok := isolatedDir("IDEATE_IDEAS_DIR", "ideas"); ok {
		return dir
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Documents", "Ideate")
}

// DefaultConfigDir returns the per-user directory for app config and persistent
// state (reviews, window state, pending operations, session manifests).
// Respects IDEATE_CONFIG_DIR env var for dev/test isolation.
func DefaultConfigDir() string {
	if dir := os.Getenv("IDEATE_CONFIG_DIR"); dir != "" {
		return dir
	}
	if dir, ok := isolatedDir("IDEATE_CONFIG_DIR", "config"); ok {
		return dir
	}
	switch runtime.GOOS {
	case "darwin":
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, "Library", "Application Support", "ideate")
	case "linux":
		if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
			return filepath.Join(xdg, "ideate")
		}
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, ".config", "ideate")
	default:
		home, err := os.UserHomeDir()
		if err != nil {
			return ""
		}
		return filepath.Join(home, ".ideate")
	}
}

// ReviewsDir returns the directory for review records, derived from configDir.
// All review kinds (diff, markdown) live here keyed by review ID.
func ReviewsDir(configDir string) string {
	return filepath.Join(configDir, "reviews")
}

// LogsDir returns the directory where slog output is tee'd to disk so
// production crashes/errors are recoverable. Dock-launched .app bundles
// have no visible stderr; this gives users a file to attach to bug
// reports.
func LogsDir(configDir string) string {
	return filepath.Join(configDir, "logs")
}

// DefaultClaudeProjectsDir returns the directory where Claude Code stores
// per-session JSONL transcripts. Respects IDEATE_CLAUDE_PROJECTS_DIR for
// dev/test isolation.
func DefaultClaudeProjectsDir() string {
	if dir := os.Getenv("IDEATE_CLAUDE_PROJECTS_DIR"); dir != "" {
		return dir
	}
	if dir, ok := isolatedDir("IDEATE_CLAUDE_PROJECTS_DIR", "claude-projects"); ok {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude", "projects")
}

// DefaultClaudeConfigFile returns the path of Claude Code's user config file
// (~/.claude.json), which holds per-project trust state. Respects
// IDEATE_CLAUDE_CONFIG_FILE for dev/test isolation.
func DefaultClaudeConfigFile() string {
	if f := os.Getenv("IDEATE_CLAUDE_CONFIG_FILE"); f != "" {
		return f
	}
	if dir, ok := isolatedDir("IDEATE_CLAUDE_CONFIG_FILE", "claude.json"); ok {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".claude.json")
}
