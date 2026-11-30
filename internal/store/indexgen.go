package store

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	okf "github.com/paultyng/go-okf"
	"github.com/paultyng/ideate/internal/atomicfile"
)

// okfBundleVersion is stamped into the bundle-root index.md frontmatter
// (`okf_version`), the sole place frontmatter is permitted in an index.md
// (OKF v0.2 §12). It doubles as the migration gate for the bundle.
const okfBundleVersion = "0.2"

// indexFilename is the reserved OKF directory-listing file (v0.2 §8).
const indexFilename = "index.md"

// regenerateIndexes rebuilds every index.md in the ideas bundle: the
// bundle-root listing (one entry per idea) and a per-idea listing (that
// idea's concepts). It loads the bundle through the filterFS/newBundleExclude
// view so go-okf only sees concepts (idea.md, context/*.md) and never
// repos/, sessions/, or the root JSON sidecars, then persists each
// regenerated index.md atomically.
//
// The bundle-root index.md is the only one carrying frontmatter; its
// okf_version is stamped to okfBundleVersion. A nil Synthesizer is passed:
// a lone-child directory (an idea whose only concept is idea.md) reuses that
// concept's own description, so the root still lists ideas with descriptions
// without any per-directory summary synthesis for M1.
//
// Perf: this reloads and re-renders the entire bundle on every idea write.
// For M1's idea counts that is fine; a per-directory dirty-cache is a later
// item on the OKF milestone plan.
func (s *FSStore) regenerateIndexes() error {
	// Whole-bundle rebuild: serialize across all slugs so two concurrent
	// idea writes don't lost-update each other's index.md snapshot. The
	// per-slug lock the caller holds is not enough — every write rewrites
	// every index.md.
	s.indexMu.Lock()
	defer s.indexMu.Unlock()

	raw := os.DirFS(s.ideasDir)
	b, err := okf.Load(newFilterFS(raw, newBundleExclude(raw)))
	if err != nil {
		return fmt.Errorf("loading okf bundle: %w", err)
	}

	for _, c := range b.Concepts() {
		c.Type = collapseSpace(c.Type)
		c.Title = collapseSpace(c.Title)
		c.Description = collapseSpace(c.Description)
	}

	for dir, data := range b.RegenerateIndexes(nil) {
		if dir == "" {
			// Prepend the frontmatter instead of reparsing, which drops entries with ] or ) in them.
			data = append(fmt.Appendf(nil, "---\nokf_version: %q\n---\n\n", okfBundleVersion), data...)
		}
		target := filepath.Join(s.ideasDir, filepath.FromSlash(dir), indexFilename)
		if existing, rerr := os.ReadFile(target); rerr == nil {
			if !isGeneratedIndex(existing) {
				slog.Warn("not overwriting hand-written index.md", slog.String("path", target))
				continue
			}
		} else if !errors.Is(rerr, fs.ErrNotExist) {
			return fmt.Errorf("reading %s: %w", target, rerr)
		}
		if err := atomicfile.Write(target, data, 0o644); err != nil {
			return fmt.Errorf("writing %s: %w", target, err)
		}
	}
	return nil
}

// isGeneratedIndex reports whether data has the shape go-okf's Index.Bytes
// emits: optional okf_version frontmatter, an H1, then blank lines, "# "
// headings, and at least one link-shaped entry "* [title](link)[ - desc]".
// A line directly after an entry is accepted as a wrapped description
// (v0.1.7 emitted newlines) only if it starts with an ASCII letter or digit
// and not a "1." / "1)" marker; anything else is treated as hand-written.
// Link contents are not parsed. CRLF and trailing whitespace are ignored; empty or whitespace-only data counts as generated.
// scripts/cleanup-stray-index.sh implements the same check; both are tested
// against scripts/testdata/index-shape.
func isGeneratedIndex(data []byte) bool {
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " \t\r")
	}
	i := 0
	for i < len(lines) && lines[i] == "" {
		i++
	}
	if i == len(lines) {
		return true
	}
	if lines[i] == "---" && i == 0 {
		i++
		for ; i < len(lines) && lines[i] != "---"; i++ {
			if !strings.HasPrefix(lines[i], "okf_version:") {
				return false
			}
		}
		if i == len(lines) {
			return false
		}
		i++
	}
	const (
		none = iota
		heading
		entry
	)
	seen, entries, prev := false, 0, none
	for ; i < len(lines); i++ {
		l := lines[i]
		switch {
		case l == "":
			prev = none
		case strings.HasPrefix(l, "# "):
			seen, prev = true, heading
		case seen && isEntryLine(l):
			entries++
			prev = entry
		case prev == entry && isPlainContinuation(l):
		default:
			return false
		}
	}
	return entries > 0
}

// Allow-list, byte-wise: any other leading byte may open markdown a human wrote.
func isPlainContinuation(l string) bool {
	c := l[0]
	if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') {
		return false
	}
	for j := 0; j < len(l) && l[j] >= '0' && l[j] <= '9'; j++ {
		if j+1 < len(l) && (l[j+1] == '.' || l[j+1] == ')') {
			return false
		}
	}
	return true
}

func isEntryLine(l string) bool {
	return strings.HasPrefix(l, "* [") && strings.Contains(l, "](") &&
		(strings.HasSuffix(l, ")") || strings.Contains(l, ") - "))
}

// collapseSpace folds all whitespace runs (including newlines) to single
// spaces so a title or description stays on one index line.
func collapseSpace(s string) string {
	return strings.Join(strings.Fields(s), " ")
}
