package store

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paultyng/ideate/internal/model"
	"github.com/paultyng/ideate/internal/repo"
)

func TestRenameIdea_BasicAndWorkingDirRewrite(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newTestStore(t)

	idea := &model.Idea{Name: "Old Name", Status: model.StatusActive}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	oldSlug := idea.Slug

	// Two sessions: one inside the idea tree (under repos/foo) — should
	// have its WorkingDir prefix-translated; one outside — should be
	// rehomed to the new idea root.
	insideWD := filepath.Join(s.ideaDir(oldSlug), "repos", "foo")
	outsideWD := t.TempDir()
	insideUUID := "inside-uuid"
	outsideUUID := "outside-uuid"
	if err := s.WriteSession(ctx, oldSlug, insideUUID, model.AgentSession{
		UUID:       insideUUID,
		Status:     model.SessionStatusCompleted,
		WorkingDir: insideWD,
	}); err != nil {
		t.Fatalf("WriteSession inside: %v", err)
	}
	if err := s.WriteSession(ctx, oldSlug, outsideUUID, model.AgentSession{
		UUID:       outsideUUID,
		Status:     model.SessionStatusCompleted,
		WorkingDir: outsideWD,
	}); err != nil {
		t.Fatalf("WriteSession outside: %v", err)
	}

	res, err := s.RenameIdea(ctx, oldSlug, "renamed-slug")
	if err != nil {
		t.Fatalf("RenameIdea: %v", err)
	}
	if res.NewSlug != "renamed-slug" || res.OldSlug != oldSlug {
		t.Errorf("result slugs = %+v", res)
	}
	if res.SessionsRewired != 2 {
		t.Errorf("SessionsRewired = %d, want 2", res.SessionsRewired)
	}
	if len(res.WorkingDirMoves) != 2 {
		t.Errorf("WorkingDirMoves = %d, want 2", len(res.WorkingDirMoves))
	}

	// Verify dir was renamed and old gone.
	if _, err := os.Stat(s.ideaDir("renamed-slug")); err != nil {
		t.Fatalf("new dir not present: %v", err)
	}
	if _, err := os.Stat(s.ideaDir(oldSlug)); !os.IsNotExist(err) {
		t.Errorf("old dir still present: %v", err)
	}

	// Inside-tree WorkingDir: prefix translated.
	got, err := s.ReadSession(ctx, "renamed-slug", insideUUID)
	if err != nil {
		t.Fatalf("ReadSession inside: %v", err)
	}
	wantInside := filepath.Join(s.ideaDir("renamed-slug"), "repos", "foo")
	if got.WorkingDir != wantInside {
		t.Errorf("inside WorkingDir = %q, want %q", got.WorkingDir, wantInside)
	}

	// Outside-tree WorkingDir: rehomed to new idea root.
	got, err = s.ReadSession(ctx, "renamed-slug", outsideUUID)
	if err != nil {
		t.Fatalf("ReadSession outside: %v", err)
	}
	if got.WorkingDir != s.ideaDir("renamed-slug") {
		t.Errorf("outside WorkingDir = %q, want %q (rehomed)", got.WorkingDir, s.ideaDir("renamed-slug"))
	}

	// History event recorded under the new slug.
	hist, err := s.ReadHistory(ctx, "renamed-slug")
	if err != nil {
		t.Fatalf("ReadHistory: %v", err)
	}
	hasRenameEvent := false
	for _, h := range hist {
		if h.Event == "renamed" {
			hasRenameEvent = true
			if h.Fields["old_slug"] != oldSlug || h.Fields["new_slug"] != "renamed-slug" {
				t.Errorf("rename history fields = %+v", h.Fields)
			}
		}
	}
	if !hasRenameEvent {
		t.Errorf("no renamed history event under new slug")
	}
}

func TestRenameIdea_RefusesOnRunningSession(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newTestStore(t)

	idea := &model.Idea{Name: "Busy Idea", Status: model.StatusActive}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatal(err)
	}
	if err := s.WriteSession(ctx, idea.Slug, "running-uuid", model.AgentSession{
		UUID:   "running-uuid",
		Status: model.SessionStatusRunning,
	}); err != nil {
		t.Fatal(err)
	}

	_, err := s.RenameIdea(ctx, idea.Slug, "new-busy")
	if !errors.Is(err, ErrIdeaBusy) {
		t.Fatalf("got %v, want ErrIdeaBusy", err)
	}

	// Old dir untouched.
	if _, err := os.Stat(s.ideaDir(idea.Slug)); err != nil {
		t.Errorf("old dir gone after refused rename: %v", err)
	}
	if _, err := os.Stat(s.ideaDir("new-busy")); !os.IsNotExist(err) {
		t.Errorf("new dir created despite refused rename")
	}
}

