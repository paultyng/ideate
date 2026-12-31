package app

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"time"

	"github.com/paultyng/ideate/internal/agent"
	"github.com/paultyng/ideate/internal/model"
)

type eventLog struct {
	mu sync.Mutex
	ev []string
}

func (l *eventLog) add(s string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ev = append(l.ev, s)
}

func (l *eventLog) get() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]string(nil), l.ev...)
}

// Invariants:
//  1. Sync starts only after adopt has finished writing its records.
//  2. Every resume starts only after sync has returned, including shutdown
//     resumes that adopt itself discovers.
//  3. A sync error does not prevent resume.
//  4. A record adopt and sync both touch ends dormant with empty StopReason.
//
// Input classes: zero records, crashed idea session (no manifest), crashed
// orchestrator, shutdown-stopped orchestrator, sync error.

func newStartupApp(t *testing.T) (*App, *eventLog) {
	t.Helper()
	a, _ := newSessionTestApp(t)
	// nil ctx skips the Wails crash-recovery toast, which needs a runtime ctx.
	a.ctx = nil
	cfgDir := t.TempDir()
	a.configDir = cfgDir
	a.coordinator = agent.NewCoordinator(cfgDir)
	a.coordinator.RegisterRunner("claude-code", &captureRunner{})
	l := &eventLog{}
	a.resumeFn = func(c ResumeCandidate) error {
		l.add("resume:" + c.UUID)
		return nil
	}
	return a, l
}

func writeStoppedSession(t *testing.T, a *App, slug, uuid string, reason model.SessionStopReason) {
	t.Helper()
	err := a.store.WriteSession(context.Background(), slug, uuid, model.AgentSession{
		UUID: uuid, Agent: "claude-code",
		Status: model.SessionStatusStopped, StopReason: reason,
		Started: time.Now(),
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
}

func writeLiveManifest(t *testing.T, a *App, slug, uuid string) {
	t.Helper()
	dir := filepath.Join(a.configDir, "sessions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(agent.SessionManifest{ID: uuid, PID: os.Getpid(), IdeaSlug: slug, AgentType: "claude-code"})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, uuid+".json"), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func sortedAfterSync(t *testing.T, got []string) []string {
	t.Helper()
	if len(got) < 2 || got[0] != "sync:start" || got[1] != "sync:end" {
		t.Fatalf("events = %v; want sync before every resume", got)
	}
	rest := append([]string(nil), got[2:]...)
	sort.Strings(rest)
	return rest
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestStartupSequence_Order(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, l := newStartupApp(t)
	idea := &model.Idea{Name: "Order", Status: model.StatusActive}
	if err := a.store.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	writeStoppedSession(t, a, idea.Slug, "idea-crash", model.SessionStopReasonCrash)
	writeStoppedSession(t, a, model.OrchestratorSlug, "orch-shutdown", model.SessionStopReasonShutdown)
	writeStoppedSession(t, a, idea.Slug, "live-crash", model.SessionStopReasonCrash)
	writeLiveManifest(t, a, idea.Slug, "live-crash")
	idea2 := &model.Idea{Name: "Order Two", Status: model.StatusActive}
	if err := a.store.Create(ctx, idea2); err != nil {
		t.Fatalf("Create: %v", err)
	}
	writeStoppedSession(t, a, idea2.Slug, "live-shutdown", model.SessionStopReasonShutdown)
	writeLiveManifest(t, a, idea2.Slug, "live-shutdown")

	a.syncSessionsFn = func() error {
		l.add("sync:start")
		// adopt has already flipped the manifest-less idea session.
		s, err := a.store.ReadSession(ctx, idea.Slug, "idea-crash")
		if err != nil || s.Status != model.SessionStatusDormant {
			t.Errorf("at sync start: session = %+v, err = %v; want dormant", s, err)
		}
		time.Sleep(20 * time.Millisecond)
		l.add("sync:end")
		return nil
	}

	crashed := []ResumeCandidate{
		{Slug: idea.Slug, UUID: "idea-crash", AgentType: "claude-code", Reason: model.SessionStopReasonCrash},
		{Slug: idea.Slug, UUID: "live-crash", AgentType: "claude-code", Reason: model.SessionStopReasonCrash},
		{Slug: model.OrchestratorSlug, UUID: "orch-crash", AgentType: "claude-code", Reason: model.SessionStopReasonCrash},
	}
	a.runStartupSequence(ctx, crashed)

	rest := sortedAfterSync(t, l.get())
	want := []string{"resume:live-crash", "resume:live-shutdown", "resume:orch-crash", "resume:orch-shutdown"}
	if !equalStrings(rest, want) {
		t.Errorf("resumes = %v; want exactly %v (dead idea-crash must not resume)", rest, want)
	}
}

func TestStartupSequence_SyncErrorStillResumes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, l := newStartupApp(t)
	a.syncSessionsFn = func() error { return errors.New("boom") }

	a.runStartupSequence(ctx, []ResumeCandidate{
		{Slug: model.OrchestratorSlug, UUID: "orch", AgentType: "claude-code"},
	})

	if got := l.get(); len(got) != 1 || got[0] != "resume:orch" {
		t.Fatalf("events = %v; want [resume:orch]", got)
	}
}

func TestStartupSequence_ZeroRecords(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, l := newStartupApp(t)
	var syncs int
	a.syncSessionsFn = func() error { syncs++; return nil }

	a.runStartupSequence(ctx, nil)

	if syncs != 1 {
		t.Errorf("sync calls = %d, want 1", syncs)
	}
	if got := l.get(); len(got) != 0 {
		t.Errorf("events = %v, want none", got)
	}
}

// A crashed session with no manifest and no transcript is written by both
// steps: adopt flips it dormant, then sync orphans it. The final state
// depends on order (sync first would be overwritten back to dormant).
func TestStartupSequence_AdoptThenSyncOrphans(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	a, _ := newStartupApp(t)
	idea := &model.Idea{Name: "Both", Status: model.StatusActive}
	if err := a.store.Create(ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	const uuid = "both-paths"
	err := a.store.WriteSession(ctx, idea.Slug, uuid, model.AgentSession{
		UUID: uuid, Agent: "claude-code",
		Status: model.SessionStatusRunning, Started: time.Now(),
	})
	if err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	projectsDir := t.TempDir() // no transcript for uuid
	a.syncSessionsFn = func() error {
		return agent.SyncClaudeSessions(ctx, a.store, a.ideasDir, projectsDir)
	}

	crashed := a.markRunningSessionsStopped(model.SessionStopReasonCrash)
	a.runStartupSequence(ctx, crashed)

	got, err := a.store.ReadSession(ctx, idea.Slug, uuid)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if got.Status != model.SessionStatusDormant || got.StopReason != model.SessionStopReasonOrphaned {
		t.Errorf("status=%q stop_reason=%q; want dormant, orphaned", got.Status, got.StopReason)
	}
}
