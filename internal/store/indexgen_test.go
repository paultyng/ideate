package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/paultyng/ideate/internal/model"
)

func TestIndexGenerated(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	alpha := &model.Idea{
		Name:        "Alpha Idea",
		Description: "The first idea about widgets.",
		Status:      model.StatusPaused,
		Body:        "Alpha body.\n",
	}
	beta := &model.Idea{
		Name:        "Beta Idea",
		Description: "The second idea about gadgets.",
		Status:      model.StatusPaused,
		Body:        "Beta body.\n",
	}
	if err := s.Create(ctx, alpha); err != nil {
		t.Fatalf("Create alpha: %v", err)
	}
	if err := s.Create(ctx, beta); err != nil {
		t.Fatalf("Create beta: %v", err)
	}

	// A non-concept sibling inside an idea must never be indexed.
	repoReadme := filepath.Join(dir, alpha.Slug, reposDir, "foo", "README.md")
	if err := os.MkdirAll(filepath.Dir(repoReadme), 0o755); err != nil {
		t.Fatalf("mkdir repos: %v", err)
	}
	if err := os.WriteFile(repoReadme, []byte("# repo readme\n"), 0o644); err != nil {
		t.Fatalf("write repo readme: %v", err)
	}
	sessionJSON := filepath.Join(dir, alpha.Slug, sessionsDir, "sess.json")
	if err := os.WriteFile(sessionJSON, []byte("{}\n"), 0o644); err != nil {
		t.Fatalf("write session json: %v", err)
	}
	// Regenerate again so the just-added siblings would have a chance to leak.
	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}

	// Root index.md: okf_version stamped, both ideas listed with descriptions.
	rootIdx := readFile(t, filepath.Join(dir, "index.md"))
	if !strings.Contains(rootIdx, "okf_version:") {
		t.Errorf("root index.md missing okf_version frontmatter:\n%s", rootIdx)
	}
	if !strings.Contains(rootIdx, okfBundleVersion) {
		t.Errorf("root index.md missing version %q:\n%s", okfBundleVersion, rootIdx)
	}
	for _, want := range []string{alpha.Slug, beta.Slug, alpha.Description, beta.Description} {
		if !strings.Contains(rootIdx, want) {
			t.Errorf("root index.md missing %q:\n%s", want, rootIdx)
		}
	}
	// The excluded sibling must not leak into any listing.
	if strings.Contains(rootIdx, "README") || strings.Contains(rootIdx, "repo readme") {
		t.Errorf("root index.md leaked excluded repo content:\n%s", rootIdx)
	}

	// Per-idea index.md lists that idea's idea.md concept.
	alphaIdx := readFile(t, filepath.Join(dir, alpha.Slug, indexFilename))
	if !strings.Contains(alphaIdx, "idea.md") {
		t.Errorf("alpha index.md does not list idea.md:\n%s", alphaIdx)
	}
	if !strings.Contains(alphaIdx, alpha.Name) {
		t.Errorf("alpha index.md missing idea title %q:\n%s", alpha.Name, alphaIdx)
	}
	if strings.Contains(alphaIdx, "okf_version:") {
		t.Errorf("per-idea index.md must not carry frontmatter:\n%s", alphaIdx)
	}

	// No index.md should be generated inside an excluded directory.
	if _, err := os.Stat(filepath.Join(dir, alpha.Slug, reposDir, indexFilename)); !os.IsNotExist(err) {
		t.Errorf("index.md unexpectedly generated under repos/: err=%v", err)
	}
}

// A *.md symlink inside an idea must be dropped from the bundle view: os.DirFS
// follows symlinks, so without the DirEntry symlink check the target's content
// would be ingested and rendered into index.md.
func TestBundleExcludeSkipsSymlink(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	idea := &model.Idea{Name: "Alpha Idea", Description: "First.", Body: "b\n"}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}

	const secret = "TOPSECRET-symlink-target-content"
	secretPath := filepath.Join(dir, "secret-target.md")
	if err := os.WriteFile(secretPath, []byte("# leak\n"+secret+"\n"), 0o644); err != nil {
		t.Fatalf("write secret: %v", err)
	}
	linkPath := filepath.Join(dir, idea.Slug, "leak.md")
	if err := os.Symlink(secretPath, linkPath); err != nil {
		t.Skipf("symlinks unsupported: %v", err)
	}

	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}

	ideaIdx := readFile(t, filepath.Join(dir, idea.Slug, indexFilename))
	if strings.Contains(ideaIdx, "leak.md") || strings.Contains(ideaIdx, secret) {
		t.Errorf("index.md leaked symlink target:\n%s", ideaIdx)
	}
	rootIdx := readFile(t, filepath.Join(dir, "index.md"))
	if strings.Contains(rootIdx, secret) {
		t.Errorf("root index.md leaked symlink target:\n%s", rootIdx)
	}
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}

func assertNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("%s unexpectedly exists: err=%v", path, err)
	}
}

// Dot-dirs and nested git checkouts inside an idea must never receive an
// index.md, while ordinary content subdirs still do.
func TestIndexSkipsDotDirsAndCheckouts(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	idea := &model.Idea{Name: "Alpha Idea", Description: "First.", Body: "b\n"}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	base := filepath.Join(dir, idea.Slug)
	md := "# doc\n\nbody\n"
	writeFile(t, filepath.Join(base, ".reviews", "r.md"), md)
	writeFile(t, filepath.Join(base, ".worktrees", "x", "w.md"), md)
	writeFile(t, filepath.Join(base, ".worktrees", "x", "sub", "w2.md"), md)
	writeFile(t, filepath.Join(base, "somecheckout", ".git"), "gitdir: /nowhere\n")
	writeFile(t, filepath.Join(base, "somecheckout", "c.md"), md)
	writeFile(t, filepath.Join(base, "somecheckout", "sub", "c2.md"), md)
	writeFile(t, filepath.Join(base, "notes", "n.md"), md)
	writeFile(t, filepath.Join(base, "gitdircheckout", ".git", "HEAD"), "ref: x\n")
	writeFile(t, filepath.Join(base, "gitdircheckout", "g.md"), md)

	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}

	for _, p := range []string{
		".reviews", ".worktrees", filepath.Join(".worktrees", "x"), filepath.Join(".worktrees", "x", "sub"),
		"somecheckout", filepath.Join("somecheckout", "sub"), "gitdircheckout",
	} {
		assertNoFile(t, filepath.Join(base, p, indexFilename))
	}
	if _, err := os.Stat(filepath.Join(base, "notes", indexFilename)); err != nil {
		t.Errorf("notes/index.md missing: %v", err)
	}
	if rootIdx := readFile(t, filepath.Join(dir, indexFilename)); !strings.Contains(rootIdx, idea.Slug) {
		t.Errorf("root index.md missing idea:\n%s", rootIdx)
	}
}

// An idea dir that is itself a git repo is still an idea, not a checkout.
func TestIndexKeepsIdeaThatIsGitRepo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	idea := &model.Idea{Name: "Repo Idea", Description: "Is a repo.", Body: "b\n"}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	writeFile(t, filepath.Join(dir, idea.Slug, ".git", "HEAD"), "ref: x\n")
	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}
	if rootIdx := readFile(t, filepath.Join(dir, indexFilename)); !strings.Contains(rootIdx, idea.Slug) {
		t.Errorf("root index.md dropped git-repo idea:\n%s", rootIdx)
	}
	readFile(t, filepath.Join(dir, idea.Slug, indexFilename))
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("reading %s: %v", path, err)
	}
	return string(data)
}

// A git-repo idea indexes only its own top-level *.md: repo subdirs get no
// index.md (which could overwrite tracked files), yet the idea stays listed.
func TestIndexRepoIdeaSkipsSubdirs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	idea := &model.Idea{Name: "Repo Idea", Description: "Is a repo.", Body: "b\n"}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	base := filepath.Join(dir, idea.Slug)
	writeFile(t, filepath.Join(base, ".git", "HEAD"), "ref: x\n")
	writeFile(t, filepath.Join(base, "docs", "x.md"), "# doc\n")
	writeFile(t, filepath.Join(base, "node_modules", "p", "y.md"), "# dep\n")
	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}
	assertNoFile(t, filepath.Join(base, "docs", indexFilename))
	assertNoFile(t, filepath.Join(base, "node_modules", "p", indexFilename))
	if rootIdx := readFile(t, filepath.Join(dir, indexFilename)); !strings.Contains(rootIdx, idea.Slug) {
		t.Errorf("root index.md missing repo idea:\n%s", rootIdx)
	}
}

// A hand-written index.md is never overwritten, even in a normal subdir.
func TestIndexKeepsHandWrittenIndex(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	idea := &model.Idea{Name: "Alpha Idea", Description: "First.", Body: "b\n"}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	notes := filepath.Join(dir, idea.Slug, "notes")
	const hand = "# Notes\n\nHand-written prose.\n"
	writeFile(t, filepath.Join(notes, "n.md"), "# n\n")
	writeFile(t, filepath.Join(notes, indexFilename), hand)
	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}
	if got := readFile(t, filepath.Join(notes, indexFilename)); got != hand {
		t.Errorf("hand-written index.md overwritten:\n%s", got)
	}
}

