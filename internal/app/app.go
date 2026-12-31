package app

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/paultyng/ideate/internal/agent"
	"github.com/paultyng/ideate/internal/agent/summarizer"
	"github.com/paultyng/ideate/internal/claudecode"
	"github.com/paultyng/ideate/internal/claudetrust"
	ideatecfg "github.com/paultyng/ideate/internal/config"
	"github.com/paultyng/ideate/internal/ipc"
	ideateMCP "github.com/paultyng/ideate/internal/mcp"
	"github.com/paultyng/ideate/internal/model"
	"github.com/paultyng/ideate/internal/pubsub"
	"github.com/paultyng/ideate/internal/repo"
	"github.com/paultyng/ideate/internal/service"
	"github.com/paultyng/ideate/internal/sleep"
	"github.com/paultyng/ideate/internal/store"
)

// LaunchConfig describes the initial view to open when the app starts.
// Populated from CLI flags when a subcommand is used to launch the app directly.
type LaunchConfig struct {
	View   string            `json:"view"`
	Params map[string]string `json:"params,omitempty"`
	// Standalone is true when the app was launched for a single-purpose flow
	// (e.g. `ideate review diff start` with no running daemon). Single-purpose
	// flows can quit the app on completion; long-running daemon flows must not.
	Standalone bool `json:"standalone,omitempty"`
	// PreventSleep, when true, flips the in-app sleep-inhibitor toggle to ON
	// immediately at Startup. Driven by the CLI --prevent-sleep flag for users
	// who want long-running sessions to keep the Mac awake without first
	// reaching for the footer toggle. The toggle remains user-controllable from
	// the footer either way.
	PreventSleep bool `json:"prevent_sleep,omitempty"`
}

// StatusInfo is the response from GetAppStatus, displayed in the frontend footer.
type StatusInfo struct {
	Version string `json:"version"`
	Uptime  string `json:"uptime"`
}

// IdeaDetail wraps Idea with computed fields for the frontend.
type IdeaDetail struct {
	model.Idea
	Files []string `json:"files"`
}

// App is the Wails application struct. It holds the IPC server, agent coordinator,
// store, and provides lifecycle callbacks and bindings for the frontend.
type App struct {
	ctx            context.Context
	ipcServer      *ipc.Server
	coordinator    *agent.AgentCoordinator
	store          *store.FSStore
	svc            *service.IdeaService
	mcpManager     *ideateMCP.Manager
	resuming       sync.Map // uuid -> struct{}; per-uuid resume guard
	starting       sync.Map // slug+"\x00"+agentType -> struct{}; per-(idea,agent) start guard
	hooksHandler   claudecode.HookHandler
	events         *pubsub.Broker[pubsub.Event]
	eventBridge    chan struct{} // closed by startEventBridge to signal exit
	httpServer     *http.Server
	httpPort       int
	launchConfig   LaunchConfig
	startTime      time.Time
	savedWindowPos *windowState
	configDir      string
	ideasDir       string
	watcherCancel  context.CancelFunc
	watcher        *ideaWatcher
	forceClosing   bool // bypass BeforeClose guard after user confirms Stop & Quit
	// emitFn publishes a named event to the Wails frontend via the pubsub
	// bridge. Nil in tests (no Wails runtime); callers must guard.
	emitFn func(string, any)

	// Test seams for the startup sequence; nil in production.
	syncSessionsFn func() error
	resumeFn       func(ResumeCandidate) error

	// Sleep inhibitor: opt-in toggle that holds an OS sleep assertion
	// while at least one running session has Activity in {active,
	// waiting}. State is in-memory only — every app start defaults to
	// disabled.
	sleepMu          sync.Mutex
	sleepEnabled     bool
	sleepInhibitor   sleep.Inhibitor
	sleepCancel      func()
	sleepStop        chan struct{}
	sleepDone        chan struct{}
	sleepLastEmitted SleepState

	// Per-session viewer refcount. Drives whether session-output
	// EventsEmit fires for a given session — when no TerminalPanel
	// is mounted for it, we'd otherwise pay a base64 + JS-bridge
	// round-trip per PTY chunk for nothing. Status emits stay
	// unconditional so off-screen lifecycle changes still update
	// the global session bar.
	viewerMu      sync.Mutex
	sessionViewer map[string]int

	// summarizer regenerates the idea-level summary sidecar after
	// each SessionEnd hook. Started in startup, stopped in Shutdown.
	summarizer *summarizer.Summarizer

	// Deep-link buffer. The macOS Mac.OnUrlOpen callback can fire
	// before Startup wires up a.ctx (cold-start race), and emitting
	// to the frontend with a nil ctx panics inside Wails. URLs
	// arriving early are queued here; Startup drains them once ctx
	// is set. After that, the queue stays empty.
	deeplinkMu       sync.Mutex
	pendingDeeplinks []string
}

