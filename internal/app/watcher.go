package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/paultyng/ideate/internal/repo"
)

// EventIdeaChanged is emitted when a file under <ideasDir>/<slug>/ is
// created/modified/removed. Frontend listeners refetch the affected idea.
const EventIdeaChanged = "idea:changed"

// EventRepoChanged is emitted when a worktree's HEAD or the branch ref it
// points at changes (checkout, switch, commit, fetch-less ref updates), and
// when a new worktree dir appears. The payload is {slug, name}; the
// frontend refetches ListRepos.
const EventRepoChanged = "repo:changed"

// IdeaChangedPayload describes the affected idea.
type IdeaChangedPayload struct {
	Slug string `json:"slug"`
}

// RepoChangedPayload describes the affected worktree.
type RepoChangedPayload struct {
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// debounceWindow coalesces multiple events for the same key into a single
// emission. Editor saves and atomic renames typically fire several events
// within milliseconds; 500ms is well above that without feeling laggy.
const debounceWindow = 500 * time.Millisecond

// configFilename is the ideas-directory-level config file. Writes to this
// file (from the user's editor or from an MCP tool that mutates config)
// trigger a hot-reload of the store's branch_prefix / tracking_branch.
const configFilename = "config.json"

// ideaWatcher watches the ideas directory and emits idea:changed events to
// the frontend when files inside an idea subdirectory change. It also polls
// each linked worktree's HEAD (and the branch ref it resolves to) every
// pollInterval and emits repo:changed when either changes. Admin dirs are
// deliberately not kqueue-watched: that costs ~8 fds per worktree and fires
// on every git op, including read-only ones like `git status`.
//
// The store itself is stateless except for the cached config.json values
// (branch_prefix, tracking_branch). Writes to <ideasDir>/config.json
// invoke reloadConfig so external edits take effect without a restart.
type ideaWatcher struct {
	rootDir      string
	emit         func(event string, data any)
	reloadConfig func() error
	w            *fsnotify.Watcher

	pollInterval time.Duration

	mu            sync.Mutex
	debouncer     map[string]*time.Timer // key → pending emit timer (slug for ideas, "slug/name" for repos)
	worktreeAdmin map[string]worktreeKey // admin dir abs path → owner
	worktreeSig   map[string]string      // admin dir abs path → last HEAD/ref signature
}

// defaultPollInterval bounds repo:changed latency for branch switches and
// commits.
const defaultPollInterval = 2 * time.Second

type worktreeKey struct {
	Slug, Name string
}

// startWatcher spawns a watcher goroutine that runs until ctx is cancelled.
// If fsnotify init fails (rare; unsupported OS), returns an error and the
// caller should continue without live reload. reloadConfig is called when
// <rootDir>/config.json is written; pass nil to disable that branch.
func startWatcher(ctx context.Context, rootDir string, emit func(string, any), reloadConfig func() error) (*ideaWatcher, error) {
	return startWatcherPoll(ctx, rootDir, emit, reloadConfig, defaultPollInterval)
}

// startWatcherPoll is startWatcher with an injectable worktree poll interval.
func startWatcherPoll(ctx context.Context, rootDir string, emit func(string, any), reloadConfig func() error, pollInterval time.Duration) (*ideaWatcher, error) {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, fmt.Errorf("creating fsnotify watcher: %w", err)
	}

	iw := &ideaWatcher{
		rootDir:       rootDir,
		emit:          emit,
		reloadConfig:  reloadConfig,
		w:             w,
		pollInterval:  pollInterval,
		worktreeSig:   make(map[string]string),
		debouncer:     make(map[string]*time.Timer),
		worktreeAdmin: make(map[string]worktreeKey),
	}

	if err := iw.addInitialPaths(); err != nil {
		_ = w.Close()
		return nil, fmt.Errorf("seeding watcher paths: %w", err)
	}

	go iw.run(ctx)
	return iw, nil
}

