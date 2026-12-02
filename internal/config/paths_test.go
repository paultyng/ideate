package config

import (
	"path/filepath"
	"testing"
)

func TestDefaultDirsRespectEnv(t *testing.T) {
	cases := []struct {
		env string
		fn  func() string
	}{
		{"IDEATE_IDEAS_DIR", DefaultIdeasDir},
		{"IDEATE_CONFIG_DIR", DefaultConfigDir},
		{"IDEATE_CLAUDE_PROJECTS_DIR", DefaultClaudeProjectsDir},
		{"IDEATE_CLAUDE_CONFIG_FILE", DefaultClaudeConfigFile},
	}
	for _, c := range cases {
		t.Run(c.env, func(t *testing.T) {
			want := filepath.Join(t.TempDir(), "x")
			t.Setenv(c.env, want)
			if got := c.fn(); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
}
