package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/paultyng/ideate/internal/model"
	"github.com/paultyng/ideate/internal/repo"
)

// ErrIdeaNotFound is returned by RenameIdea when the source slug doesn't
// resolve to an existing idea directory.
var ErrIdeaNotFound = errors.New("idea not found")

// ErrSlugTaken is returned by RenameIdea when the target slug already
// names an existing directory under <ideasDir>.
var ErrSlugTaken = errors.New("target slug already exists")

// ErrIdeaBusy is returned by RenameIdea when the source idea has at
// least one running session. Rename is forbidden mid-session because
// the agent's PTY cwd, Claude transcript path, and worktree admin
// links would all need atomic surgery while live; the caller is
// expected to stop or wait for the session before retrying.
var ErrIdeaBusy = errors.New("idea has running sessions; stop them before renaming")

// WorkingDirMove records a single (oldDir → newDir) translation that
// RenameIdea applied to a session's WorkingDir. The MCP tool layer
// uses these to migrate Claude's per-cwd transcript directories under
// ~/.claude/projects/ — store deliberately doesn't take a dependency
// on Claude's encoding scheme, that lives in agent/transcript/claudefmt.
// Only cwds inside the renamed idea dir are recorded.
type WorkingDirMove struct {
	OldDir string
	NewDir string
}

// RenameResult is what RenameIdea returns on success.
type RenameResult struct {
	OldSlug         string
	NewSlug         string
	SessionsRewired int
	// WorktreesRepaired is the count of linked worktrees whose git admin
	// back-pointer was rewritten to the new path. Worktrees are moved with
	// the idea dir, never removed or re-added.
	WorktreesRepaired int
	WorkingDirMoves   []WorkingDirMove
}

// RenameIdea moves <ideasDir>/<oldSlug>/ to <ideasDir>/<newSlug>/ and
// rewires the bookkeeping that pointed at the old path:
//
//   - Every linked worktree under repos/ travels with the directory move;
//     git's admin back-pointer (<admin>/gitdir) is rewritten to the new
//     path, like `git worktree repair`. Worktree contents are never
//     touched. Unowned worktrees are skipped.
//   - Every session JSON's WorkingDir is updated. Paths under the old
//     idea dir keep their relative portion (so .../old/repos/foo →
//     .../new/repos/foo); paths outside the idea dir are rehomed to
//     the new idea root.
//   - A "renamed" history event is appended.
//
// Returns the per-session WorkingDir transitions so the caller can
// migrate any external state keyed on the old path (e.g. Claude
// transcripts under ~/.claude/projects/<encoded-cwd>/).
//
// Refuses on:
//
//   - oldSlug not present (ErrIdeaNotFound)
//   - newSlug directory already exists (ErrSlugTaken)
//   - any session under oldSlug currently in Status=running (ErrIdeaBusy)
//   - any owned worktree whose admin dir cannot be rewritten; nothing on
//     disk is changed. A pointer failure after the move rolls it back.
func (s *FSStore) RenameIdea(ctx context.Context, oldSlug, newSlug string) (*RenameResult, error) {
	if oldSlug == "" || newSlug == "" {
		return nil, fmt.Errorf("rename: empty slug")
	}
	if oldSlug == newSlug {
		return nil, fmt.Errorf("rename: old and new slugs are identical")
	}
	if cleaned := model.Slugify(newSlug); cleaned != newSlug {
		return nil, fmt.Errorf("rename: %q is not a valid slug; expected %q", newSlug, cleaned)
	}

	oldDir := s.ideaDir(oldSlug)
	newDir := s.ideaDir(newSlug)
	if !s.dirExists(oldSlug) {
		return nil, fmt.Errorf("%w: %s", ErrIdeaNotFound, oldSlug)
	}
	if s.dirExists(newSlug) {
		return nil, fmt.Errorf("%w: %s", ErrSlugTaken, newSlug)
	}

	sessions, err := s.ListSessions(ctx, oldSlug)
	if err != nil {
		return nil, fmt.Errorf("listing sessions: %w", err)
	}
	for _, sess := range sessions {
		if sess.Status == model.SessionStatusRunning {
			return nil, fmt.Errorf("%w: session %s", ErrIdeaBusy, sess.UUID)
		}
	}

	// Plan WorkingDir transitions before the rename so the encoded
	// path computation uses the *originally* persisted cwd. After
	// os.Rename the inside-idea paths still resolve via the prefix
	// translation, but capturing them up front simplifies reasoning.
	var moves []WorkingDirMove
	for _, sess := range sessions {
		if sess.WorkingDir == "" || !underDir(sess.WorkingDir, oldDir) {
			continue
		}
		moves = append(moves, WorkingDirMove{
			OldDir: sess.WorkingDir,
			NewDir: translateWorkingDir(sess.WorkingDir, oldDir, newDir),
		})
	}

	// Linked worktrees live inside the idea dir, so the dir move carries them
	// (ignored files, detached commits and all). Only the admin dir's
	// back-pointer (<admin>/gitdir) names the old path. Plan and validate every
	// repair before moving anything, so a refusal leaves disk unchanged.
	repairs, err := planPointerRepairs(oldDir, newDir)
	if err != nil {
		return nil, fmt.Errorf("rename: %w", err)
	}

	// Atomic dir-level move on the same filesystem.
	if err := os.Rename(oldDir, newDir); err != nil {
		return nil, fmt.Errorf("renaming idea dir: %w", err)
	}
	write := s.writePointer
	if write == nil {
		write = writeFileAtomic
	}
	if err := applyPointerRepairs(repairs, write); err != nil {
		if rbErr := os.Rename(newDir, oldDir); rbErr != nil {
			return nil, fmt.Errorf("rename: %w; rolling back dir move also failed: %v", err, rbErr)
		}
		return nil, fmt.Errorf("rename: %w (rolled back)", err)
	}
	repaired := len(repairs)

	// Rewrite WorkingDir on every session that needs it. Read fresh
	// from the new location so we operate on the post-rename layout.
	rewired := 0
	if newSessions, err := s.ListSessions(ctx, newSlug); err == nil {
		for _, sess := range newSessions {
			if sess.WorkingDir == "" {
				continue
			}
			next := translateWorkingDir(sess.WorkingDir, oldDir, newDir)
			if next == sess.WorkingDir {
				continue
			}
			sess.WorkingDir = next
			if err := s.UpdateSession(ctx, newSlug, sess.UUID, sess); err != nil {
				slog.Warn("rename: updating session WorkingDir",
					slog.String("slug", newSlug),
					slog.String("session", sess.UUID),
					slog.String("err", err.Error()))
				continue
			}
			rewired++
		}
	}

	if err := s.appendHistory(newSlug, model.HistoryEvent{
		Timestamp: time.Now(),
		Event:     "renamed",
		Fields: map[string]any{
			"old_slug": oldSlug,
			"new_slug": newSlug,
		},
	}); err != nil {
		slog.Warn("rename: appending history",
			slog.String("slug", newSlug), slog.String("err", err.Error()))
	}

	return &RenameResult{
		OldSlug:           oldSlug,
		NewSlug:           newSlug,
		SessionsRewired:   rewired,
		WorktreesRepaired: repaired,
		WorkingDirMoves:   moves,
	}, nil
}