func TestRenameIdea_RefusesOnTargetCollision(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newTestStore(t)

	a := &model.Idea{Name: "Source", Status: model.StatusActive}
	if err := s.Create(ctx, a); err != nil {
		t.Fatal(err)
	}
	b := &model.Idea{Name: "Target", Status: model.StatusActive}
	if err := s.Create(ctx, b); err != nil {
		t.Fatal(err)
	}

	_, err := s.RenameIdea(ctx, a.Slug, b.Slug)
	if !errors.Is(err, ErrSlugTaken) {
		t.Fatalf("got %v, want ErrSlugTaken", err)
	}
}

func TestRenameIdea_RefusesUnknownSource(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _ := newTestStore(t)

	_, err := s.RenameIdea(ctx, "no-such-idea", "anywhere")
	if !errors.Is(err, ErrIdeaNotFound) {
		t.Fatalf("got %v, want ErrIdeaNotFound", err)
	}
}

func TestRenameIdea_RebuildsWorktrees(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	idea := &model.Idea{Name: "Repo Idea", Status: model.StatusActive}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatal(err)
	}

	// Set up a canonical repo + linked worktree under the idea tree.
	canonical := filepath.Join(dir, "canonical")
	if err := os.MkdirAll(canonical, 0o755); err != nil {
		t.Fatal(err)
	}
	initTestRepo(t, canonical, "")
	if _, err := s.LinkRepo(ctx, idea.Slug, canonical, "feature-branch", ""); err != nil {
		t.Fatalf("LinkRepo: %v", err)
	}
	repos, err := s.ListRepos(ctx, idea.Slug)
	if err != nil {
		t.Fatal(err)
	}
	if len(repos) != 1 {
		t.Fatalf("ListRepos = %d, want 1", len(repos))
	}

	if _, err := s.RenameIdea(ctx, idea.Slug, "new-repo-slug"); err != nil {
		t.Fatalf("RenameIdea: %v", err)
	}

	// After rename, git rev-parse from the worktree should still
	// resolve — proving the worktree was rebuilt at the new path
	// on the same branch.
	wt := filepath.Join(s.ideaDir("new-repo-slug"), reposDir, repos[0].Name)
	out, err := exec.CommandContext(ctx, "git", "-C", wt, "rev-parse", "HEAD").CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse in repaired worktree: %s: %v", strings.TrimSpace(string(out)), err)
	}
}

// siblingWorktrees links two ideas to one canonical with real `git worktree
// add`, bypassing LinkRepo's disambiguation: A at <ideaA>/repos/x (admin x),
// B at <ideaB>/repos/<bName> (admin <bName> or git's next free name).
func siblingWorktrees(t *testing.T, s *FSStore, dir, bName string) (slugA, slugB, canonical, wtA, wtB string) {
	t.Helper()
	ctx := context.Background()
	ideaA := &model.Idea{Name: "Idea A", Status: model.StatusActive}
	ideaB := &model.Idea{Name: "Idea B", Status: model.StatusActive}
	for _, i := range []*model.Idea{ideaA, ideaB} {
		if err := s.Create(ctx, i); err != nil {
			t.Fatal(err)
		}
	}
	canonical = filepath.Join(dir, "canonical")
	if err := os.MkdirAll(canonical, 0o755); err != nil {
		t.Fatal(err)
	}
	initTestRepo(t, canonical, "")
	wtA = filepath.Join(s.ideaDir(ideaA.Slug), reposDir, "x")
	wtB = filepath.Join(s.ideaDir(ideaB.Slug), reposDir, bName)
	for _, wt := range []string{wtA, wtB} {
		out, err := exec.Command("git", "-C", canonical, "worktree", "add", "--detach", wt).CombinedOutput()
		if err != nil {
			t.Fatalf("git worktree add %s: %s: %v", wt, out, err)
		}
	}
	return ideaA.Slug, ideaB.Slug, canonical, wtA, wtB
}

