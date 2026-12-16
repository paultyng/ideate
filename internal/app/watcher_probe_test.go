//go:build watcherprobe

package app

import (
	"context"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/paultyng/ideate/internal/model"
	"github.com/paultyng/ideate/internal/store"
)

// Measurement harness for the watcher CPU/fd burn (backlog 730fa165).
// Not run by `task test`; needs -tags watcherprobe.
//
//	go test -tags watcherprobe -run TestWatcherProbe -v -timeout 30m \
//	  -cpuprofile cpu.out ./internal/app/
//
// Knobs (env): PROBE_IDEAS, PROBE_WORKTREES, PROBE_CHURN_SEC, PROBE_IDLE_SEC,
// PROBE_OPS_PER_SEC (git ops across all worktrees), PROBE_SESSION_WRITES_PER_SEC (default 10; above 2x ideas/s each slug is
// written faster than the 500ms debounce and its emits starve), PROBE_ONLY (letters, e.g. EF).

func probeEnvInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v > 0 {
		return v
	}
	return def
}

func probeGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v in %s: %v\n%s", args, dir, err, out)
	}
	return string(out)
}

func openFDs(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir("/dev/fd")
	if err != nil {
		t.Fatalf("reading /dev/fd: %v", err)
	}
	return len(entries)
}

func cpuNow(t *testing.T) time.Duration {
	t.Helper()
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		t.Fatalf("getrusage: %v", err)
	}
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

type probeCounters struct {
	mu        sync.Mutex
	emits     map[string]int
	listRepos atomic.Int64
}

func (c *probeCounters) snapshot() (map[string]int, int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := make(map[string]int, len(c.emits))
	for k, v := range c.emits {
		m[k] = v
	}
	return m, c.listRepos.Load()
}

type probeWorktree struct {
	slug, name, path string
	mu               sync.Mutex // serializes git in one worktree (index.lock)
	flip             bool
}

type window struct {
	label       string
	dur         time.Duration
	cpu         time.Duration
	emitsPerSec map[string]float64
	listPerSec  float64
}

func (w window) String() string {
	return fmt.Sprintf("%-10s cpu=%5.1f%% of 1 core  repo:changed/s=%6.2f  idea:changed/s=%6.2f  ListRepos/s=%6.2f",
		w.label, 100*w.cpu.Seconds()/w.dur.Seconds(),
		w.emitsPerSec[EventRepoChanged], w.emitsPerSec[EventIdeaChanged], w.listPerSec)
}

func measure(t *testing.T, c *probeCounters, label string, dur time.Duration, during func(ctx context.Context)) window {
	t.Helper()
	e0, l0 := c.snapshot()
	cpu0 := cpuNow(t)
	start := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), dur)
	defer cancel()
	if during != nil {
		during(ctx)
	}
	<-ctx.Done()
	el := time.Since(start)
	cpu := cpuNow(t) - cpu0
	e1, l1 := c.snapshot()
	w := window{label: label, dur: el, cpu: cpu, emitsPerSec: map[string]float64{}, listPerSec: float64(l1-l0) / el.Seconds()}
	for k, v := range e1 {
		w.emitsPerSec[k] = float64(v-e0[k]) / el.Seconds()
	}
	return w
}

// gitChurn runs ops at a fixed total rate across worktrees until ctx ends.
func gitChurn(ctx context.Context, t *testing.T, wts []*probeWorktree, opsPerSec int, statusOnly bool) {
	var wg sync.WaitGroup
	const workers = 4
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(seed int64) {
			defer wg.Done()
			rng := rand.New(rand.NewSource(seed))
			tick := time.NewTicker(time.Second * workers / time.Duration(opsPerSec))
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
				}
				wt := wts[rng.Intn(len(wts))]
				wt.mu.Lock()
				op := []string{"status"}
				if !statusOnly {
					switch rng.Intn(4) {
					case 0:
						op = []string{"commit", "--allow-empty", "-q", "-m", "probe"}
					case 1:
						if wt.flip {
							op = []string{"checkout", "-q", "-"}
						} else {
							op = []string{"checkout", "-q", "-b", fmt.Sprintf("probe-%d", rng.Int())}
						}
						wt.flip = !wt.flip
					case 2:
						op = []string{"status", "--porcelain"}
					case 3:
						op = []string{"fetch", "-q", "origin"}
					}
				}
				cmd := exec.Command("git", op...)
				cmd.Dir = wt.path
				_ = cmd.Run() // churn noise; failures (e.g. lock races) are fine
				wt.mu.Unlock()
			}
		}(int64(w) + 1)
	}
	wg.Wait()
}

