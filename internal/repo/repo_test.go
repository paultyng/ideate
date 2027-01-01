package repo

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestDeriveName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		origin    string
		canonical string
		want      string
	}{
		{"ssh github", "git@github.com:paultyng/ideate.git", "/tmp/x", "ideate"},
		{"https github", "https://github.com/paultyng/ideate.git", "/tmp/x", "ideate"},
		{"https no .git", "https://github.com/paultyng/ideate", "/tmp/x", "ideate"},
		{"ssh proto", "ssh://git@github.com/paultyng/ideate.git", "/tmp/x", "ideate"},
		{"trailing slash", "https://github.com/paultyng/ideate/", "/tmp/x", "ideate"},
		{"local path origin", "/srv/git/foo.git", "/tmp/x", "foo"},
		{"empty origin falls back", "", "/Users/me/src/github.com/paultyng/ideate", "ideate"},
		{"weird chars get slugified", "https://example.com/My_Project.v2.git", "/tmp/x", "my-project-v2"},
		{"no path origin falls back", "", "/repo-with-CAPS_AND-stuff", "repo-with-caps-and-stuff"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := DeriveName(tc.origin, tc.canonical)
			if got != tc.want {
				t.Errorf("DeriveName(%q, %q) = %q, want %q", tc.origin, tc.canonical, got, tc.want)
			}
		})
	}
}

func TestAddRemoveWorktree(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx := context.Background()
	canonical := setupGitRepo(t)
	worktree := filepath.Join(t.TempDir(), "wt")

	if err := AddWorktree(ctx, canonical, worktree, "feature-1"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	if fi, err := os.Stat(worktree); err != nil || !fi.IsDir() {
		t.Fatalf("worktree dir missing: %v", err)
	}

	branch, err := branchName(ctx, worktree)
	if err != nil {
		t.Fatalf("branchName: %v", err)
	}
	if branch != "feature-1" {
		t.Errorf("branch = %q, want %q", branch, "feature-1")
	}

	if err := RemoveWorktree(ctx, worktree, false); err != nil {
		t.Fatalf("RemoveWorktree clean: %v", err)
	}
	if _, err := os.Stat(worktree); !os.IsNotExist(err) {
		t.Errorf("worktree should be removed; stat err = %v", err)
	}
}

func TestAddWorktreeExistingBranch(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx := context.Background()
	canonical := setupGitRepo(t)

	// Create a branch in canonical first.
	mustGit(t, canonical, "branch", "preexisting")

	worktree := filepath.Join(t.TempDir(), "wt")
	if err := AddWorktree(ctx, canonical, worktree, "preexisting"); err != nil {
		t.Fatalf("AddWorktree on existing branch: %v", err)
	}

	branch, err := branchName(ctx, worktree)
	if err != nil {
		t.Fatalf("branchName: %v", err)
	}
	if branch != "preexisting" {
		t.Errorf("branch = %q, want %q", branch, "preexisting")
	}
}

func TestRemoveWorktreeDirty(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx := context.Background()
	canonical := setupGitRepo(t)
	worktree := filepath.Join(t.TempDir(), "wt")
	if err := AddWorktree(ctx, canonical, worktree, "dirty-test"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}

	// Make the worktree dirty.
	if err := os.WriteFile(filepath.Join(worktree, "extra.txt"), []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, worktree, "add", "extra.txt")

	// Without force: should fail.
	if err := RemoveWorktree(ctx, worktree, false); err == nil {
		t.Errorf("RemoveWorktree without force on dirty worktree should fail")
	}

	// With force: should succeed.
	if err := RemoveWorktree(ctx, worktree, true); err != nil {
		t.Errorf("RemoveWorktree with force on dirty worktree: %v", err)
	}
}

// gitAdmin returns the admin dir named by worktree's .git file.
func gitAdmin(t *testing.T, worktree string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(worktree, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
}

// siblingWorktrees builds A at <ideaA>/repos/x (admin worktrees/x) and B at
// <ideaB>/repos/x (admin worktrees/x<N>) with real git.
func siblingWorktrees(t *testing.T) (canonical, a, b string) {
	t.Helper()
	canonical = setupGitRepo(t)
	a = filepath.Join(t.TempDir(), "repos", "x")
	b = filepath.Join(t.TempDir(), "repos", "x")
	mustGit(t, canonical, "worktree", "add", "--detach", a)
	mustGit(t, canonical, "worktree", "add", "--detach", b)
	if got := gitAdmin(t, a); filepath.Base(got) != "x" {
		t.Fatalf("A admin = %s, want leaf x", got)
	}
	if got := filepath.Base(gitAdmin(t, b)); got == "x" {
		t.Fatalf("B admin = %s, want a name other than the leaf", got)
	}
	return canonical, a, b
}

func gitOK(t *testing.T, dir string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", dir, "status").CombinedOutput(); err != nil {
		t.Errorf("git status in %s: %s: %v", dir, out, err)
	}
}

func assertExists(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should exist: %v", p, err)
		}
	}
}

