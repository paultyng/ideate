package app

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/paultyng/ideate/internal/agent"
	"github.com/paultyng/ideate/internal/agent/transcript/claudefmt"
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
		{Slug: model.OrchestratorSlug, UUID: "orch-crash", AgentType: "claude-code", Reason: model.SessionStopReasonCrash},
	}
	a.runStartupSequence(ctx, crashed)

	got := l.get()
	if len(got) < 2 || got[0] != "sync:start" || got[1] != "sync:end" {
		t.Fatalf("events = %v; want sync before every resume", got)
	}
	resumed := map[string]bool{}
	for _, e := range got[2:] {
		resumed[e] = true
	}
	if !resumed["resume:orch-crash"] {
		t.Errorf("orchestrator crash not resumed: %v", got)
	}
	if resumed["resume:idea-crash"] {
		t.Errorf("manifest-less idea session must not resume: %v", got)
	}
	if !resumed["resume:orch-shutdown"] {
		t.Errorf("shutdown orchestrator not resumed after sync: %v", got)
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

func TestStartupSequence_AdoptThenSyncLeavesDormant(t *testing.T) {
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
	// Transcript exists, so sync must leave the adopted record alone.
	projectsDir := t.TempDir()
	dir := filepath.Join(projectsDir, claudefmt.EncodeProjectDir(filepath.Join(a.ideasDir, idea.Slug)))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := `{"type":"user","sessionId":"` + uuid + `","cwd":"` + filepath.Join(a.ideasDir, idea.Slug) +
		`","entrypoint":"cli","timestamp":"` + time.Now().Format(time.RFC3339Nano) + `"}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, uuid+".jsonl"), []byte(line), 0o644); err != nil {
		t.Fatal(err)
	}
	a.syncSessionsFn = func() error {
		return agent.SyncClaudeSessions(ctx, a.store, a.ideasDir, projectsDir)
	}

	crashed := a.markRunningSessionsStopped(model.SessionStopReasonCrash)
	a.runStartupSequence(ctx, crashed)

	got, err := a.store.ReadSession(ctx, idea.Slug, uuid)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if got.Status != model.SessionStatusDormant || got.StopReason != "" {
		t.Errorf("status=%q stop_reason=%q; want dormant, empty", got.Status, got.StopReason)
	}
}
