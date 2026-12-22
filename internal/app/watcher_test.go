package app

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// emitRecorder collects watcher emissions for assertions.
type emitRecorder struct {
	mu     sync.Mutex
	events []recordedEvent
	wakeup chan struct{}
}

type recordedEvent struct {
	name string
	data any
}

func newEmitRecorder() *emitRecorder {
	return &emitRecorder{wakeup: make(chan struct{}, 64)}
}

func (r *emitRecorder) emit(name string, data any) {
	r.mu.Lock()
	r.events = append(r.events, recordedEvent{name: name, data: data})
	r.mu.Unlock()
	select {
	case r.wakeup <- struct{}{}:
	default:
	}
}

// waitForSlug blocks until at least one EventIdeaChanged with the given
// slug has been emitted, or fails the test on timeout.
func (r *emitRecorder) waitForSlug(t *testing.T, slug string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		r.mu.Lock()
		for _, ev := range r.events {
			if ev.name != EventIdeaChanged {
				continue
			}
			payload, ok := ev.data.(IdeaChangedPayload)
			if ok && payload.Slug == slug {
				r.mu.Unlock()
				return
			}
		}
		r.mu.Unlock()
		select {
		case <-r.wakeup:
		case <-deadline:
			r.mu.Lock()
			defer r.mu.Unlock()
			t.Fatalf("did not see %s for slug %q in %v; got %+v", EventIdeaChanged, slug, timeout, r.events)
		}
	}
}

// waitForRepo blocks until a repo:changed event for slug/name has been
// emitted, or fails the test on timeout.
func (r *emitRecorder) waitForRepo(t *testing.T, slug, name string, timeout time.Duration) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if r.countRepo(slug, name) > 0 {
			return
		}
		select {
		case <-r.wakeup:
		case <-deadline:
			r.mu.Lock()
			defer r.mu.Unlock()
			t.Fatalf("did not see %s for %s/%s in %v; got %+v", EventRepoChanged, slug, name, timeout, r.events)
		}
	}
}

// countRepo returns how many repo:changed emits matched slug/name. An empty
// name matches any worktree of the slug.
func (r *emitRecorder) countRepo(slug, name string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, ev := range r.events {
		if ev.name != EventRepoChanged {
			continue
		}
		p, ok := ev.data.(RepoChangedPayload)
		if ok && p.Slug == slug && (name == "" || p.Name == name) {
			n++
		}
	}
	return n
}

// countSlug returns how many emits matched the slug.
func (r *emitRecorder) countSlug(slug string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, ev := range r.events {
		if ev.name != EventIdeaChanged {
			continue
		}
		payload, ok := ev.data.(IdeaChangedPayload)
		if ok && payload.Slug == slug {
			n++
		}
	}
	return n
}

func TestWatcher_EmitsOnFileWrite(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "alpha"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := startWatcher(ctx, root, rec.emit, nil); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "alpha", "idea.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	rec.waitForSlug(t, "alpha", 2*time.Second)
}