func requireGitStatusOK(t *testing.T, wt string) {
	t.Helper()
	if out, err := exec.Command("git", "-C", wt, "status").CombinedOutput(); err != nil {
		t.Errorf("git status in %s: %s: %v", wt, out, err)
	}
}

func TestUnlinkRepoAndDelete_LeaveSiblingAdminIntact(t *testing.T) {
	t.Parallel()
	for _, op := range []string{"unlink", "delete"} {
		t.Run(op, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s, dir := newTestStore(t)
			_, slugB, canonical, wtA, wtB := siblingWorktrees(t, s, dir, "x")
			adminA := filepath.Join(canonical, ".git", "worktrees", "x")
			if base := filepath.Base(gitdirOf(t, wtB)); base == "x" {
				t.Fatalf("fixture: B admin = %q, want a name other than x", base)
			}

			var err error
			if op == "unlink" {
				err = s.UnlinkRepo(ctx, slugB, "x", false)
			} else {
				err = s.Delete(ctx, slugB, true)
			}
			if err != nil {
				t.Fatalf("%s: %v", op, err)
			}
			if _, err := os.Stat(adminA); err != nil {
				t.Errorf("A's admin dir should survive: %v", err)
			}
			requireGitStatusOK(t, wtA)
			if _, err := os.Stat(wtB); !os.IsNotExist(err) {
				t.Errorf("B worktree should be gone; stat err = %v", err)
			}
		})
	}
}

