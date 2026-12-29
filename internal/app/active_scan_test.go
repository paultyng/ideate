package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/paultyng/ideate/internal/model"
)

func scanFixture(t *testing.T, slugs ...string) string {
	t.Helper()
	dir := t.TempDir()
	for _, s := range slugs {
		if err := os.Mkdir(filepath.Join(dir, s), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, s := range slugs {
		if s == "d" || s == ".hidden" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, s, "idea.md"), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	// A stray file must not be treated as an idea.
	if err := os.WriteFile(filepath.Join(dir, "stray.md"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func running(uuid string, act model.SessionActivity) model.AgentSession {
	return model.AgentSession{UUID: uuid, Status: model.SessionStatusRunning, Activity: act}
}

func isRunningOrDormant(s model.AgentSession) bool {
	return s.Status == model.SessionStatusRunning || s.Status == model.SessionStatusDormant
}

func TestScanIdeasWithSessions_SkipsParsingUnmatched(t *testing.T) {
	t.Parallel()
	dir := scanFixture(t, "a", "b", "c", "d", "e", "f", ".hidden")
	sessions := map[string][]model.AgentSession{
		"a":       {running("a1", "")},
		"b":       {{UUID: "b1", Status: model.SessionStatusDormant}},
		"c":       {{UUID: "c1", Status: model.SessionStatusCompleted}},
		"d":       {running("d1", "")}, // no idea.md: skipped before listing sessions
		".hidden": {running("h1", "")}, // non-idea dir with a session
		"e":       {running("e1", "")}, // unparsable idea.md
		// f: no sessions
	}
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var calls []string
	getIdea := func(slug string) (*model.Idea, error) {
		calls = append(calls, slug)
		switch slug {
		case "a":
			return &model.Idea{Slug: "a", Updated: base}, nil
		case "b":
			return &model.Idea{Slug: "b", Updated: base.Add(time.Hour)}, nil
		}
		return nil, errors.New("unparsable")
	}
	got := scanIdeasWithSessions(dir,
		func(slug string) ([]model.AgentSession, error) { return sessions[slug], nil },
		getIdea, isRunningOrDormant)

	if len(got) != 2 || got[0].idea.Slug != "b" || got[1].idea.Slug != "a" {
		t.Fatalf("got %+v, want [b a] (Updated desc)", got)
	}
	if len(calls) != 3 {
		t.Fatalf("getIdea called %v, want exactly a,b,e (d has no idea.md; a full scan would parse 6)", calls)
	}
	for _, c := range calls {
		if c == "c" || c == "f" || c == "d" || c == ".hidden" {
			t.Errorf("getIdea called for %q, which has no matching session", c)
		}
	}
}

func TestScanIdeasWithSessions_CreatedFallbackOrdering(t *testing.T) {
	t.Parallel()
	dir := scanFixture(t, "old", "mid", "new")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ideas := map[string]*model.Idea{
		"old": {Slug: "old", Created: base},                                               // zero Updated -> Created
		"mid": {Slug: "mid", Created: base.Add(-time.Hour), Updated: base.Add(time.Hour)}, // Updated wins
		"new": {Slug: "new", Created: base.Add(2 * time.Hour)},                            // zero Updated -> Created
	}
	got := scanIdeasWithSessions(dir,
		func(string) ([]model.AgentSession, error) { return []model.AgentSession{running("x", "")}, nil },
		func(slug string) (*model.Idea, error) { return ideas[slug], nil },
		isRunningOrDormant)
	var order []string
	for _, g := range got {
		order = append(order, g.idea.Slug)
	}
	want := []string{"new", "mid", "old"}
	if len(order) != 3 || order[0] != want[0] || order[1] != want[1] || order[2] != want[2] {
		t.Fatalf("order %v, want %v", order, want)
	}
}

func TestScanIdeasWithSessions_SessionOrderAndFilter(t *testing.T) {
	t.Parallel()
	dir := scanFixture(t, "a")
	in := []model.AgentSession{
		running("s1", model.SessionActivityActive),
		{UUID: "s2", Status: model.SessionStatusCompleted},
		running("s3", model.SessionActivityIdle),
	}
	got := scanIdeasWithSessions(dir,
		func(string) ([]model.AgentSession, error) { return in, nil },
		func(slug string) (*model.Idea, error) { return &model.Idea{Slug: slug}, nil },
		isRunningOrDormant)
	if len(got) != 1 || len(got[0].sessions) != 2 || got[0].sessions[0].UUID != "s1" || got[0].sessions[1].UUID != "s3" {
		t.Fatalf("got %+v, want sessions [s1 s3] in input order", got)
	}
}

func TestScanIdeasWithSessions_MissingDirAndListError(t *testing.T) {
	t.Parallel()
	if got := scanIdeasWithSessions(filepath.Join(t.TempDir(), "nope"), nil, nil, isRunningOrDormant); got != nil {
		t.Fatalf("missing dir: got %v, want nil", got)
	}
	dir := scanFixture(t, "a")
	called := false
	got := scanIdeasWithSessions(dir,
		func(string) ([]model.AgentSession, error) { return nil, errors.New("boom") },
		func(string) (*model.Idea, error) { called = true; return &model.Idea{}, nil },
		isRunningOrDormant)
	if len(got) != 0 || called {
		t.Fatalf("list error must skip the idea without parsing it: got %v called=%v", got, called)
	}
}

func TestBusyRunningSessions_FiltersAcrossIdeas(t *testing.T) {
	t.Parallel()
	a, _ := newSessionTestApp(t)
	busyIdea := &model.Idea{Name: "Busy", Status: model.StatusActive}
	idleIdea := &model.Idea{Name: "Idle", Status: model.StatusActive}
	for _, i := range []*model.Idea{busyIdea, idleIdea} {
		if err := a.store.Create(a.ctx, i); err != nil {
			t.Fatal(err)
		}
	}
	write := func(slug string, s model.AgentSession) {
		s.Agent, s.Started = "claude-code", time.Now()
		if err := a.store.WriteSession(a.ctx, slug, s.UUID, s); err != nil {
			t.Fatal(err)
		}
	}
	write(busyIdea.Slug, running("active", model.SessionActivityActive))
	write(busyIdea.Slug, running("waiting", model.SessionActivityWaiting))
	write(idleIdea.Slug, running("idle", model.SessionActivityIdle))
	write(idleIdea.Slug, model.AgentSession{UUID: "dormant", Status: model.SessionStatusDormant, Activity: model.SessionActivityActive})
	// An idea with only non-busy sessions contributes nothing, even if unparsable.
	if err := os.WriteFile(filepath.Join(a.ideasDir, idleIdea.Slug, "idea.md"), []byte("---\n: : bad\n\x00"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := a.BusyRunningSessions()
	if len(got) != 2 {
		t.Fatalf("got %+v, want active+waiting only", got)
	}
	for _, b := range got {
		if b.Slug != busyIdea.Slug {
			t.Errorf("unexpected slug %q", b.Slug)
		}
	}
}

func TestListActiveSessions_RealStore(t *testing.T) {
	t.Parallel()
	a, _ := newSessionTestApp(t)
	older := &model.Idea{Name: "Older", Status: model.StatusActive, Description: "older summary"}
	newer := &model.Idea{Name: "Newer", Status: model.StatusPaused, Description: "newer summary"}
	for _, i := range []*model.Idea{older, newer} {
		if err := a.store.Create(a.ctx, i); err != nil {
			t.Fatal(err)
		}
	}
	// Update stamps Updated with the current time, so update newer last.
	for _, slug := range []string{older.Slug, newer.Slug} {
		idea, err := a.store.Get(a.ctx, slug)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.store.Update(a.ctx, idea); err != nil {
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	write := func(slug string, s model.AgentSession) {
		s.Agent, s.Started = "claude-code", time.Now()
		if err := a.store.WriteSession(a.ctx, slug, s.UUID, s); err != nil {
			t.Fatal(err)
		}
	}
	write(older.Slug, running("run", model.SessionActivityActive))
	write(older.Slug, model.AgentSession{UUID: "done", Status: model.SessionStatusCompleted})
	write(newer.Slug, model.AgentSession{UUID: "dorm", Status: model.SessionStatusDormant})

	got := a.ListActiveSessions()
	if len(got) != 2 {
		t.Fatalf("got %+v, want 2 (completed excluded)", got)
	}
	if got[0].UUID != "dorm" || got[0].Slug != newer.Slug || got[0].IdeaSummary != "newer summary" || got[0].IdeaStatus != string(model.StatusPaused) || got[0].Activity != string(model.SessionActivityIdle) {
		t.Errorf("first = %+v", got[0])
	}
	if got[1].UUID != "run" || got[1].IdeaName != "Older" || got[1].IdeaSummary != "older summary" || got[1].IdeaStatus != string(model.StatusActive) || got[1].Activity != string(model.SessionActivityActive) {
		t.Errorf("second = %+v", got[1])
	}
}