func TestWatcherProbe(t *testing.T) {
	nIdeas := probeEnvInt("PROBE_IDEAS", 20)
	nWT := probeEnvInt("PROBE_WORKTREES", 8)
	churnDur := time.Duration(probeEnvInt("PROBE_CHURN_SEC", 30)) * time.Second
	idleDur := time.Duration(probeEnvInt("PROBE_IDLE_SEC", 10)) * time.Second
	opsPerSec := probeEnvInt("PROBE_OPS_PER_SEC", 20)
	sessWrites := probeEnvInt("PROBE_SESSION_WRITES_PER_SEC", 10)

	base := t.TempDir()
	home := filepath.Join(base, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(home, ".gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("GIT_AUTHOR_NAME", "probe")
	t.Setenv("GIT_AUTHOR_EMAIL", "probe@example.com")
	t.Setenv("GIT_COMMITTER_NAME", "probe")
	t.Setenv("GIT_COMMITTER_EMAIL", "probe@example.com")
	if err := os.WriteFile(filepath.Join(home, ".gitconfig"),
		[]byte("[commit]\n\tgpgsign = false\n[init]\n\tdefaultBranch = main\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Local bare remote + nWT canonical clones (worktree names within one
	// idea must differ, and git keys admin dirs by leaf under each canonical).
	bare := filepath.Join(base, "remote.git")
	seed := filepath.Join(base, "seed")
	probeGit(t, base, "init", "-q", "--bare", bare)
	probeGit(t, base, "init", "-q", seed)
	if err := os.WriteFile(filepath.Join(seed, "README.md"), []byte("probe\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	probeGit(t, seed, "add", ".")
	probeGit(t, seed, "commit", "-q", "-m", "init")
	probeGit(t, seed, "remote", "add", "origin", bare)
	probeGit(t, seed, "push", "-q", "origin", "main")
	canon := make([]string, nWT)
	for j := range canon {
		canon[j] = filepath.Join(base, fmt.Sprintf("canon%d", j))
		probeGit(t, base, "clone", "-q", bare, canon[j])
	}

	ideasDir := filepath.Join(base, "ideas")
	if err := os.MkdirAll(ideasDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fs := store.NewFSStore(ideasDir, filepath.Join(base, "reviews"), "probe/", "origin/main")
	ctx := context.Background()

	var wts []*probeWorktree
	var slugs []string
	setupStart := time.Now()
	for i := 0; i < nIdeas; i++ {
		idea := &model.Idea{Name: fmt.Sprintf("probe idea %02d", i), Status: model.StatusActive}
		if err := fs.Create(ctx, idea); err != nil {
			t.Fatalf("Create idea: %v", err)
		}
		slugs = append(slugs, idea.Slug)
		for j := 0; j < nWT; j++ {
			name, err := fs.LinkRepo(ctx, idea.Slug, canon[j], "", fmt.Sprintf("r%d-%d", j, i))
			if err != nil {
				t.Fatalf("LinkRepo: %v", err)
			}
			wts = append(wts, &probeWorktree{slug: idea.Slug, name: name,
				path: filepath.Join(ideasDir, idea.Slug, "repos", name)})
		}
	}
	t.Logf("setup: %d ideas x %d worktrees = %d worktrees in %v", nIdeas, nWT, len(wts), time.Since(setupStart).Round(time.Millisecond))

	type scenario struct {
		name       string
		consumer   bool
		statusOnly bool
		writeDir   string // non-empty: write-loop into <idea>/<writeDir> instead of git churn
		churn      time.Duration
	}
	scenarios := []scenario{
		{"A consumer=on  churn=all", true, false, "", churnDur},
		{"B consumer=off churn=all", false, false, "", churnDur},
		{"C consumer=on  churn=status", true, true, "", churnDur},
		{"D consumer=off churn=status", false, true, "", churnDur},
		{"E writes to <idea>/sessions/ (H3)", true, false, "sessions", churnDur / 3},
		{"F control: writes to <idea>/ (H3)", true, false, ".", churnDur / 3},
	}

	fdBaseline := openFDs(t)
	var fdAfterFirst int
	var summary []string

	for _, sc := range scenarios {
		if only := os.Getenv("PROBE_ONLY"); only != "" && !strings.Contains(only, sc.name[:1]) {
			continue
		}
		c := &probeCounters{emits: map[string]int{}}
		emit := func(event string, data any) {
			c.mu.Lock()
			c.emits[event]++
			c.mu.Unlock()
			if sc.consumer && event == EventRepoChanged {
				p := data.(RepoChangedPayload)
				c.listRepos.Add(1)
				_, _ = fs.ListRepos(context.Background(), p.Slug)
			}
		}

		fdBefore := openFDs(t)
		wctx, cancel := context.WithCancel(context.Background())
		iw, err := startWatcher(wctx, ideasDir, emit, nil)
		if err != nil {
			t.Fatalf("startWatcher: %v", err)
		}
		fdAfter := openFDs(t)
		if fdAfterFirst == 0 {
			fdAfterFirst = fdAfter
			var entries int
			_ = filepath.WalkDir(ideasDir, func(string, os.DirEntry, error) error { return nil })
			iw.mu.Lock()
			for admin := range iw.worktreeAdmin {
				es, _ := os.ReadDir(admin)
				entries += len(es) + 1
			}
			iw.mu.Unlock()
			ideaEntries := 1 // root
			rootEntries, _ := os.ReadDir(ideasDir)
			ideaEntries += len(rootEntries)
			for _, s := range slugs {
				es, _ := os.ReadDir(filepath.Join(ideasDir, s))
				ideaEntries += len(es)
			}
			t.Logf("H1: fds before startWatcher=%d after=%d delta=%d (baseline before setup consumers=%d); "+
				"expected from entries: admin dirs (%d dirs)=%d + root/idea dirs=%d => %d",
				fdBefore, fdAfter, fdAfter-fdBefore, fdBaseline,
				len(wts), entries, ideaEntries, entries+ideaEntries)
		}
		// Let the kqueue seed settle; the initial scan can emit.
		time.Sleep(2 * debounceWindow)

		var churnW window
		if sc.writeDir != "" {
			churnW = measure(t, c, "writes", sc.churn, func(cctx context.Context) {
				go func() {
					tick := time.NewTicker(time.Second / time.Duration(sessWrites))
					defer tick.Stop()
					n := 0
					for {
						select {
						case <-cctx.Done():
							return
						case <-tick.C:
						}
						p := filepath.Join(ideasDir, slugs[n%len(slugs)], sc.writeDir, fmt.Sprintf("probe-%d.json", n%7))
						_ = os.WriteFile(p, []byte(fmt.Sprintf(`{"n":%d}`, n)), 0o644)
						n++
					}
				}()
			})
		} else {
			churnW = measure(t, c, "churn", sc.churn, func(cctx context.Context) {
				go gitChurn(cctx, t, wts, opsPerSec, sc.statusOnly)
			})
		}
		// Let in-flight git ops and debounce timers drain before the idle window.
		time.Sleep(2 * debounceWindow)
		idleW := measure(t, c, "idle", idleDur, nil)

		line := fmt.Sprintf("%s\n    %s\n    %s", sc.name, churnW, idleW)
		summary = append(summary, line)
		t.Log(line)

		cancel()
		time.Sleep(time.Second) // let the watcher close its kqueue fds
	}

	var keys []string
	t.Log("=== FINDINGS ===")
	t.Logf("fds: baseline=%d, with watcher=%d (watcher share=%d for %d worktrees => %.1f fds/worktree)",
		fdBaseline, fdAfterFirst, fdAfterFirst-fdBaseline, len(wts), float64(fdAfterFirst-fdBaseline)/float64(len(wts)))
	keys = append(keys, summary...)
	sort.Strings(keys)
	for _, s := range keys {
		t.Log(s)
	}
	t.Log("H4: run `go tool pprof -top -cum -focus=matchWorktree cpu.out` for matchWorktree share")
}
