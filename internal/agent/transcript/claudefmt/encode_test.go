package claudefmt

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEncodeProjectDir(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, in, want string }{
		{"plain", "/Users/paul/ideas/foo", "-Users-paul-ideas-foo"},
		{"dotted home", "/Users/a.b/x", "-Users-a-b-x"},
		{"underscore", "/tmp/my_ideas/x", "-tmp-my-ideas-x"},
		{"space", "/Users/a b/x", "-Users-a-b-x"},
		{"existing dash", "/a-b/c", "-a-b-c"},
		{"non-ASCII BMP", "/Users/josé/x", "-Users-jos--x"},
		{"non-ASCII astral", "/Users/a😀/x", "-Users-a---x"},
		{"digits and case", "/A1/b2", "-A1-b2"},
		{"empty", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := EncodeProjectDir(tt.in); got != tt.want {
				t.Errorf("EncodeProjectDir(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestEncodeProjectDir_OnlyAlnumAndDash(t *testing.T) {
	t.Parallel()
	got := EncodeProjectDir("/we!rd/\t\n/ü/x.y_z")
	for _, c := range got {
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '-' {
			t.Fatalf("unexpected %q in %q", c, got)
		}
	}
}

func TestProjectDirCandidates(t *testing.T) {
	t.Parallel()
	real := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	resolved, err := filepath.EvalSymlinks(real)
	if err != nil {
		t.Fatal(err)
	}
	// Nonexistent leaf under a symlinked parent still resolves the parent.
	got := ProjectDirCandidates(filepath.Join(link, "gone"))
	if got[0] != EncodeProjectDir(filepath.Join(link, "gone")) || got[1] != EncodeProjectDir(filepath.Join(resolved, "gone")) {
		t.Errorf("candidates = %v", got)
	}
	plain := ProjectDirCandidates(filepath.Join(resolved, "x"))
	if plain[0] != plain[1] {
		t.Errorf("no symlink: candidates differ: %v", plain)
	}
}