func TestRemoveWorktreeAdminNameDiffersFromLeaf(t *testing.T) {
	t.Parallel()
	requireGit(t)

	canonical, a, b := siblingWorktrees(t)
	adminB := gitAdmin(t, b)

	if err := RemoveWorktree(context.Background(), b, false); err != nil {
		t.Fatalf("RemoveWorktree(B): %v", err)
	}
	for _, p := range []string{b, adminB} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be gone; stat err = %v", p, err)
		}
	}
	assertExists(t, filepath.Join(canonical, ".git", "worktrees", "x"), a)
	gitOK(t, a)
}

// snapshotGitdirs returns the contents of each existing <dir>/gitdir file.
func snapshotGitdirs(t *testing.T, dirs []string) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, d := range dirs {
		p := filepath.Join(d, "gitdir")
		if data, err := os.ReadFile(p); err == nil {
			out[p] = string(data)
		}
	}
	return out
}

func TestRemoveWorktreeNotOwned(t *testing.T) {
	t.Parallel()
	requireGit(t)

	setup := map[string]func(t *testing.T) (worktree string, keep []string){
		"foreign pointer": func(t *testing.T) (string, []string) {
			canonical, a, b := siblingWorktrees(t)
			adminA := gitAdmin(t, a)
			if err := os.WriteFile(filepath.Join(b, ".git"), []byte("gitdir: "+adminA+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return b, []string{a, adminA, filepath.Join(canonical, ".git", "worktrees", "x")}
		},
		"missing admin": func(t *testing.T) (string, []string) {
			_, _, b := siblingWorktrees(t)
			if err := os.RemoveAll(gitAdmin(t, b)); err != nil {
				t.Fatal(err)
			}
			return b, nil
		},
		".git is a directory": func(t *testing.T) (string, []string) {
			return setupGitRepo(t), nil
		},
		"stale back-pointer": func(t *testing.T) (string, []string) {
			_, _, b := siblingWorktrees(t)
			admin := gitAdmin(t, b)
			gone := filepath.Join(t.TempDir(), "gone", ".git")
			if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(gone+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return b, []string{admin}
		},
		"dangling symlink back-pointer": func(t *testing.T) (string, []string) {
			_, _, b := siblingWorktrees(t)
			admin := gitAdmin(t, b)
			link := filepath.Join(t.TempDir(), "unmounted")
			if err := os.Symlink(filepath.Join(t.TempDir(), "missing"), link); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(filepath.Join(link, ".git")+"\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return b, []string{admin}
		},
		"symlink to sibling": func(t *testing.T) (string, []string) {
			_, a, _ := siblingWorktrees(t)
			link := filepath.Join(t.TempDir(), "link")
			if err := os.Symlink(a, link); err != nil {
				t.Fatal(err)
			}
			return link, []string{a, gitAdmin(t, a), filepath.Join(a, ".git")}
		},
		"bare canonical": func(t *testing.T) (string, []string) {
			bare := filepath.Join(t.TempDir(), "bare.git")
			mustGit(t, setupGitRepo(t), "clone", "--bare", ".", bare)
			wt := filepath.Join(t.TempDir(), "wt")
			mustGit(t, bare, "worktree", "add", "--detach", wt)
			return wt, []string{gitAdmin(t, wt)}
		},
	}
	for name, mk := range setup {
		for _, force := range []bool{false, true} {
			t.Run(name+"/force="+fmt.Sprint(force), func(t *testing.T) {
				t.Parallel()
				wt, keep := mk(t)
				wip := filepath.Join(wt, "wip.txt")
				if err := os.WriteFile(wip, []byte("wip"), 0o644); err != nil {
					t.Fatal(err)
				}
				before := snapshotGitdirs(t, keep)
				err := RemoveWorktree(context.Background(), wt, force)
				if !errors.Is(err, ErrWorktreeNotOwned) {
					t.Fatalf("err = %v, want ErrWorktreeNotOwned", err)
				}
				assertExists(t, append(keep, wt)...)
				if got, err := os.ReadFile(wip); err != nil || string(got) != "wip" {
					t.Errorf("WIP file changed: %q, %v", got, err)
				}
				for p, want := range before {
					if got, err := os.ReadFile(p); err != nil || string(got) != want {
						t.Errorf("%s changed: %q, %v; want %q", p, got, err, want)
					}
				}
			})
		}
	}
}

func TestRemoveWorktreeMovedWorktreeAndLeftoverCopy(t *testing.T) {
	t.Parallel()
	requireGit(t)

	// B moved with a plain rename (stale back-pointer, never repaired); a
	// leftover copy C still names the same admin.
	_, _, b := siblingWorktrees(t)
	admin := gitAdmin(t, b)
	live := filepath.Join(t.TempDir(), "live")
	if err := os.Rename(b, live); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(live, "wip.txt"), []byte("wip"), 0o644); err != nil {
		t.Fatal(err)
	}
	copyDir := filepath.Join(t.TempDir(), "copy")
	if err := os.MkdirAll(copyDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(copyDir, ".git"), []byte("gitdir: "+admin+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	err := RemoveWorktree(context.Background(), copyDir, true)
	if !errors.Is(err, ErrWorktreeNotOwned) {
		t.Fatalf("err = %v, want ErrWorktreeNotOwned", err)
	}
	assertExists(t, admin, copyDir)
	gitOK(t, live)
	if got, err := os.ReadFile(filepath.Join(live, "wip.txt")); err != nil || string(got) != "wip" {
		t.Errorf("WIP changed: %q, %v", got, err)
	}
}

func TestAddWorktreeConcurrentSameLeaf(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx := context.Background()
	canonical := setupGitRepo(t)
	const n = 8
	paths := make([]string, n)
	errs := make(chan error, n)
	for i := range paths {
		paths[i] = filepath.Join(t.TempDir(), "repos", "x")
		go func(i int) { errs <- AddWorktree(ctx, canonical, paths[i], fmt.Sprintf("b%d", i)) }(i)
	}
	for range paths {
		if err := <-errs; err != nil {
			t.Errorf("AddWorktree: %v", err)
		}
	}
	seen := map[string]bool{}
	for _, p := range paths {
		admin, err := WorktreeAdmin(p)
		if err != nil {
			t.Errorf("WorktreeAdmin(%s): %v", p, err)
			continue
		}
		if seen[admin] {
			t.Errorf("admin %s shared by two worktrees", admin)
		}
		seen[admin] = true
	}
}

func TestAddWorktreeLeafCollision(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx := context.Background()
	canonical, a, b := siblingWorktrees(t)
	if err := RemoveWorktree(ctx, b, true); err != nil {
		t.Fatal(err)
	}
	// Admin "x" is still A's; x1 was just freed. Rebuild at the same leaf.
	if err := AddWorktree(ctx, canonical, b, "rebuilt"); err != nil {
		t.Fatalf("AddWorktree with colliding leaf: %v", err)
	}
	if got := filepath.Base(gitAdmin(t, b)); got == "x" {
		t.Errorf("new admin = %q, must not reuse A's name", got)
	}
	gitOK(t, a)
	gitOK(t, b)
}

func TestRemoveWorktreeRelativeGitdir(t *testing.T) {
	t.Parallel()
	requireGit(t)

	_, _, b := siblingWorktrees(t)
	admin := gitAdmin(t, b)
	relAdmin, err := filepath.Rel(b, admin)
	if err != nil {
		t.Fatal(err)
	}
	relBack, err := filepath.Rel(admin, filepath.Join(b, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(b, ".git"), []byte("gitdir: "+relAdmin+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(relBack+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := RemoveWorktree(context.Background(), b, false); err != nil {
		t.Fatalf("RemoveWorktree with relative paths: %v", err)
	}
	if _, err := os.Stat(admin); !os.IsNotExist(err) {
		t.Errorf("admin should be gone; stat err = %v", err)
	}
}

func TestStatus(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx := context.Background()
	canonical := setupGitRepo(t)
	worktree := filepath.Join(t.TempDir(), "wt")
	if err := AddWorktree(ctx, canonical, worktree, "status-test"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}

	// Clean.
	s, err := ReadStatus(ctx, worktree)
	if err != nil {
		t.Fatalf("Status clean: %v", err)
	}
	if s.Branch != "status-test" {
		t.Errorf("clean: branch = %q, want %q", s.Branch, "status-test")
	}
	if s.Dirty {
		t.Error("clean: Dirty should be false")
	}
	if s.Ahead != 0 || s.Behind != 0 {
		t.Errorf("clean (no upstream): ahead/behind = %d/%d, want 0/0", s.Ahead, s.Behind)
	}

	// Dirty (untracked).
	if err := os.WriteFile(filepath.Join(worktree, "new.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err = ReadStatus(ctx, worktree)
	if err != nil {
		t.Fatalf("ReadStatus dirty: %v", err)
	}
	if !s.Dirty {
		t.Error("dirty: Dirty should be true after writing untracked file")
	}
}

func TestCanonical(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx := context.Background()
	canonical := setupGitRepo(t)
	worktree := filepath.Join(t.TempDir(), "wt")
	if err := AddWorktree(ctx, canonical, worktree, "canonical-test"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}

	got, err := Canonical(ctx, worktree)
	if err != nil {
		t.Fatalf("Canonical: %v", err)
	}
	wantAbs, _ := filepath.Abs(canonical)
	wantAbs = filepath.Clean(wantAbs)
	if real, err := filepath.EvalSymlinks(got); err == nil {
		got = real
	}
	if real, err := filepath.EvalSymlinks(wantAbs); err == nil {
		wantAbs = real
	}
	if got != wantAbs {
		t.Errorf("Canonical = %q, want %q", got, wantAbs)
	}
}

func TestOriginURL(t *testing.T) {
	t.Parallel()
	requireGit(t)

	ctx := context.Background()
	canonical := setupGitRepo(t)

	// No origin yet.
	url, err := OriginURL(ctx, canonical)
	if err != nil {
		t.Fatalf("OriginURL no origin: %v", err)
	}
	if url != "" {
		t.Errorf("OriginURL with no origin = %q, want empty", url)
	}

	// Add an origin.
	mustGit(t, canonical, "remote", "add", "origin", "https://github.com/example/repo.git")
	url, err = OriginURL(ctx, canonical)
	if err != nil {
		t.Fatalf("OriginURL: %v", err)
	}
	if url != "https://github.com/example/repo.git" {
		t.Errorf("OriginURL = %q, want the configured URL", url)
	}
}

// setupGitRepo initializes a git repo in a fresh temp dir with one commit on
// `main`. Returns the absolute repo path.
func setupGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"config", "commit.gpgsign", "false"},
		// Detached auto-maintenance prunes go-git's half-written worktree admin dirs.
		{"config", "maintenance.auto", "false"},
	} {
		mustGit(t, dir, args...)
	}
	if err := os.WriteFile(filepath.Join(dir, "README"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	mustGit(t, dir, "add", ".")
	mustGit(t, dir, "commit", "-m", "initial")
	return dir
}

func mustGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %s: %s: %v", strings.Join(args, " "), out, err)
	}
}

func requireGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not available")
	}
}

// writeFile creates path (and parents) under dir.
func writeFile(t *testing.T, dir, rel, body string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newLinkedWorktree returns a canonical repo and a linked worktree of it.
func newLinkedWorktree(t *testing.T) (canonical, worktree string) {
	t.Helper()
	canonical = setupGitRepo(t)
	worktree = filepath.Join(t.TempDir(), "wt")
	if err := AddWorktree(context.Background(), canonical, worktree, "ignore-test"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	return canonical, worktree
}

func assertDirty(t *testing.T, worktree string, want bool) {
	t.Helper()
	s, err := ReadStatus(context.Background(), worktree)
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	if s.Dirty != want {
		t.Errorf("Dirty = %v, want %v", s.Dirty, want)
	}
}

// Invariant: a file matched by any ignore source git honors never makes a
// worktree dirty. These tests do not run in parallel: the global-config
// cases set HOME and XDG_CONFIG_HOME.
func TestStatus_IgnoreSources(t *testing.T) {
	requireGit(t)

	// isolate keeps the host's ~/.gitconfig and XDG config out of the test.
	isolate := func(t *testing.T) (home, xdg string) {
		t.Helper()
		home, xdg = t.TempDir(), t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("XDG_CONFIG_HOME", xdg)
		t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
		return home, xdg
	}

	cases := []struct {
		name  string
		setup func(t *testing.T, canonical, worktree, home, xdg string)
	}{
		{"worktree .gitignore", func(t *testing.T, _, wt, _, _ string) {
			writeFile(t, wt, ".gitignore", ".plans/\n")
			mustGit(t, wt, "add", ".gitignore")
			mustGit(t, wt, "commit", "-m", "ignore")
		}},
		{"canonical info/exclude shared by linked worktree", func(t *testing.T, c, _, _, _ string) {
			writeFile(t, c, ".git/info/exclude", ".plans/\n")
		}},
		{"core.excludesFile in ~/.gitconfig", func(t *testing.T, _, _, home, _ string) {
			writeFile(t, home, "global_ignore", ".plans/\n")
			writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = ~/global_ignore\n")
		}},
		{"default XDG ignore file", func(t *testing.T, _, _, _, xdg string) {
			writeFile(t, xdg, "git/ignore", ".plans/\n")
		}},
		{"core.excludesFile in repo config", func(t *testing.T, c, _, home, _ string) {
			writeFile(t, home, "local_ignore", ".plans/\n")
			mustGit(t, c, "config", "core.excludesFile", filepath.Join(home, "local_ignore"))
		}},
		{"nested .gitignore", func(t *testing.T, _, wt, _, _ string) {
			writeFile(t, wt, "sub/.gitignore", "x.md\n")
			mustGit(t, wt, "add", "sub/.gitignore")
			mustGit(t, wt, "commit", "-m", "nested ignore")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home, xdg := isolate(t)
			canonical, wt := newLinkedWorktree(t)
			tc.setup(t, canonical, wt, home, xdg)

			rel := ".plans/x.md"
			if tc.name == "nested .gitignore" {
				rel = "sub/x.md"
			}
			writeFile(t, wt, rel, "ignored")
			assertDirty(t, wt, false)

			// An untracked non-ignored file in the same worktree is still dirty.
			writeFile(t, wt, "real.txt", "work")
			assertDirty(t, wt, true)
		})
	}
}

func TestStatus_DirtyClasses(t *testing.T) {
	requireGit(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	t.Run("tracked modification", func(t *testing.T) {
		_, wt := newLinkedWorktree(t)
		writeFile(t, wt, "README", "changed")
		assertDirty(t, wt, true)
	})
	t.Run("staged new file", func(t *testing.T) {
		_, wt := newLinkedWorktree(t)
		writeFile(t, wt, "new.txt", "x")
		mustGit(t, wt, "add", "new.txt")
		assertDirty(t, wt, true)
	})
	t.Run("untracked file in untracked dir", func(t *testing.T) {
		_, wt := newLinkedWorktree(t)
		writeFile(t, wt, "dir/deep/new.txt", "x")
		assertDirty(t, wt, true)
	})
	t.Run("clean", func(t *testing.T) {
		_, wt := newLinkedWorktree(t)
		assertDirty(t, wt, false)
	})
	t.Run("negation re-includes file under a global ignore", func(t *testing.T) {
		home := os.Getenv("HOME")
		writeFile(t, home, "g", "*.log\n")
		writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = ~/g\n")
		_, wt := newLinkedWorktree(t)
		writeFile(t, wt, ".gitignore", "!keep.log\n")
		mustGit(t, wt, "add", ".gitignore")
		mustGit(t, wt, "commit", "-m", "negate")
		writeFile(t, wt, "other.log", "ignored")
		assertDirty(t, wt, false)
		writeFile(t, wt, "keep.log", "must count")
		assertDirty(t, wt, true)
	})
	t.Run("tracked edit alongside an ignored dir", func(t *testing.T) {
		canonical, wt := newLinkedWorktree(t)
		writeFile(t, canonical, ".git/info/exclude", ".plans/\n")
		writeFile(t, wt, ".plans/x.md", "ignored")
		writeFile(t, wt, "README", "changed")
		assertDirty(t, wt, true)
	})
}

// Regression: DirPatterns appended ".gitignore" into the shared path slice,
// so the first file per subdir was matched as "<dir>/.gitignore".
func TestStatus_PathSliceNotAliased(t *testing.T) {
	requireGit(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	t.Run("dotfile pattern must not hide src/work.go", func(t *testing.T) {
		c, wt := newLinkedWorktree(t)
		writeFile(t, c, ".git/info/exclude", ".*\n")
		writeFile(t, wt, "src/work.go", "work")
		assertDirty(t, wt, true)
	})
	t.Run("ignored file in subdir reads clean", func(t *testing.T) {
		c, wt := newLinkedWorktree(t)
		writeFile(t, c, ".git/info/exclude", "*.log\n")
		writeFile(t, wt, "logs/a.log", "x")
		assertDirty(t, wt, false)
	})
}

// Invariant: when ignore evaluation fails, report dirty.
func TestStatus_IgnoreEvaluationFailureIsDirty(t *testing.T) {
	requireGit(t)
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")

	t.Run("oversized info/exclude line", func(t *testing.T) {
		c, wt := newLinkedWorktree(t)
		writeFile(t, c, ".git/info/exclude", strings.Repeat("a", 70*1024)+"\n")
		writeFile(t, wt, ".plans/x.md", "x")
		assertDirty(t, wt, true)
	})
	t.Run("unreadable nested .gitignore", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root ignores file modes")
		}
		_, wt := newLinkedWorktree(t)
		writeFile(t, wt, "sub/.gitignore", "x.md\n")
		if err := os.Chmod(filepath.Join(wt, "sub", ".gitignore"), 0); err != nil {
			t.Fatal(err)
		}
		writeFile(t, wt, "sub/x.md", "x")
		s, err := ReadStatus(context.Background(), wt)
		if err == nil && !s.Dirty {
			t.Error("unreadable .gitignore must read dirty or return an error")
		}
	})
}

// Invariant: when git's core.excludesFile resolution is not reproducible
// here, no global patterns apply (fail toward dirty).
func TestStatus_GlobalExcludesUnresolvable(t *testing.T) {
	requireGit(t)

	cases := []struct {
		name  string
		setup func(t *testing.T, canonical, home string)
	}{
		{"include in global config", func(t *testing.T, _, home string) {
			writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = ~/g\n[include]\n\tpath = ~/other\n")
		}},
		{"includeIf in global config", func(t *testing.T, _, home string) {
			writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = ~/g\n[includeIf \"gitdir:/\"]\n\tpath = ~/other\n")
		}},
		{"empty excludesFile in repo config", func(t *testing.T, c, home string) {
			writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = ~/g\n")
			mustGit(t, c, "config", "core.excludesFile", "")
		}},
		{"extensions.worktreeConfig", func(t *testing.T, c, home string) {
			writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = ~/g\n")
			mustGit(t, c, "config", "extensions.worktreeConfig", "true")
		}},
		{"GIT_CONFIG_GLOBAL set", func(t *testing.T, _, home string) {
			writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = ~/g\n")
			writeFile(t, home, "alt", "[core]\n\texcludesFile = ~/g\n")
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, "alt"))
		}},
		{"GIT_CONFIG_COUNT set", func(t *testing.T, _, home string) {
			writeFile(t, home, ".gitconfig", "[core]\n\texcludesFile = ~/g\n")
			t.Setenv("GIT_CONFIG_COUNT", "1")
			t.Setenv("GIT_CONFIG_KEY_0", "core.excludesFile")
			t.Setenv("GIT_CONFIG_VALUE_0", "")
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			t.Setenv("HOME", home)
			t.Setenv("XDG_CONFIG_HOME", t.TempDir())
			t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
			writeFile(t, home, "g", ".plans/\n")
			c, wt := newLinkedWorktree(t)
			tc.setup(t, c, home)
			writeFile(t, wt, ".plans/x.md", "x")
			assertDirty(t, wt, true)
		})
	}
}