// Fixtures are shared with scripts/cleanup-stray-index_test.sh so the Go and
// shell shape checks cannot drift: ok-* must pass, bad-* must fail.
func TestIsGeneratedIndex(t *testing.T) {
	t.Parallel()
	var files []string
	for _, pat := range []string{"ok-*.md", "bad-*.md"} {
		m, err := filepath.Glob("../../scripts/testdata/index-shape/" + pat)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, m...)
	}
	if len(files) == 0 {
		t.Fatal("no shared fixtures found")
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		want := strings.HasPrefix(filepath.Base(f), "ok-")
		if got := isGeneratedIndex(data); got != want {
			t.Errorf("%s: got %v, want %v", filepath.Base(f), got, want)
		}
	}
}

// Every index the app emits must pass its own overwrite guard, whatever the
// idea names and descriptions contain; otherwise that index.md freezes.
func TestEmittedIndexesPassGeneratedCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	names := []string{
		"plain", "has ] bracket", "has [ open", "paren ) and (x)", "multi\nline name",
		"crlf\r\nname", "日本語 ünï", "] [ ) ( * # -", "trailing space ",
	}
	descs := []string{
		"", "simple", "with ] and ) and [", "multi\nline\ndescription", "crlf\r\ndesc",
		"# looks like heading\n* [fake](x.md)", "unicode 説明 ✓", "  padded  ",
	}
	for i, n := range names {
		idea := &model.Idea{Name: n, Description: descs[i%len(descs)], Body: "b\n"}
		if err := s.Create(ctx, idea); err != nil {
			t.Fatalf("Create %q: %v", n, err)
		}
	}
	for i := range descs {
		idea := &model.Idea{Name: "d" + strings.Repeat("x", i+1), Description: descs[i], Body: "b\n"}
		if err := s.Create(ctx, idea); err != nil {
			t.Fatalf("Create desc %q: %v", descs[i], err)
		}
	}
	types := []string{"a\\nb", " ", "t ] [ )", "x\\r\\ny"}
	for i, ty := range types {
		writeFile(t, filepath.Join(dir, "loose", fmt.Sprintf("c%d.md", i)),
			fmt.Sprintf("---\ntype: \"%s\"\ntitle: \"Fix [beta] ] login %d\"\ndescription: \"d\\ne\"\n---\nbody\n", ty, i))
	}
	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}
	// A second pass proves the first pass's output was not frozen out.
	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes (2nd): %v", err)
	}

	var n int
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || d.Name() != indexFilename {
			return err
		}
		n++
		if !isGeneratedIndex([]byte(readFile(t, p))) {
			t.Errorf("emitted index fails isGeneratedIndex: %s\n%s", p, readFile(t, p))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if n < len(names) {
		t.Errorf("only %d index.md files found", n)
	}
}

// A repo idea still indexes its context/ concepts.
func TestIndexRepoIdeaKeepsContext(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	idea := &model.Idea{Name: "Repo Idea", Description: "Is a repo.", Body: "b\n"}
	if err := s.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	base := filepath.Join(dir, idea.Slug)
	writeFile(t, filepath.Join(base, ".git", "HEAD"), "ref: x\n")
	writeFile(t, filepath.Join(base, "context", "c.md"), "# ctx\n")
	writeFile(t, filepath.Join(base, "docs", "x.md"), "# doc\n")
	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}
	if got := readFile(t, filepath.Join(base, indexFilename)); !strings.Contains(got, "context") {
		t.Errorf("idea index.md dropped context/:\n%s", got)
	}
	readFile(t, filepath.Join(base, "context", indexFilename))
	assertNoFile(t, filepath.Join(base, "docs", indexFilename))
}

// The root index keeps entries whose title has "]" or link has ")", stays
// generated-shaped, and keeps updating on later writes.
func TestRootIndexKeepsTrickyEntries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, dir := newTestStore(t)

	writeFile(t, filepath.Join(dir, "a.md"), "---\ntype: note\ntitle: \"Fix [beta] login\"\n---\nbody\n")
	writeFile(t, filepath.Join(dir, "b (1).md"), "---\ntype: note\ntitle: B\n---\nbody\n")
	if err := s.regenerateIndexes(); err != nil {
		t.Fatalf("regenerateIndexes: %v", err)
	}
	root := filepath.Join(dir, indexFilename)
	got := readFile(t, root)
	for _, want := range []string{"---\nokf_version: \"0.2\"\n---\n\n", "* [Fix [beta] login](a.md)", "(b (1).md)"} {
		if !strings.Contains(got, want) {
			t.Errorf("root index missing %q:\n%s", want, got)
		}
	}
	if !isGeneratedIndex([]byte(got)) {
		t.Fatalf("root index fails isGeneratedIndex:\n%s", got)
	}

	if err := s.Create(ctx, &model.Idea{Name: "Later Idea", Description: "d", Body: "b\n"}); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if got := readFile(t, root); !strings.Contains(got, "(later-idea/index.md)") {
		t.Errorf("root index not updated after write:\n%s", got)
	}
}