// addInitialPaths watches the ideas root + each existing idea subdirectory.
// fsnotify is non-recursive on Linux/macOS, so each directory is added
// explicitly. Subdirs created later are picked up via Create events. Linked
// worktrees discovered under <idea>/repos/ are registered for HEAD polling.
func (iw *ideaWatcher) addInitialPaths() error {
	if err := iw.w.Add(iw.rootDir); err != nil {
		return fmt.Errorf("watching root: %w", err)
	}
	entries, err := os.ReadDir(iw.rootDir)
	if err != nil {
		return fmt.Errorf("reading root: %w", err)
	}
	for _, e := range entries {
		if !e.IsDir() || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		slug := e.Name()
		if err := iw.w.Add(filepath.Join(iw.rootDir, slug)); err != nil {
			slog.Warn("watcher: failed to add idea dir",
				slog.String("slug", slug), slog.Any("err", err))
		}
		iw.seedWorktreeWatches(slug)
	}
	return nil
}

// seedWorktreeWatches scans <idea>/repos/ for existing worktrees and registers
// each for HEAD polling.
func (iw *ideaWatcher) seedWorktreeWatches(slug string) {
	reposPath := filepath.Join(iw.rootDir, slug, "repos")
	entries, err := os.ReadDir(reposPath)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		if err := iw.AddWorktree(slug, e.Name()); err != nil {
			slog.Warn("watcher: failed to add worktree",
				slog.String("slug", slug), slog.String("name", e.Name()), slog.Any("err", err))
		}
	}
}

// AddWorktree registers the named worktree for HEAD polling so branch
// switches and commits emit repo:changed. The current state is the baseline;
// no event fires for it. Safe to call from outside the watcher goroutine.
func (iw *ideaWatcher) AddWorktree(slug, name string) error {
	wt := filepath.Join(iw.rootDir, slug, "repos", name)
	adminDir, err := repo.WorktreeAdmin(wt)
	if err != nil {
		return fmt.Errorf("resolving worktree admin dir: %w", err)
	}
	abs, err := filepath.Abs(adminDir)
	if err != nil {
		return fmt.Errorf("absolute admin dir: %w", err)
	}
	if real, err := filepath.EvalSymlinks(abs); err == nil {
		abs = real
	}
	sig, err := headSignature(abs)
	if err != nil {
		return fmt.Errorf("reading worktree HEAD: %w", err)
	}

	iw.mu.Lock()
	iw.worktreeAdmin[abs] = worktreeKey{Slug: slug, Name: name}
	iw.worktreeSig[abs] = sig
	iw.mu.Unlock()
	return nil
}

// RemoveWorktree stops polling the given worktree.
func (iw *ideaWatcher) RemoveWorktree(slug, name string) {
	iw.mu.Lock()
	defer iw.mu.Unlock()
	for path, key := range iw.worktreeAdmin {
		if key.Slug == slug && key.Name == name {
			delete(iw.worktreeAdmin, path)
			delete(iw.worktreeSig, path)
		}
	}
}

// headSignature reads (never writes) the admin dir's HEAD and, for a
// symbolic HEAD, the value of the branch ref in the common git dir. Either
// changing means branch switch or new commit.
func headSignature(admin string) (string, error) {
	data, err := os.ReadFile(filepath.Join(admin, "HEAD"))
	if err != nil {
		return "", err
	}
	head := strings.TrimSpace(string(data))
	ref, ok := strings.CutPrefix(head, "ref: ")
	if !ok {
		return head, nil
	}
	common := admin
	if cd, err := os.ReadFile(filepath.Join(admin, "commondir")); err == nil {
		common = strings.TrimSpace(string(cd))
		if !filepath.IsAbs(common) {
			common = filepath.Join(admin, common)
		}
	}
	if _, err := os.Stat(filepath.Join(common, "reftable")); err == nil {
		// Refs live in reftable stacks; any ref or HEAD update rewrites a
		// tables.list (common for branches, admin for the worktree's HEAD).
		return head + "\x00" + statSig(filepath.Join(common, "reftable", "tables.list")) +
			"\x00" + statSig(filepath.Join(admin, "reftable", "tables.list")), nil
	}
	val, err := os.ReadFile(filepath.Join(common, filepath.FromSlash(ref)))
	if err == nil {
		return head + "\x00" + strings.TrimSpace(string(val)), nil
	}
	if !errors.Is(err, fs.ErrNotExist) && !isDirErr(err) {
		return head, nil // unreadable ref: degrade to HEAD-only
	}
	// Ref is packed (or unborn).
	packed, err := os.ReadFile(filepath.Join(common, "packed-refs"))
	if err != nil {
		return head, nil
	}
	suffix := " " + ref
	for _, line := range strings.Split(string(packed), "\n") {
		if strings.HasSuffix(line, suffix) && !strings.HasPrefix(line, "#") {
			return head + "\x00" + strings.TrimSuffix(line, suffix), nil
		}
	}
	return head, nil
}

