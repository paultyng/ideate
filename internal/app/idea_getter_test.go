package app

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/paultyng/ideate/internal/agent"
	"github.com/paultyng/ideate/internal/claudetrust"
	"github.com/paultyng/ideate/internal/model"
)

func mkRepoEntry(t *testing.T, reposDir, name, gitContent string) {
	t.Helper()
	dir := filepath.Join(reposDir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if gitContent != "" {
		if err := os.WriteFile(filepath.Join(dir, ".git"), []byte(gitContent), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

func primaries(t *testing.T, reposDir string) []string {
	t.Helper()
	entries, err := os.ReadDir(reposDir)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, d := range primaryRepoDirs(reposDir, entries) {
		out = append(out, filepath.Base(d))
	}
	return out
}

func wt(common, name string) string {
	return "gitdir: " + filepath.Join(common, ".git", "worktrees", name) + "\n"
}

func TestIdeaGetter_OnePrimaryPerRepo(t *testing.T) {
	repos := t.TempDir()
	a, b := "/src/alpha", "/src/beta"
	mkRepoEntry(t, repos, "alpha-feat", wt(a, "alpha-feat"))
	mkRepoEntry(t, repos, "alpha", wt(a, "alpha"))
	mkRepoEntry(t, repos, "alpha-fix", wt(a, "alpha-fix"))
	mkRepoEntry(t, repos, "beta-x", wt(b, "beta-x"))
	if got, want := primaries(t, repos), []string{"alpha", "beta-x"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestIdeaGetter_LexicalWhenNoNameMatch(t *testing.T) {
	repos := t.TempDir()
	mkRepoEntry(t, repos, "z-wt", wt("/src/alpha", "z-wt"))
	mkRepoEntry(t, repos, "b-wt", wt("/src/alpha", "b-wt"))
	if got, want := primaries(t, repos), []string{"b-wt"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestIdeaGetter_CloneIsOwnGroup(t *testing.T) {
	repos := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repos, "clone", ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	mkRepoEntry(t, repos, "wt", wt("/src/alpha", "wt"))
	if got, want := primaries(t, repos), []string{"clone", "wt"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestIdeaGetter_UnreadableGitFallsBackToOwnGroup(t *testing.T) {
	repos := t.TempDir()
	mkRepoEntry(t, repos, "garbled", "not a gitdir line\n")
	mkRepoEntry(t, repos, "nogit", "")
	mkRepoEntry(t, repos, "relative", "gitdir: ../elsewhere\n")
	mkRepoEntry(t, repos, "wt", wt("/src/alpha", "wt"))
	if got, want := primaries(t, repos), []string{"garbled", "nogit", "relative", "wt"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestIdeaGetter_IdeaRootFirst(t *testing.T) {
	a, ideasDir := newSessionTestApp(t)
	st := a.store
	idea := &model.Idea{Name: "Getter", Status: model.StatusActive}
	if err := st.Create(a.ctx, idea); err != nil {
		t.Fatal(err)
	}
	slug := idea.Slug
	repos := filepath.Join(ideasDir, slug, "repos")
	mkRepoEntry(t, repos, "a1", wt("/src/alpha", "a1"))
	mkRepoEntry(t, repos, "a2", wt("/src/alpha", "a2"))
	ic, err := newIdeaGetter(st, ideasDir, "")(slug)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{filepath.Join(ideasDir, slug), filepath.Join(repos, "a1")}
	if !slices.Equal(ic.AddDirs, want) {
		t.Fatalf("got %v, want %v", ic.AddDirs, want)
	}
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "commit.gpgsign=false", "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...)
	cmd.Dir = dir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestIdeaGetter_BareRepoWorktreesShareGroup(t *testing.T) {
	root := t.TempDir()
	bare := filepath.Join(root, "alpha.git")
	gitRun(t, root, "init", "--bare", "-b", "main", bare)
	tree := exec.Command("git", "-C", bare, "commit-tree", "-m", "x", "4b825dc642cb6eb9a060e54bf8d69288fbee4904")
	sha, err := tree.Output()
	if err != nil {
		t.Fatal(err)
	}
	gitRun(t, bare, "update-ref", "refs/heads/main", strings.TrimSpace(string(sha)))

	repos := filepath.Join(root, "repos")
	for _, n := range []string{"alpha-feat", "alpha", "other"} {
		gitRun(t, bare, "worktree", "add", "-b", "b-"+n, filepath.Join(repos, n), "main")
	}
	if got, want := primaries(t, repos), []string{"alpha"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestIdeaGetter_NormalWorktreeGroupsViaCommondir(t *testing.T) {
	root := t.TempDir()
	main := filepath.Join(root, "alpha")
	gitRun(t, root, "init", "-b", "main", main)
	gitRun(t, main, "commit", "--allow-empty", "-m", "x")
	repos := filepath.Join(root, "repos")
	for _, n := range []string{"z", "alpha"} {
		gitRun(t, main, "worktree", "add", "-b", "b-"+n, filepath.Join(repos, n))
	}
	if got, want := primaries(t, repos), []string{"alpha"}; !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

// Not parallel: swaps the default slog logger.
func TestIdeaGetter_WarnsOnUntrustedRepos(t *testing.T) {
	a, ideasDir := newSessionTestApp(t)
	idea := &model.Idea{Name: "Trust", Status: model.StatusActive}
	if err := a.store.Create(a.ctx, idea); err != nil {
		t.Fatal(err)
	}
	reposDir := filepath.Join(ideasDir, idea.Slug, "repos")

	// trusted and untrusted repos, each with two worktrees (one warning per repo).
	roots := map[string]string{}
	for _, name := range []string{"trusted", "untrusted"} {
		main := filepath.Join(t.TempDir(), name)
		gitRun(t, filepath.Dir(main), "init", "-b", "main", main)
		gitRun(t, main, "commit", "--allow-empty", "-m", "x")
		for _, n := range []string{name, name + "-2"} {
			gitRun(t, main, "worktree", "add", "-b", "b-"+n, filepath.Join(reposDir, n))
		}
		key, err := claudetrust.Key(main)
		if err != nil {
			t.Fatal(err)
		}
		roots[name] = key
	}

	cfg := filepath.Join(t.TempDir(), "claude.json")
	if err := claudetrust.Trust(cfg, roots["trusted"]); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(cfg)

	run := func(cfgPath string) (*agent.IdeaContext, []map[string]any) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
		defer slog.SetDefault(prev)
		ic, err := newIdeaGetter(a.store, ideasDir, cfgPath)(idea.Slug)
		if err != nil {
			t.Fatal(err)
		}
		var recs []map[string]any
		for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
			if line == "" {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal([]byte(line), &rec); err != nil {
				t.Fatal(err)
			}
			recs = append(recs, rec)
		}
		return ic, recs
	}

	ic, recs := run(cfg)
	if len(ic.AddDirs) != 3 {
		t.Fatalf("AddDirs = %v", ic.AddDirs)
	}
	if len(recs) != 1 || recs[0]["level"] != "WARN" ||
		recs[0]["msg"] != "repo not trusted by Claude Code; session start will prompt" ||
		recs[0]["root"] != roots["untrusted"] {
		t.Fatalf("log records = %v", recs)
	}
	if after, _ := os.ReadFile(cfg); !bytes.Equal(before, after) {
		t.Fatal("session start modified the config")
	}

	// Disabled: no records.
	if _, recs := run(""); len(recs) != 0 {
		t.Fatalf("records with empty config path: %v", recs)
	}

	// Malformed config: warning per repo, session start still works.
	bad := filepath.Join(t.TempDir(), "bad.json")
	if err := os.WriteFile(bad, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	ic, recs = run(bad)
	if len(ic.AddDirs) != 3 || len(recs) != 2 {
		t.Fatalf("AddDirs=%v records=%v", ic.AddDirs, recs)
	}
	for _, r := range recs {
		if r["level"] != "WARN" || r["err"] == nil {
			t.Fatalf("record = %v", r)
		}
	}
}
