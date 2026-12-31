package app

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

// testRoot holds per-run temp state shared across tests.
var testRoot string

// Tests that don't set their own dirs must never fall back to real user data.
func TestMain(m *testing.M) {
	root, err := os.MkdirTemp("", "ideate-app-test")
	if err != nil {
		fmt.Fprintln(os.Stderr, "creating temp dir:", err)
		os.Exit(1)
	}
	for _, env := range []string{"IDEATE_IDEAS_DIR", "IDEATE_CONFIG_DIR", "IDEATE_CLAUDE_PROJECTS_DIR"} {
		dir, err := os.MkdirTemp(root, "d")
		if err == nil {
			err = os.Setenv(env, dir)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, "setting", env+":", err)
			os.Exit(1)
		}
	}
	if err := os.Setenv("IDEATE_CLAUDE_CONFIG_FILE", filepath.Join(root, "claude.json")); err != nil {
		fmt.Fprintln(os.Stderr, "setting IDEATE_CLAUDE_CONFIG_FILE:", err)
		os.Exit(1)
	}
	testRoot = root
	code := m.Run()
	_ = os.RemoveAll(root)
	os.Exit(code)
}