// translateWorkingDir returns the WorkingDir's post-rename location.
// If wd lives under oldIdeaDir, the relative portion is preserved
// under newIdeaDir; otherwise wd is rehomed to newIdeaDir (the new
// idea root) — external paths can't be tracked across renames.
// underDir reports whether p is dir or inside it.
func underDir(p, dir string) bool {
	rel, err := filepath.Rel(dir, p)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, "../")
}

func translateWorkingDir(wd, oldIdeaDir, newIdeaDir string) string {
	rel, err := filepath.Rel(oldIdeaDir, wd)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return newIdeaDir
	}
	if rel == "." {
		return newIdeaDir
	}
	return filepath.Join(newIdeaDir, rel)
}

// pointerRepair rewrites one admin dir's back-pointer file.
type pointerRepair struct {
	file string // <admin>/gitdir
	old  []byte
	new  []byte
}

// planPointerRepairs finds every owned worktree under oldDir/repos and checks
// its admin dir is writable. Unowned worktrees are skipped.
func planPointerRepairs(oldDir, newDir string) ([]pointerRepair, error) {
	entries, err := os.ReadDir(filepath.Join(oldDir, reposDir))
	if err != nil {
		return nil, nil
	}
	var out []pointerRepair
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		wt := filepath.Join(oldDir, reposDir, e.Name())
		admin, err := repo.WorktreeAdmin(wt)
		if err != nil {
			slog.Warn("rename: skipping worktree (not owned)",
				slog.String("worktree", e.Name()),
				slog.String("err", err.Error()))
			continue
		}
		file := filepath.Join(admin, "gitdir")
		old, err := os.ReadFile(file)
		if err != nil {
			return nil, fmt.Errorf("worktree %s: reading %s: %w", e.Name(), file, err)
		}
		probe, err := os.CreateTemp(admin, ".rename-probe-*")
		if err != nil {
			return nil, fmt.Errorf("worktree %s: admin dir %s not writable: %w", e.Name(), admin, err)
		}
		_ = probe.Close()
		_ = os.Remove(probe.Name())
		out = append(out, pointerRepair{
			file: file,
			old:  old,
			new:  []byte(filepath.Join(newDir, reposDir, e.Name(), ".git") + "\n"),
		})
	}
	return out, nil
}

// applyPointerRepairs writes every repair atomically (temp + rename). On
// failure it restores the pointers already written and returns the error.
func applyPointerRepairs(repairs []pointerRepair, write func(string, []byte) error) error {
	for i, r := range repairs {
		if err := write(r.file, r.new); err != nil {
			for _, done := range repairs[:i] {
				if rbErr := writeFileAtomic(done.file, done.old); rbErr != nil {
					slog.Error("rename: restoring worktree pointer", slog.String("file", done.file), slog.String("err", rbErr.Error()))
				}
			}
			return fmt.Errorf("repairing worktree pointer %s: %w", r.file, err)
		}
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".gitdir-*")
	if err != nil {
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Chmod(tmp.Name(), 0o644); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		_ = os.Remove(tmp.Name())
		return err
	}
	return nil
}