func New(config LaunchConfig) *App {
	configDir := ideatecfg.DefaultConfigDir()
	coord := agent.NewCoordinator(configDir)

	ideasDir := ideatecfg.DefaultIdeasDir()
	_ = os.MkdirAll(ideasDir, 0o755)
	cfg, _ := store.LoadConfig(ideasDir)
	st := store.NewFSStore(ideasDir, ideatecfg.ReviewsDir(configDir), cfg.BranchPrefix, cfg.TrackingBranch)
	st.SetSummaryBackend(cfg.Summary.Backend)
	runOKFMigration(st)

	a := &App{
		coordinator:   coord,
		store:         st,
		svc:           service.New(st, coord, ideatecfg.DefaultClaudeConfigFile()),
		launchConfig:  config,
		startTime:     time.Now(),
		configDir:     configDir,
		ideasDir:      ideasDir,
		sessionViewer: make(map[string]int),
	}

	// Register runners. ClaudeCodeRunner gets idea context via callback.
	ideaGetter := newIdeaGetter(st, ideasDir, ideatecfg.DefaultClaudeConfigFile())
	// ConfigGetter re-reads config.json on every Run() so user edits
	// (e.g. extra --add-dir paths) land on the next session start or
	// resume without an app restart.
	claudeConfigGetter := func() store.ClaudeAgent {
		c, _ := store.LoadConfig(ideasDir)
		if c == nil {
			return store.ClaudeAgent{}
		}
		return c.Agents.Claude
	}
	claudeRunner := &agent.ClaudeCodeRunner{
		IdeaGetter:   ideaGetter,
		ConfigGetter: claudeConfigGetter,
	}
	coord.RegisterRunner("claude-code", claudeRunner)
	// Claude (Debug): same runner config plus --debug, with PTY output
	// tee'd to a per-session file. IDEATE_LOG_DIR points it at
	// <repo>/logs in dev (the dir cleaned by `task clean:logs`); falls
	// back to <configDir>/logs in production.
	debugLogDir := os.Getenv("IDEATE_LOG_DIR")
	if debugLogDir == "" {
		debugLogDir = filepath.Join(configDir, "logs")
	}
	claudeDebugRunner := &agent.ClaudeCodeRunner{
		IdeaGetter:   ideaGetter,
		ConfigGetter: claudeConfigGetter,
		Debug:        true,
		DebugLogDir:  debugLogDir,
	}
	coord.RegisterRunner("claude-code-debug", claudeDebugRunner)
	registerTestAgentRunner(coord)

	return a
}

// runOKFMigration converts legacy idea.md files once, before anything else
// reads or watches the ideas dir. Failure never blocks startup: dual-read
// keeps unconverted ideas readable.
func runOKFMigration(st *store.FSStore) {
	start := time.Now()
	report, err := st.MigrateToOKF(context.Background())
	if err != nil {
		slog.Error("store: okf migration", slog.Any("err", err))
		return
	}
	for slug, ferr := range report.Failed {
		slog.Warn("store: okf migration skipped idea", slog.String("slug", slug), slog.Any("err", ferr))
	}
	if report.BackupDir == "" && report.Migrated == 0 && len(report.Failed) == 0 {
		return
	}
	slog.Info("store: okf migration",
		slog.String("backup", report.BackupDir),
		slog.Int("migrated", report.Migrated),
		slog.Int("folded", report.Folded),
		slog.Int("failed", len(report.Failed)),
		slog.Int64("ms", time.Since(start).Milliseconds()))
}