func TestWatcher_DebouncesBurstedWrites(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "beta"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := startWatcher(ctx, root, rec.emit, nil); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	// Five rapid writes inside the debounce window — should coalesce.
	target := filepath.Join(root, "beta", "context.md")
	for i := 0; i < 5; i++ {
		if err := os.WriteFile(target, []byte("v"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
	}

	rec.waitForSlug(t, "beta", 2*time.Second)

	// Wait for an extra debounce window to confirm no follow-up emits.
	time.Sleep(2 * debounceWindow)
	if got := rec.countSlug("beta"); got != 1 {
		t.Errorf("expected 1 emit for %q, got %d", "beta", got)
	}
}

func TestWatcher_IgnoresDotfiles(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "gamma"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := startWatcher(ctx, root, rec.emit, nil); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	// Editor noise — should not fire.
	for _, name := range []string{".idea.json.swp", ".DS_Store", ".tmp-12345"} {
		if err := os.WriteFile(filepath.Join(root, "gamma", name), []byte("x"), 0o644); err != nil {
			t.Fatalf("WriteFile %s: %v", name, err)
		}
	}

	time.Sleep(2 * debounceWindow)
	if got := rec.countSlug("gamma"); got != 0 {
		t.Errorf("expected 0 emits for dotfile-only changes, got %d", got)
	}
}

// summary.json is the headless summarizer's own sidecar; emitting
// idea:changed on its write would recursively re-trigger the
// summarizer's idea:changed debouncer. Watcher must filter these
// out at the source.
func TestWatcher_IgnoresSummaryJSON(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "gamma"), 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := startWatcher(ctx, root, rec.emit, nil); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	if err := os.WriteFile(filepath.Join(root, "gamma", "summary.json"), []byte("{}"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	time.Sleep(2 * debounceWindow)
	if got := rec.countSlug("gamma"); got != 0 {
		t.Errorf("summary.json triggered %d idea:changed emits, want 0", got)
	}
}

func TestWatcher_PicksUpNewIdeaDir(t *testing.T) {
	t.Parallel()

	root := t.TempDir()

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := startWatcher(ctx, root, rec.emit, nil); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	// Create a new idea dir, then a file inside it. Watcher should pick
	// up the dir on Create and start watching for inner-file events.
	ideaDir := filepath.Join(root, "delta")
	if err := os.Mkdir(ideaDir, 0o755); err != nil {
		t.Fatalf("Mkdir: %v", err)
	}

	// First emit fires for the directory creation event itself.
	rec.waitForSlug(t, "delta", 2*time.Second)

	// Wait past the debounce so the next file write triggers a new emit.
	time.Sleep(2 * debounceWindow)

	// Now write a file inside the new dir.
	if err := os.WriteFile(filepath.Join(ideaDir, "idea.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	deadline := time.After(2 * time.Second)
	for rec.countSlug("delta") < 2 {
		select {
		case <-rec.wakeup:
		case <-deadline:
			t.Fatalf("expected at least 2 emits after dir create + file write, got %d", rec.countSlug("delta"))
		}
	}
}

func TestWatcher_ReloadsConfigOnWrite(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	rec := newEmitRecorder()

	var (
		mu       sync.Mutex
		reloads  int
		reloadCh = make(chan struct{}, 8)
	)
	reload := func() error {
		mu.Lock()
		reloads++
		mu.Unlock()
		select {
		case reloadCh <- struct{}{}:
		default:
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if _, err := startWatcher(ctx, root, rec.emit, reload); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	// Write config.json at the root — should trigger reload, NOT an
	// idea:changed emit (config.json isn't an idea slug).
	if err := os.WriteFile(filepath.Join(root, configFilename), []byte(`{"branch_prefix":"pt/"}`), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	select {
	case <-reloadCh:
	case <-time.After(2 * time.Second):
		t.Fatalf("reloadConfig was not called within 2s")
	}

	// No idea:changed emit should fire for config.json — it's not a slug.
	time.Sleep(2 * debounceWindow)
	if got := rec.countSlug(configFilename); got != 0 {
		t.Errorf("config.json triggered %d idea:changed emits, want 0", got)
	}
}

const testPoll = 50 * time.Millisecond

// gitIn runs git in dir and fails the test on error.
func gitIn(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
		t.Fatalf("git %v: %s: %v", args, out, err)
	}
}

// newCanonicalRepo creates a git repo with one commit.
func newCanonicalRepo(t *testing.T) string {
	t.Helper()
	canonical := t.TempDir()
	for _, args := range [][]string{
		{"init", "-b", "main"},
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"config", "commit.gpgsign", "false"},
		{"commit", "--allow-empty", "-m", "initial"},
	} {
		gitIn(t, canonical, args...)
	}
	return canonical
}

// addTestWorktree creates <root>/<slug>/repos/<name> as a detached worktree.
func addTestWorktree(t *testing.T, canonical, root, slug, name string) string {
	t.Helper()
	wt := filepath.Join(root, slug, "repos", name)
	if err := os.MkdirAll(filepath.Dir(wt), 0o755); err != nil {
		t.Fatal(err)
	}
	gitIn(t, canonical, "worktree", "add", "--detach", wt)
	return wt
}

func openFDCount(t *testing.T) int {
	t.Helper()
	es, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Skipf("cannot count fds: %v", err)
	}
	return len(es)
}

func TestWatcher_WorktreeAdminNameDiffersFromLeaf(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	canonical := newCanonicalRepo(t)
	// A takes admin "x"; B has the same leaf but git names its admin "x1".
	addTestWorktree(t, canonical, root, "idea-a", "x")
	wtB := addTestWorktree(t, canonical, root, "idea-b", "x")

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := startWatcherPoll(ctx, root, rec.emit, nil, testPoll); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	gitIn(t, wtB, "checkout", "-b", "other")

	rec.waitForRepo(t, "idea-b", "x", 2*time.Second)
	time.Sleep(4 * testPoll)
	if n := rec.countRepo("idea-a", ""); n != 0 {
		t.Errorf("idea-a got %d repo:changed events, want 0", n)
	}
}

// Invariant: watcher fd use does not grow with worktree count.
func TestWatcher_FDBudgetExcludesAdminDirs(t *testing.T) {
	root := t.TempDir()
	canonical := newCanonicalRepo(t)
	const k = 12
	for i := 0; i < k; i++ {
		addTestWorktree(t, canonical, root, "idea", fmt.Sprintf("wt%d", i))
	}

	before := openFDCount(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := startWatcherPoll(ctx, root, newEmitRecorder().emit, nil, time.Hour); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}
	// kqueue/inotify fd + root dir + idea dir (+ slack). Watching the k admin
	// dirs would add roughly 7 fds each.
	const budget = 8
	if got := openFDCount(t) - before; got > budget {
		t.Errorf("watcher opened %d fds for %d worktrees, budget %d", got, k, budget)
	}
}

// Invariant: a git op that does not move HEAD or its ref never emits.
func TestWatcher_StatusDoesNotEmitRepoChanged(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	canonical := newCanonicalRepo(t)
	wt := addTestWorktree(t, canonical, root, "idea", "x")

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if _, err := startWatcherPoll(ctx, root, rec.emit, nil, testPoll); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	if err := os.WriteFile(filepath.Join(wt, "f.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		gitIn(t, wt, "status")
		gitIn(t, wt, "update-index", "--refresh", "--really-refresh")
		time.Sleep(testPoll / 2)
	}
	time.Sleep(4 * testPoll)
	if n := rec.countRepo("idea", ""); n != 0 {
		t.Errorf("status-only ops emitted %d repo:changed, want 0", n)
	}
}

// Invariant: a commit on the current branch (ref moves, HEAD text does not)
// emits, so ahead/behind stays fresh. Covers loose and packed refs.
func TestWatcher_CommitOnSameBranchEmits(t *testing.T) {
	t.Parallel()

	for _, packed := range []bool{false, true} {
		t.Run(fmt.Sprintf("packed=%v", packed), func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			canonical := newCanonicalRepo(t)
			wt := addTestWorktree(t, canonical, root, "idea", "x")
			gitIn(t, wt, "checkout", "-b", "feature")
			if packed {
				gitIn(t, canonical, "pack-refs", "--all")
			}

			rec := newEmitRecorder()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if _, err := startWatcherPoll(ctx, root, rec.emit, nil, testPoll); err != nil {
				t.Fatalf("startWatcher: %v", err)
			}

			gitIn(t, wt, "commit", "--allow-empty", "-m", "second")
			rec.waitForRepo(t, "idea", "x", 2*time.Second)
		})
	}
}

// Invariant: removing a worktree mid-poll drops it without panic or emit.
func TestWatcher_WorktreeRemovedWhilePolling(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	canonical := newCanonicalRepo(t)
	wt := addTestWorktree(t, canonical, root, "idea", "x")

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	iw, err := startWatcherPoll(ctx, root, rec.emit, nil, testPoll)
	if err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	gitIn(t, canonical, "worktree", "remove", "--force", wt)

	deadline := time.Now().Add(2 * time.Second)
	for {
		iw.mu.Lock()
		n := len(iw.worktreeAdmin) + len(iw.worktreeSig)
		iw.mu.Unlock()
		if n == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("removed worktree still tracked (%d entries)", n)
		}
		time.Sleep(testPoll)
	}
	if n := rec.countRepo("idea", ""); n != 0 {
		t.Errorf("removal emitted %d repo:changed, want 0", n)
	}
}

// Invariant: a worktree registered after start is polled, and
// RemoveWorktree stops it.
func TestWatcher_WorktreeAddedAfterStartIsPolled(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	canonical := newCanonicalRepo(t)
	if err := os.MkdirAll(filepath.Join(root, "idea"), 0o755); err != nil {
		t.Fatal(err)
	}

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	iw, err := startWatcherPoll(ctx, root, rec.emit, nil, testPoll)
	if err != nil {
		t.Fatalf("startWatcher: %v", err)
	}

	wt := addTestWorktree(t, canonical, root, "idea", "late")
	if err := iw.AddWorktree("idea", "late"); err != nil {
		t.Fatalf("AddWorktree: %v", err)
	}
	gitIn(t, wt, "checkout", "-b", "other")
	rec.waitForRepo(t, "idea", "late", 2*time.Second)

	iw.RemoveWorktree("idea", "late")
	before := rec.countRepo("idea", "late")
	gitIn(t, wt, "checkout", "-b", "another")
	time.Sleep(4 * testPoll)
	if got := rec.countRepo("idea", "late"); got != before {
		t.Errorf("removed worktree still emitted: %d -> %d", before, got)
	}
}

// Invariant: cancelling ctx stops the poller.
func TestWatcher_PollerStopsOnCancel(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	canonical := newCanonicalRepo(t)
	wt := addTestWorktree(t, canonical, root, "idea", "x")

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	if _, err := startWatcherPoll(ctx, root, rec.emit, nil, testPoll); err != nil {
		t.Fatalf("startWatcher: %v", err)
	}
	cancel()
	time.Sleep(4 * testPoll)

	gitIn(t, wt, "checkout", "-b", "after-cancel")
	time.Sleep(6 * testPoll)
	if n := rec.countRepo("idea", ""); n != 0 {
		t.Errorf("emitted %d repo:changed after cancel, want 0", n)
	}
}

// Invariant: reftable repos are polled; a commit moves the signature.
func TestWatcher_ReftableCommitEmits(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	canonical := t.TempDir()
	if out, err := exec.Command("git", "-C", canonical, "init", "-b", "main", "--ref-format=reftable").CombinedOutput(); err != nil {
		t.Skipf("git lacks reftable support: %s", out)
	}
	for _, args := range [][]string{
		{"config", "user.email", "test@test.com"},
		{"config", "user.name", "Test"},
		{"config", "commit.gpgsign", "false"},
		{"commit", "--allow-empty", "-m", "initial"},
	} {
		gitIn(t, canonical, args...)
	}
	wt := addTestWorktree(t, canonical, root, "idea", "x")
	gitIn(t, wt, "checkout", "-b", "feature")

	rec := newEmitRecorder()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	iw, err := startWatcherPoll(ctx, root, rec.emit, nil, testPoll)
	if err != nil {
		t.Fatalf("startWatcher: %v", err)
	}
	iw.mu.Lock()
	n := len(iw.worktreeAdmin)
	iw.mu.Unlock()
	if n != 1 {
		t.Fatalf("reftable worktree not registered: %d", n)
	}

	gitIn(t, wt, "commit", "--allow-empty", "-m", "second")
	rec.waitForRepo(t, "idea", "x", 2*time.Second)
}

// Invariant: an empty dir at a packed branch's loose-ref path still resolves
// via packed-refs instead of failing.
func TestHeadSignature_DirAtLooseRefPath(t *testing.T) {
	t.Parallel()

	canonical := newCanonicalRepo(t)
	gitIn(t, canonical, "pack-refs", "--all")
	if err := os.Remove(filepath.Join(canonical, ".git", "refs", "heads", "main")); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(canonical, ".git", "refs", "heads", "main"), 0o755); err != nil {
		t.Fatal(err)
	}
	sig, err := headSignature(filepath.Join(canonical, ".git"))
	if err != nil {
		t.Fatalf("headSignature: %v", err)
	}
	if !strings.Contains(sig, "\x00") {
		t.Errorf("signature %q lacks packed ref value", sig)
	}
}
