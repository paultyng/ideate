package repo

import (
	"bufio"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/go-git/go-billy/v6"
	"github.com/go-git/go-git/v6"
	"github.com/go-git/go-git/v6/config"
	fmtconfig "github.com/go-git/go-git/v6/plumbing/format/config"
	"github.com/go-git/go-git/v6/plumbing/format/gitignore"
)

// onlyIgnoredUntracked reports whether every untracked entry in st is ignored
// by the sources git honors, and every other entry is absent. go-git's Status
// already drops files ignored by .gitignore files, but not by a linked
// worktree's shared info/exclude or by core.excludesFile. Patterns are applied
// in git's priority order (global, info/exclude, then .gitignore files from the
// root down) so a .gitignore negation can re-include a globally ignored file.
func onlyIgnoredUntracked(wt *git.Worktree, canonical string, st git.Status) (bool, error) {
	for _, fs := range st {
		if fs.Worktree != git.Untracked || fs.Staging != git.Untracked {
			return false, nil
		}
	}

	r, err := openRepo(canonical)
	if err != nil {
		return false, err
	}
	base := globalExcludePatterns(r)
	info, err := readPatternFile(filepath.Join(canonical, ".git", "info", "exclude"))
	if err != nil {
		return false, err
	}
	base = append(base, info...)
	root, err := gitignore.DirPatterns(wt.Filesystem(), nil)
	if err != nil {
		return false, err
	}

	scopes := map[string]*gitignore.Scope{"": gitignore.NewScope(append(base, root...))}
	for path := range st {
		parts := strings.Split(strings.TrimSuffix(path, "/"), "/")
		scope, err := scopeFor(wt.Filesystem(), scopes, slices.Clone(parts[:len(parts)-1]))
		if err != nil {
			return false, err
		}
		if !scope.Match(parts, strings.HasSuffix(path, "/")) {
			return false, nil
		}
	}
	return true, nil
}

// scopeFor returns the Scope in effect inside dir, memoized in scopes.
func scopeFor(fs billy.Filesystem, scopes map[string]*gitignore.Scope, dir []string) (*gitignore.Scope, error) {
	key := strings.Join(dir, "/")
	if s, ok := scopes[key]; ok {
		return s, nil
	}
	parent, err := scopeFor(fs, scopes, dir[:len(dir)-1])
	if err != nil {
		return nil, err
	}
	s, err := parent.Descend(dir, func() ([]gitignore.Pattern, error) {
		return gitignore.DirPatterns(fs, dir)
	})
	if err != nil {
		return nil, err
	}
	scopes[key] = s
	return s, nil
}

// globalExcludePatterns returns the patterns of git's core.excludesFile, in
// git's precedence: repo config over user config over system config, falling
// back to $XDG_CONFIG_HOME/git/ignore (default ~/.config/git/ignore). Missing
// or unreadable files yield no patterns, as in git.
//
// Setups this function cannot resolve exactly (include/includeIf, worktree
// config, GIT_CONFIG_GLOBAL, GIT_CONFIG_COUNT, an explicitly empty excludesFile) yield no
// patterns: ignoring fewer files only makes a worktree read dirty.
func globalExcludePatterns(r *git.Repository) []gitignore.Pattern {
	if os.Getenv("GIT_CONFIG_GLOBAL") != "" || os.Getenv("GIT_CONFIG_COUNT") != "" {
		return nil
	}
	home, _ := os.UserHomeDir()
	xdg := os.Getenv("XDG_CONFIG_HOME")
	if xdg == "" && home != "" {
		xdg = filepath.Join(home, ".config")
	}

	var files []string
	if os.Getenv("GIT_CONFIG_NOSYSTEM") == "" {
		files = append(files, "/etc/gitconfig")
	}
	if xdg != "" {
		files = append(files, filepath.Join(xdg, "git", "config"))
	}
	if home != "" {
		files = append(files, filepath.Join(home, ".gitconfig"))
	}

	var cfgs []*fmtconfig.Config
	for _, f := range files {
		if cfg := readConfigFile(f); cfg != nil {
			cfgs = append(cfgs, cfg)
		}
	}
	local, err := r.Config()
	if err != nil {
		return nil
	}
	cfgs = append(cfgs, local.Raw)

	var excludes string
	for _, c := range cfgs {
		if c.HasSection("include") || c.HasSection("includeIf") ||
			(c.HasSection("extensions") && c.Section("extensions").HasOption("worktreeConfig")) {
			return nil
		}
		if core := c.Section("core"); core.HasOption("excludesFile") {
			excludes = core.Option("excludesFile")
			if excludes == "" {
				return nil
			}
		}
	}

	switch {
	case excludes == "" && xdg != "":
		excludes = filepath.Join(xdg, "git", "ignore")
	case strings.HasPrefix(excludes, "~/") && home != "":
		excludes = filepath.Join(home, excludes[2:])
	}
	if excludes == "" {
		return nil
	}
	ps, _ := readPatternFile(excludes)
	return ps
}

func readConfigFile(path string) *fmtconfig.Config {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()
	cfg, err := config.ReadConfig(f)
	if err != nil {
		return nil
	}
	return cfg.Raw
}

// readPatternFile parses a gitignore-format file rooted at the worktree top.
// A missing file is not an error.
func readPatternFile(path string) ([]gitignore.Pattern, error) {
	f, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	defer func() { _ = f.Close() }()

	var ps []gitignore.Pattern
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") || strings.TrimSpace(line) == "" {
			continue
		}
		ps = append(ps, gitignore.ParsePattern(line, nil))
	}
	return ps, sc.Err()
}