// newIdeaGetter builds the IdeaGetter callback registered with the
// Claude runner. AddDirs include the idea root plus one primary worktree
// per repo under `<idea>/repos` (Claude Code prompts to trust each
// --add-dir, so one per repo keeps prompts bounded) so Claude's per-dir
// skill discovery picks up `.claude/skills/` committed inside each repo.
// Repos are enumerated with plain file reads (no git) so session spawn
// stays fast. A failure to read the dir must not block session start;
// log + fall back to `[ideaDir]` only. With a non-empty claudeConfigFile,
// each primary worktree's repo is checked (read-only) for Claude Code trust
// and a warning is logged for untrusted ones.
func newIdeaGetter(st store.Store, ideasDir, claudeConfigFile string) func(slug string) (*agent.IdeaContext, error) {
	return func(slug string) (*agent.IdeaContext, error) {
		idea, err := st.Get(context.Background(), slug)
		if err != nil {
			return nil, err
		}
		ideaDir := filepath.Join(ideasDir, slug)
		addDirs := []string{ideaDir}
		entries, err := os.ReadDir(filepath.Join(ideaDir, "repos"))
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			slog.Warn("idea getter: listing repos failed; falling back to idea-root only",
				slog.String("slug", slug),
				slog.Any("err", err))
		default:
			primaries := primaryRepoDirs(filepath.Join(ideaDir, "repos"), entries)
			warnUntrustedRepos(claudeConfigFile, slug, primaries)
			addDirs = append(addDirs, primaries...)
		}
		return &agent.IdeaContext{
			Idea:    *idea,
			AddDirs: addDirs,
		}, nil
	}
}

// warnUntrustedRepos logs a warning for each worktree whose canonical repo
// Claude Code does not trust (session start will show a trust prompt).
// Read-only; a no-op when claudeConfigFile is empty.
func warnUntrustedRepos(claudeConfigFile, slug string, worktrees []string) {
	if claudeConfigFile == "" {
		return
	}
	ctx := context.Background()
	for _, dir := range worktrees {
		root, err := repo.Canonical(ctx, dir)
		if err != nil {
			slog.Debug("idea getter: resolving repo root for trust check",
				slog.String("slug", slug), slog.String("dir", dir), slog.Any("err", err))
			continue
		}
		key, err := claudetrust.Key(root)
		if err != nil {
			slog.Debug("idea getter: resolving repo root for trust check",
				slog.String("slug", slug), slog.String("dir", dir), slog.Any("err", err))
			continue
		}
		trusted, err := claudetrust.IsTrusted(claudeConfigFile, key)
		switch {
		case err != nil:
			slog.Warn("idea getter: reading Claude trust state failed",
				slog.String("slug", slug), slog.String("root", key), slog.Any("err", err))
		case !trusted:
			slog.Warn("repo not trusted by Claude Code; session start will prompt",
				slog.String("slug", slug), slog.String("root", key))
		}
	}
}

// primaryRepoDirs picks one directory per canonical repo among the entries of
// reposDir (sorted, as from os.ReadDir): the one named after the canonical
// repo, else the lexically first. A worktree's canonical repo comes from its
// `.git` file; clones and unreadable or unrecognized `.git` entries form their
// own group.
func primaryRepoDirs(reposDir string, entries []fs.DirEntry) []string {
	type group struct {
		base    string
		primary string
		named   bool
	}
	var order []string
	groups := map[string]*group{}
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dir := filepath.Join(reposDir, e.Name())
		key := canonicalRepo(dir)
		g, ok := groups[key]
		if !ok {
			g = &group{base: strings.TrimSuffix(filepath.Base(key), ".git"), primary: dir}
			groups[key] = g
			order = append(order, key)
		}
		if !g.named && e.Name() == g.base {
			g.primary, g.named = dir, true
		}
	}
	out := make([]string, 0, len(order))
	for _, k := range order {
		out = append(out, groups[k].primary)
	}
	return out
}

// canonicalRepo returns the common repo root for a git worktree dir, or dir
// itself when it is a clone or the `.git` file is missing or unrecognized.
func canonicalRepo(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		return dir
	}
	gitdir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return dir
	}
	gitdir = strings.TrimSpace(gitdir)
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(dir, gitdir)
	}
	gitdir = filepath.Clean(gitdir)
	common := ""
	if cd, err := os.ReadFile(filepath.Join(gitdir, "commondir")); err == nil {
		common = strings.TrimSpace(string(cd))
		if !filepath.IsAbs(common) {
			common = filepath.Join(gitdir, common)
		}
		common = filepath.Clean(common)
	} else if filepath.Base(filepath.Dir(gitdir)) == "worktrees" {
		common = filepath.Dir(filepath.Dir(gitdir))
	}
	if common == "" || common == "." || common == string(filepath.Separator) {
		return dir
	}
	if filepath.Base(common) == ".git" {
		return filepath.Dir(common)
	}
	return common
}

// Startup is called when the Wails app starts. It initializes the IPC server,
// MCP/hooks HTTP server, and sets up the agent coordinator's event handlers.