func statSig(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d/%d", fi.Size(), fi.ModTime().UnixNano())
}

func isDirErr(err error) bool {
	return errors.Is(err, syscall.EISDIR) || errors.Is(err, syscall.ENOTDIR)
}

// pollWorktrees compares each registered worktree's signature to its last
// seen value and emits repo:changed on differences. A worktree whose HEAD
// has vanished is dropped silently; removal is announced by its caller.
func (iw *ideaWatcher) pollWorktrees() {
	iw.mu.Lock()
	snap := make(map[string]worktreeKey, len(iw.worktreeAdmin))
	for p, k := range iw.worktreeAdmin {
		snap[p] = k
	}
	iw.mu.Unlock()

	for admin, key := range snap {
		sig, err := headSignature(admin)
		if errors.Is(err, fs.ErrNotExist) {
			iw.mu.Lock()
			if iw.worktreeAdmin[admin] == key {
				delete(iw.worktreeAdmin, admin)
				delete(iw.worktreeSig, admin)
			}
			iw.mu.Unlock()
			continue
		}
		if err != nil {
			slog.Warn("watcher: polling worktree HEAD",
				slog.String("slug", key.Slug), slog.String("name", key.Name), slog.Any("err", err))
			continue
		}
		iw.mu.Lock()
		old, tracked := iw.worktreeSig[admin]
		changed := tracked && old != sig && iw.worktreeAdmin[admin] == key
		if changed {
			iw.worktreeSig[admin] = sig
		}
		iw.mu.Unlock()
		if changed {
			iw.emit(EventRepoChanged, RepoChangedPayload(key))
		}
	}
}

// run consumes fsnotify events until ctx is done.
func (iw *ideaWatcher) run(ctx context.Context) {
	var tick <-chan time.Time
	if iw.pollInterval > 0 {
		t := time.NewTicker(iw.pollInterval)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-tick:
			iw.pollWorktrees()
		case <-ctx.Done():
			_ = iw.w.Close()
			iw.flushTimers()
			return
		case ev, ok := <-iw.w.Events:
			if !ok {
				iw.flushTimers()
				return
			}
			iw.handleEvent(ev)
		case err, ok := <-iw.w.Errors:
			if !ok {
				return
			}
			slog.Warn("watcher error", slog.Any("err", err))
		}
	}
}