func TestRenameIdea_SkipsRebuildWhenWorktreeNotOwned(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)
	_, slugB, canonical, wtA, wtB := siblingWorktrees(t, s, dir, "y")
	adminA := filepath.Join(canonical, ".git", "worktrees", "x")
	adminY := filepath.Join(canonical, ".git", "worktrees", "y")

	// Point B at A's admin dir and drop B's own admin, so B is an unowned,
	// populated dir.
	if err := os.WriteFile(filepath.Join(wtB, ".git"), []byte("gitdir: "+adminA+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(adminY); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(wtB, "keep.txt")
	if err := os.WriteFile(marker, []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitdirBefore, err := os.ReadFile(filepath.Join(adminA, "gitdir"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := repo.ReadStatus(ctx, wtB); err != nil {
		t.Fatalf("fixture: ReadStatus must succeed so rename reaches RemoveWorktree: %v", err)
	}

	if _, err := s.RenameIdea(ctx, slugB, "renamed-b"); err != nil {
		t.Fatalf("RenameIdea: %v", err)
	}

	requireGitStatusOK(t, wtA)
	gitdirAfter, err := os.ReadFile(filepath.Join(adminA, "gitdir"))
	if err != nil || string(gitdirAfter) != string(gitdirBefore) {
		t.Errorf("A's admin gitdir changed: %q -> %q (%v)", gitdirBefore, gitdirAfter, err)
	}
	newB := filepath.Join(s.ideaDir("renamed-b"), reposDir, "y")
	if got := gitdirOf(t, newB); got != adminA {
		t.Errorf("B .git = %q, want unchanged %q", got, adminA)
	}
	if data, err := os.ReadFile(filepath.Join(newB, "keep.txt")); err != nil || string(data) != "mine" {
		t.Errorf("B's files should be untouched: %q, %v", data, err)
	}
	if _, err := os.Stat(adminY); !os.IsNotExist(err) {
		t.Errorf("no worktree should be rebuilt; stat err = %v", err)
	}
}

func gitdirOf(t *testing.T, wt string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(wt, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(data)), "gitdir:"))
}

func TestRenameIdea_RebuildsWorktreeWithCollidingLeaf(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)
	_, slugB, canonical, wtA, wtB := siblingWorktrees(t, s, dir, "x")
	if filepath.Base(gitdirOf(t, wtB)) == "x" {
		t.Fatal("fixture: B admin must differ from leaf")
	}
	if out, err := exec.Command("git", "-C", wtB, "checkout", "-b", "b-branch").CombinedOutput(); err != nil {
		t.Fatalf("checkout: %s: %v", out, err)
	}

	res, err := s.RenameIdea(ctx, slugB, "renamed-b")
	if err != nil {
		t.Fatalf("RenameIdea: %v", err)
	}
	if res.WorktreesRebuilt != 1 {
		t.Errorf("WorktreesRebuilt = %d, want 1", res.WorktreesRebuilt)
	}
	requireGitStatusOK(t, filepath.Join(s.ideaDir("renamed-b"), reposDir, "x"))
	requireGitStatusOK(t, wtA)
	wantA, _ := filepath.EvalSymlinks(filepath.Join(canonical, ".git", "worktrees", "x"))
	if got, _ := filepath.EvalSymlinks(gitdirOf(t, wtA)); got != wantA {
		t.Errorf("A admin = %q, want %q", got, wantA)
	}
}

func TestRenameIdea_RefusesAndLeavesDiskUnchanged(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		setup     func(t *testing.T, wt, admin string) (file, want string)
		wantDirty bool
	}{
		{"untracked file", func(t *testing.T, wt, _ string) (string, string) {
			f := filepath.Join(wt, "work.go")
			writeFile(t, f, "package x")
			return f, "package x"
		}, true},
		{"tracked edit", func(t *testing.T, wt, _ string) (string, string) {
			f := filepath.Join(wt, ".gitkeep")
			writeFile(t, f, "edited")
			return f, "edited"
		}, true},
		{"status error", func(t *testing.T, wt, admin string) (string, string) {
			writeFile(t, filepath.Join(admin, "index"), "garbage")
			f := filepath.Join(wt, "work.go")
			writeFile(t, f, "package x")
			return f, "package x"
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s, dir := newTestStore(t)
			idea := &model.Idea{Name: "Dirty Idea", Status: model.StatusActive}
			if err := s.Create(ctx, idea); err != nil {
				t.Fatal(err)
			}
			canonical := filepath.Join(dir, "canonical")
			if err := os.MkdirAll(canonical, 0o755); err != nil {
				t.Fatal(err)
			}
			initTestRepo(t, canonical, "")
			if _, err := s.LinkRepo(ctx, idea.Slug, canonical, "feature-branch", ""); err != nil {
				t.Fatal(err)
			}
			repos, err := s.ListRepos(ctx, idea.Slug)
			if err != nil || len(repos) != 1 {
				t.Fatalf("ListRepos = %v, %v", repos, err)
			}
			wt := filepath.Join(s.ideaDir(idea.Slug), reposDir, repos[0].Name)
			admin, err := repo.WorktreeAdmin(wt)
			if err != nil {
				t.Fatal(err)
			}
			file, want := tc.setup(t, wt, admin)

			_, err = s.RenameIdea(ctx, idea.Slug, "renamed-dirty")
			if err == nil {
				t.Fatal("RenameIdea succeeded, want refusal")
			}
			var dirtyErr *ErrDirtyRepos
			if got := errors.As(err, &dirtyErr); got != tc.wantDirty {
				t.Errorf("errors.As(ErrDirtyRepos) = %v, want %v (err: %v)", got, tc.wantDirty, err)
			}
			if !strings.Contains(err.Error(), repos[0].Name) {
				t.Errorf("error %q does not list worktree %q", err, repos[0].Name)
			}
			if s.dirExists("renamed-dirty") || !s.dirExists(idea.Slug) {
				t.Error("idea dir moved despite refusal")
			}
			if data, err := os.ReadFile(file); err != nil || string(data) != want {
				t.Errorf("file = %q, %v; want %q untouched", data, err, want)
			}
		})
	}
}

func TestRenameIdea_CleanWorktreeSucceeds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)
	idea := &model.Idea{Name: "Clean Idea", Status: model.StatusActive}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatal(err)
	}
	canonical := filepath.Join(dir, "canonical")
	if err := os.MkdirAll(canonical, 0o755); err != nil {
		t.Fatal(err)
	}
	initTestRepo(t, canonical, "")
	if _, err := s.LinkRepo(ctx, idea.Slug, canonical, "feature-branch", ""); err != nil {
		t.Fatal(err)
	}
	res, err := s.RenameIdea(ctx, idea.Slug, "renamed-clean")
	if err != nil {
		t.Fatalf("RenameIdea: %v", err)
	}
	if res.WorktreesRebuilt != 1 {
		t.Errorf("WorktreesRebuilt = %d, want 1", res.WorktreesRebuilt)
	}
}
