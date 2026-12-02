package mcp

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mark3labs/mcp-go/mcp"

	"github.com/paultyng/ideate/internal/claudetrust"
	"github.com/paultyng/ideate/internal/model"
	"github.com/paultyng/ideate/internal/service"
	"github.com/paultyng/ideate/internal/store"
)

type linkTrustEnv struct {
	mgr     *Manager
	svc     *service.IdeaService
	slug    string
	cfg     string
	repoDir string
	root    string // trust key of repoDir
}

func newLinkTrustEnv(t *testing.T, cfgContent string) linkTrustEnv {
	t.Helper()
	base := t.TempDir()
	cfg := filepath.Join(base, "claude.json")
	if cfgContent != "" {
		if err := os.WriteFile(cfg, []byte(cfgContent), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	st := store.NewFSStore(filepath.Join(base, "ideas"), filepath.Join(base, "reviews"), "pt/", "")
	svc := service.New(st, nil, cfg)
	idea := &model.Idea{Name: "Trust Me", Status: model.StatusActive}
	if err := svc.Create(context.Background(), idea); err != nil {
		t.Fatal(err)
	}
	repoDir := t.TempDir()
	initIntegrationRepo(t, repoDir, "git@github.com:foo/bar.git")
	root, err := claudetrust.Key(repoDir)
	if err != nil {
		t.Fatal(err)
	}
	resolver := &fakeResolver{mapping: map[string]string{"ses": idea.Slug}}
	return linkTrustEnv{mgr: NewManager(svc, resolver, nil), svc: svc, slug: idea.Slug, cfg: cfg, repoDir: repoDir, root: root}
}

func (e linkTrustEnv) linkSession(t *testing.T, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := e.mgr.handleLinkRepo("ses")(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (e linkTrustEnv) linkBySlug(t *testing.T, args map[string]any) *mcp.CallToolResult {
	t.Helper()
	args["slug"] = e.slug
	req := mcp.CallToolRequest{}
	req.Params.Arguments = args
	res, err := e.mgr.handleLinkRepoBySlug("")(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

type linkOut struct {
	Name         string `json:"name"`
	Trusted      bool   `json:"trusted"`
	TrustChanged bool   `json:"trust_changed"`
	TrustError   string `json:"trust_error"`
}

func decodeLink(t *testing.T, res *mcp.CallToolResult) linkOut {
	t.Helper()
	text := resultText(t, res)
	if res.IsError {
		t.Fatalf("tool error: %s", text)
	}
	var out linkOut
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("result %q is not JSON: %v", text, err)
	}
	return out
}

func (e linkTrustEnv) linkedCount(t *testing.T) int {
	t.Helper()
	repos, err := e.svc.ListRepos(context.Background(), e.slug)
	if err != nil {
		t.Fatal(err)
	}
	return len(repos)
}

func readJSON(t *testing.T, path string) map[string]any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

var linkers = map[string]func(linkTrustEnv, *testing.T, map[string]any) *mcp.CallToolResult{
	"link_repo":         linkTrustEnv.linkSession,
	"link_repo_by_slug": linkTrustEnv.linkBySlug,
}

func TestLinkRepoTrust_UntrustedRefused(t *testing.T) {
	for name, link := range linkers {
		t.Run(name, func(t *testing.T) {
			const cfg = `{"numStartups": 3}`
			e := newLinkTrustEnv(t, cfg)
			res := link(e, t, map[string]any{"path": e.repoDir, "name": "r"})
			if !res.IsError {
				t.Fatalf("expected tool error, got %s", resultText(t, res))
			}
			if text := resultText(t, res); !strings.HasPrefix(text, "repo_untrusted: "+e.root) || !strings.Contains(text, "trust_repo") {
				t.Fatalf("error text = %q", text)
			}
			if n := e.linkedCount(t); n != 0 {
				t.Fatalf("%d repos linked after refusal", n)
			}
			if _, err := os.Stat(filepath.Join(filepath.Dir(e.cfg), "ideas", e.slug, "repos", "r")); !os.IsNotExist(err) {
				t.Fatalf("worktree exists after refusal: %v", err)
			}
			if got, _ := os.ReadFile(e.cfg); string(got) != cfg {
				t.Fatalf("config modified: %s", got)
			}
		})
	}
}

func TestLinkRepoTrust_ExplicitFalseRefused(t *testing.T) {
	e := newLinkTrustEnv(t, `{}`)
	res := e.linkSession(t, map[string]any{"path": e.repoDir, "trust_repo": false})
	if !res.IsError || !strings.HasPrefix(resultText(t, res), "repo_untrusted: ") {
		t.Fatalf("got %s", resultText(t, res))
	}
}

func TestLinkRepoTrust_TrustRepoTrue(t *testing.T) {
	for name, link := range linkers {
		t.Run(name, func(t *testing.T) {
			e := newLinkTrustEnv(t, `{"numStartups": 3, "nested": {"x": [1, null]}, "projects": {"/other": {"hasTrustDialogAccepted": true, "allowedTools": ["Bash"]}}}`)
			before := readJSON(t, e.cfg)
			out := decodeLink(t, link(e, t, map[string]any{"path": e.repoDir, "name": "r", "trust_repo": true}))
			if out.Name != "r" || !out.Trusted || !out.TrustChanged || out.TrustError != "" {
				t.Fatalf("out = %+v", out)
			}
			if n := e.linkedCount(t); n != 1 {
				t.Fatalf("linked = %d", n)
			}
			if ok, err := claudetrust.IsTrusted(e.cfg, e.root); err != nil || !ok {
				t.Fatalf("IsTrusted = %v, %v", ok, err)
			}
			after := readJSON(t, e.cfg)
			projects := after["projects"].(map[string]any)
			delete(projects, e.root)
			if !reflect.DeepEqual(before, after) {
				t.Fatalf("other config changed:\nbefore %v\nafter  %v", before, after)
			}
		})
	}
}

func TestLinkRepoTrust_AlreadyTrustedLeavesConfigUntouched(t *testing.T) {
	for name, link := range linkers {
		for _, withFlag := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				e := newLinkTrustEnv(t, "")
				if err := claudetrust.Trust(e.cfg, e.root); err != nil {
					t.Fatal(err)
				}
				before, _ := os.ReadFile(e.cfg)
				args := map[string]any{"path": e.repoDir}
				if withFlag {
					args["trust_repo"] = true
				}
				out := decodeLink(t, link(e, t, args))
				if !out.Trusted || out.TrustChanged {
					t.Fatalf("out = %+v", out)
				}
				if after, _ := os.ReadFile(e.cfg); string(after) != string(before) {
					t.Fatal("config rewritten for already-trusted repo")
				}
			})
		}
	}
}

func TestLinkRepoTrust_MissingConfigFile(t *testing.T) {
	e := newLinkTrustEnv(t, "")
	if res := e.linkSession(t, map[string]any{"path": e.repoDir}); !res.IsError {
		t.Fatal("expected refusal with missing config")
	}
	out := decodeLink(t, e.linkSession(t, map[string]any{"path": e.repoDir, "trust_repo": true}))
	if !out.TrustChanged {
		t.Fatalf("out = %+v", out)
	}
	if ok, _ := claudetrust.IsTrusted(e.cfg, e.root); !ok {
		t.Fatal("not trusted after create")
	}
}

func TestLinkRepoTrust_MalformedConfigErrorsAndDoesNotLink(t *testing.T) {
	for _, flag := range []bool{false, true} {
		const bad = `{"projects": `
		e := newLinkTrustEnv(t, bad)
		res := e.linkSession(t, map[string]any{"path": e.repoDir, "trust_repo": flag})
		if !res.IsError || strings.HasPrefix(resultText(t, res), "repo_untrusted") {
			t.Fatalf("trust_repo=%v: got %s", flag, resultText(t, res))
		}
		if e.linkedCount(t) != 0 {
			t.Fatal("linked despite malformed config")
		}
		if got, _ := os.ReadFile(e.cfg); string(got) != bad {
			t.Fatalf("config modified: %s", got)
		}
	}
}

func TestLinkRepoTrust_WriteFailureKeepsLink(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	e := newLinkTrustEnv(t, `{"keep": true}`)
	dir := filepath.Dir(e.cfg)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	out := decodeLink(t, e.linkSession(t, map[string]any{"path": e.repoDir, "name": "r", "trust_repo": true}))
	if out.Trusted || out.TrustChanged || out.TrustError == "" || out.Name != "r" {
		t.Fatalf("out = %+v", out)
	}
	if e.linkedCount(t) != 1 {
		t.Fatal("link not kept")
	}
}

func TestLinkRepoTrust_WorktreeAndSymlinkResolveToCanonicalRoot(t *testing.T) {
	e := newLinkTrustEnv(t, `{}`)
	wt := filepath.Join(t.TempDir(), "wt")
	cmd := exec.Command("git", "worktree", "add", "-b", "other", wt)
	cmd.Dir = e.repoDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git worktree add: %v\n%s", err, out)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(wt, link); err != nil {
		t.Fatal(err)
	}

	res := e.linkSession(t, map[string]any{"path": link})
	if !res.IsError || !strings.HasPrefix(resultText(t, res), "repo_untrusted: "+e.root) {
		t.Fatalf("root not canonical: %s", resultText(t, res))
	}
	// Trusting via the main clone covers the worktree path too: the trust
	// check passes (the store may still reject a worktree source).
	decodeLink(t, e.linkSession(t, map[string]any{"path": e.repoDir, "trust_repo": true, "name": "main"}))
	if res := e.linkSession(t, map[string]any{"path": link, "name": "w"}); strings.HasPrefix(resultText(t, res), "repo_untrusted") {
		t.Fatalf("worktree path not covered by canonical trust: %s", resultText(t, res))
	}
}

func TestLinkRepoTrust_TrustingOneRepoDoesNotTrustAnother(t *testing.T) {
	e := newLinkTrustEnv(t, `{}`)
	decodeLink(t, e.linkSession(t, map[string]any{"path": e.repoDir, "trust_repo": true}))

	other := t.TempDir()
	initIntegrationRepo(t, other, "git@github.com:foo/baz.git")
	res := e.linkSession(t, map[string]any{"path": other})
	if !res.IsError || !strings.HasPrefix(resultText(t, res), "repo_untrusted: ") {
		t.Fatalf("second repo linked untrusted: %s", resultText(t, res))
	}
}

func TestLinkRepoTrust_FailedLinkDoesNotTrust(t *testing.T) {
	e := newLinkTrustEnv(t, `{}`)
	notRepo := t.TempDir()
	res := e.linkSession(t, map[string]any{"path": notRepo, "trust_repo": true})
	if !res.IsError {
		t.Fatal("expected error for non-repo")
	}
	if got, _ := os.ReadFile(e.cfg); string(got) != `{}` {
		t.Fatalf("config modified: %s", got)
	}
}

func TestLinkRepoTrust_ArchivedIdeaDoesNotTrust(t *testing.T) {
	e := newLinkTrustEnv(t, `{}`)
	idea, err := e.svc.Get(context.Background(), e.slug)
	if err != nil {
		t.Fatal(err)
	}
	idea.Status = model.StatusArchived
	if err := e.svc.Update(context.Background(), idea); err != nil {
		t.Fatal(err)
	}
	res := e.linkSession(t, map[string]any{"path": e.repoDir, "trust_repo": true})
	if !res.IsError {
		t.Fatal("expected archived error")
	}
	if got, _ := os.ReadFile(e.cfg); string(got) != `{}` {
		t.Fatalf("config modified: %s", got)
	}
}

func TestLinkRepoTrust_DisabledWithEmptyConfigPath(t *testing.T) {
	base := t.TempDir()
	st := store.NewFSStore(filepath.Join(base, "ideas"), filepath.Join(base, "reviews"), "pt/", "")
	svc := service.New(st, nil, "")
	idea := &model.Idea{Name: "No Trust", Status: model.StatusActive}
	if err := svc.Create(context.Background(), idea); err != nil {
		t.Fatal(err)
	}
	repoDir := t.TempDir()
	initIntegrationRepo(t, repoDir, "")
	mgr := NewManager(svc, nil, nil)
	req := mcp.CallToolRequest{}
	req.Params.Arguments = map[string]any{"slug": idea.Slug, "path": repoDir}
	res, err := mgr.handleLinkRepoBySlug("")(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	out := decodeLink(t, res)
	if !out.Trusted || out.TrustChanged {
		t.Fatalf("out = %+v", out)
	}
}

func TestLinkRepoTrust_LinkFailureDoesNotTrust(t *testing.T) {
	e := newLinkTrustEnv(t, `{}`)
	decodeLink(t, e.linkSession(t, map[string]any{"path": e.repoDir, "name": "r", "trust_repo": true}))
	before, _ := os.ReadFile(e.cfg)

	other := t.TempDir()
	initIntegrationRepo(t, other, "git@github.com:foo/baz.git")
	res := e.linkSession(t, map[string]any{"path": other, "name": "r", "trust_repo": true})
	if !res.IsError || strings.HasPrefix(resultText(t, res), "repo_untrusted") {
		t.Fatalf("expected link failure, got %s", resultText(t, res))
	}
	if after, _ := os.ReadFile(e.cfg); string(after) != string(before) {
		t.Fatalf("config changed after failed link: %s", after)
	}
	otherKey, _ := claudetrust.Key(other)
	if ok, _ := claudetrust.IsTrusted(e.cfg, otherKey); ok {
		t.Fatal("repo trusted despite failed link")
	}
}