// handleEvent classifies an event and schedules a debounced emit, routing
// to idea:changed based on the event path's slug parent.
func (iw *ideaWatcher) handleEvent(ev fsnotify.Event) {
	rel, err := filepath.Rel(iw.rootDir, ev.Name)
	if err != nil || rel == "." || strings.HasPrefix(rel, "..") {
		return
	}

	parts := strings.SplitN(rel, string(filepath.Separator), 2)
	slug := parts[0]
	if slug == "" || strings.HasPrefix(slug, ".") {
		return
	}

	// Top-level config.json: hot-swap the store's cached values rather
	// than treating it as an idea-changed event. Skips when reloadConfig
	// is nil (test wiring or platforms that opt out).
	if len(parts) == 1 && slug == configFilename {
		if iw.reloadConfig != nil && (ev.Has(fsnotify.Write) || ev.Has(fsnotify.Create)) {
			if err := iw.reloadConfig(); err != nil {
				slog.Warn("watcher: reloading config.json", slog.Any("err", err))
			} else {
				slog.Info("watcher: reloaded config.json")
			}
		}
		return
	}

	// Top-level event: idea dir created or removed.
	if len(parts) == 1 {
		if ev.Has(fsnotify.Create) {
			full := filepath.Join(iw.rootDir, slug)
			info, err := os.Stat(full)
			if err == nil && info.IsDir() {
				if addErr := iw.w.Add(full); addErr != nil {
					slog.Warn("watcher: failed to watch new idea dir",
						slog.String("slug", slug), slog.Any("err", addErr))
				}
			}
		}
		// Remove/Rename: fsnotify auto-cleans the watch; nothing to do.
		iw.scheduleEmit(slug)
		return
	}

	// Path inside an idea dir.
	filename := filepath.Base(rel)
	if shouldIgnore(filename) {
		return
	}

	// Skip changes deep inside repos/ — those are agent edits to worktree
	// contents and don't reflect user-visible idea state. Branch switches
	// inside repos/ are detected by pollWorktrees.
	// sessions/ is intentionally NOT skipped: session record writes drive
	// the sidebar status icons, and the existing 500ms debounce keeps a
	// burst of hook-driven writes from amplifying.
	sub := parts[1]
	if strings.HasPrefix(sub, "repos"+string(filepath.Separator)) {
		// A new worktree directory created directly under repos/ (e.g. via
		// `ideate repo link` from the CLI while the app is running) needs to
		// be registered for polling. Detect new top-level repos/<name> directories
		// only — deeper changes are agent edit noise and stay skipped.
		repoParts := strings.Split(sub, string(filepath.Separator))
		if len(repoParts) == 2 && ev.Has(fsnotify.Create) && repoParts[1] != "" && !strings.HasPrefix(repoParts[1], ".") {
			full := filepath.Join(iw.rootDir, slug, "repos", repoParts[1])
			if info, err := os.Stat(full); err == nil && info.IsDir() {
				if addErr := iw.AddWorktree(slug, repoParts[1]); addErr != nil {
					slog.Warn("watcher: add worktree (auto)",
						slog.String("slug", slug), slog.String("name", repoParts[1]), slog.Any("err", addErr))
				}
				iw.scheduleRepoEmit(worktreeKey{Slug: slug, Name: repoParts[1]})
			}
		}
		return
	}

	iw.scheduleEmit(slug)
}

// shouldIgnore returns true for editor noise / atomic-rename temp files.
// atomicfile.Write uses a `.tmp-*` prefix; vim/.swp and .DS_Store also
// caught by the dot-prefix rule.
//
// summary.json is ignored too: it's the retired summarizer sidecar
// (the one-liner now lives on idea.md's description). Legacy files may
// still sit on disk until migration folds them in; ignoring them keeps
// a stale sidecar from emitting idea:changed.
func shouldIgnore(filename string) bool {
	if filename == "" || filename[0] == '.' {
		return true
	}
	if strings.HasSuffix(filename, "~") {
		return true
	}
	if filename == "summary.json" {
		return true
	}
	return false
}

// scheduleEmit debounces idea-changed emits per slug.
func (iw *ideaWatcher) scheduleEmit(slug string) {
	key := "idea:" + slug
	iw.mu.Lock()
	defer iw.mu.Unlock()

	if t, ok := iw.debouncer[key]; ok {
		t.Stop()
	}
	iw.debouncer[key] = time.AfterFunc(debounceWindow, func() {
		iw.mu.Lock()
		delete(iw.debouncer, key)
		iw.mu.Unlock()
		iw.emit(EventIdeaChanged, IdeaChangedPayload{Slug: slug})
	})
}

// scheduleRepoEmit debounces repo-changed emits per (slug, name).
func (iw *ideaWatcher) scheduleRepoEmit(wk worktreeKey) {
	key := "repo:" + wk.Slug + "/" + wk.Name
	iw.mu.Lock()
	defer iw.mu.Unlock()

	if t, ok := iw.debouncer[key]; ok {
		t.Stop()
	}
	iw.debouncer[key] = time.AfterFunc(debounceWindow, func() {
		iw.mu.Lock()
		delete(iw.debouncer, key)
		iw.mu.Unlock()
		iw.emit(EventRepoChanged, RepoChangedPayload(wk))
	})
}

// flushTimers stops pending debouncer timers (called on shutdown so we
// don't leak emit callbacks after the Wails runtime is gone).
func (iw *ideaWatcher) flushTimers() {
	iw.mu.Lock()
	defer iw.mu.Unlock()
	for key, t := range iw.debouncer {
		t.Stop()
		delete(iw.debouncer, key)
	}
}
