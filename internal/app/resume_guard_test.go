package app

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/paultyng/ideate/internal/agent"
	ideateMCP "github.com/paultyng/ideate/internal/mcp"
	"github.com/paultyng/ideate/internal/model"
)

var guardTestAgent struct {
	once sync.Once
	bin  string
	err  error
}

// buildGuardTestAgent builds testagent once per package run. Per-test
// builds forked `go` while parallel tests held PTY fds, and fork/exec
// intermittently failed with EBADF; the build retries on that error.
func buildGuardTestAgent(t *testing.T) string {
	t.Helper()
	guardTestAgent.once.Do(func() {
		bin := filepath.Join(testRoot, "testagent")
		for attempt := 0; attempt < 3; attempt++ {
			cmd := exec.Command("go", "build", "-o", bin, "github.com/paultyng/testagent")
			cmd.Dir = filepath.Join("..", "..")
			out, err := cmd.CombinedOutput()
			if err == nil {
				guardTestAgent.bin = bin
				guardTestAgent.err = nil
				return
			}
			guardTestAgent.err = fmt.Errorf("%w\n%s", err, out)
			if !errors.Is(err, syscall.EBADF) {
				return
			}
		}
	})
	if guardTestAgent.err != nil {
		t.Fatalf("building testagent: %s", guardTestAgent.err)
	}
	return guardTestAgent.bin
}

// countingRunner counts Run calls and optionally blocks on gate before
// delegating to the real testagent runner.
type countingRunner struct {
	inner *agent.TestAgentRunner
	gate  chan struct{}
	calls atomic.Int32
}

func (r *countingRunner) CanResumeSession() bool { return true }

func (r *countingRunner) Run(ctx context.Context, cfg agent.SessionConfig, out agent.OutputFunc) (*agent.Session, error) {
	r.calls.Add(1)
	if r.gate != nil {
		<-r.gate
	}
	return r.inner.Run(ctx, cfg, out)
}

// newResumeGuardApp returns an App with an MCP manager, a counting runner
// registered as "testagent", and one dormant session.
func newResumeGuardApp(t *testing.T, gate chan struct{}) (*App, *countingRunner, string, string) {
	t.Helper()
	a, _ := newSessionTestApp(t)
	a.mcpManager = ideateMCP.NewManager(a.svc, nil, nil)

	runner := &countingRunner{inner: &agent.TestAgentRunner{BinaryPath: buildGuardTestAgent(t)}, gate: gate}
	a.coordinator.RegisterRunner("testagent", runner)

	idea := &model.Idea{Name: "Guard", Status: model.StatusActive}
	if err := a.store.Create(a.ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	const uuid = "guard-uuid"
	sess := model.AgentSession{
		UUID: uuid, Agent: "testagent",
		Status: model.SessionStatusDormant, Started: time.Now(),
	}
	if err := a.store.WriteSession(a.ctx, idea.Slug, uuid, sess); err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	t.Cleanup(func() { _ = a.coordinator.Stop(context.Background(), uuid) })
	return a, runner, idea.Slug, uuid
}

func requireInUse(t *testing.T, err error, uuid string) {
	t.Helper()
	var inUse *SessionInUseError
	if !errors.As(err, &inUse) || inUse.UUID != uuid || !errors.Is(err, ErrSessionAlreadyRunning) {
		t.Fatalf("err = %v, want SessionInUseError(AlreadyRunning) for %s", err, uuid)
	}
}

func TestResumeIdeaSession_ConcurrentSameUUID(t *testing.T) {
	t.Parallel()
	gate := make(chan struct{})
	a, runner, slug, uuid := newResumeGuardApp(t, gate)

	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := a.ResumeIdeaSession(slug, uuid)
			errs <- err
		}()
	}

	// Losers return while the winner is blocked in Run.
	for i := 0; i < n-1; i++ {
		select {
		case err := <-errs:
			requireInUse(t, err, uuid)
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for losing resume calls")
		}
	}
	// Winner is registered once it is inside Run (registration precedes Start).
	for deadline := time.Now().Add(30 * time.Second); runner.calls.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("winner never reached Run")
		}
	}
	if !a.mcpManager.ValidateSession(uuid) {
		t.Fatal("winner's MCP registration lost while duplicates were rejected")
	}
	close(gate)
	wg.Wait()
	if err := <-errs; err != nil {
		t.Fatalf("winner err = %v", err)
	}
	if got := runner.calls.Load(); got != 1 {
		t.Errorf("Run calls = %d, want 1", got)
	}
	if !a.mcpManager.ValidateSession(uuid) {
		t.Error("ValidateSession false after resume")
	}
	if _, held := a.resuming.Load(uuid); held {
		t.Error("resume guard key not released")
	}
}

func TestResumeIdeaSession_SequentialAfterRunning(t *testing.T) {
	t.Parallel()
	a, runner, slug, uuid := newResumeGuardApp(t, nil)

	if _, err := a.ResumeIdeaSession(slug, uuid); err != nil {
		t.Fatalf("first resume: %v", err)
	}
	_, err := a.ResumeIdeaSession(slug, uuid)
	requireInUse(t, err, uuid)
	if got := runner.calls.Load(); got != 1 {
		t.Errorf("Run calls = %d, want 1", got)
	}
	if !a.mcpManager.ValidateSession(uuid) {
		t.Error("ValidateSession false after rejected duplicate")
	}
	if _, held := a.resuming.Load(uuid); held {
		t.Error("resume guard key not released")
	}
}

func TestStartIdeaSession_ResumeConcurrentSameUUID(t *testing.T) {
	gate := make(chan struct{})
	a, runner, slug, uuid := newResumeGuardApp(t, gate)
	t.Setenv("IDEATE_IDEAS_DIR", a.ideasDir)

	const n = 6
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := a.StartIdeaSession(slug, "testagent", true)
			errs <- err
		}()
	}
	for i := 0; i < n-1; i++ {
		select {
		case err := <-errs:
			var inUse *SessionInUseError
			if !errors.As(err, &inUse) {
				t.Fatalf("loser err = %v, want SessionInUseError", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for losing calls")
		}
	}
	close(gate)
	wg.Wait()
	if err := <-errs; err != nil {
		t.Fatalf("winner err = %v", err)
	}
	if got := runner.calls.Load(); got != 1 {
		t.Errorf("Run calls = %d, want 1", got)
	}
	if !a.mcpManager.ValidateSession(uuid) {
		t.Error("ValidateSession false after resume")
	}
}

func TestStartIdeaSession_ResumingKeyHeld(t *testing.T) {
	a, runner, slug, uuid := newResumeGuardApp(t, nil)
	t.Setenv("IDEATE_IDEAS_DIR", a.ideasDir)
	a.mcpManager.RegisterSession(uuid)
	a.resuming.Store(uuid, struct{}{})

	_, err := a.StartIdeaSession(slug, "testagent", true)
	requireInUse(t, err, uuid)
	if got := runner.calls.Load(); got != 0 {
		t.Errorf("Run calls = %d, want 0", got)
	}
	if !a.mcpManager.ValidateSession(uuid) {
		t.Error("MCP registration lost on rejected resume")
	}
	if _, held := a.resuming.Load(uuid); !held {
		t.Error("loser released the winner's guard key")
	}
}

func TestAutoResume_ResumingKeyHeld(t *testing.T) {
	a, runner, slug, uuid := newResumeGuardApp(t, nil)
	a.mcpManager.RegisterSession(uuid)
	a.resuming.Store(uuid, struct{}{})

	err := a.resumeSession(ResumeCandidate{Slug: slug, IdeaName: "Guard", UUID: uuid, AgentType: "testagent"})
	requireInUse(t, err, uuid)
	if got := runner.calls.Load(); got != 0 {
		t.Errorf("Run calls = %d, want 0", got)
	}
	if !a.mcpManager.ValidateSession(uuid) {
		t.Error("MCP registration lost on skipped auto-resume")
	}
	if _, held := a.resuming.Load(uuid); !held {
		t.Error("loser released the winner's guard key")
	}

}

// startCoordinatorBlocked puts the coordinator into the starting state for
// uuid (blocked in Run) without holding a.resuming.
func startCoordinatorBlocked(t *testing.T, a *App, runner *countingRunner, gate chan struct{}, slug, uuid string) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() {
		_, err := a.coordinator.Start(context.Background(), agent.SessionConfig{
			Name: "Guard", WorkingDir: t.TempDir(), AgentType: "testagent",
			IdeaSlug: slug, ResumeUUID: uuid,
		})
		done <- err
	}()
	for deadline := time.Now().Add(30 * time.Second); runner.calls.Load() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("coordinator Start never reached Run")
		}
	}
	return done
}

func TestResumeIdeaSession_CoordinatorStartingMapsToInUse(t *testing.T) {
	gate := make(chan struct{})
	a, runner, slug, uuid := newResumeGuardApp(t, gate)
	a.mcpManager.RegisterSession(uuid)
	done := startCoordinatorBlocked(t, a, runner, gate, slug, uuid)

	_, err := a.ResumeIdeaSession(slug, uuid)
	requireInUse(t, err, uuid)
	if !a.mcpManager.ValidateSession(uuid) {
		t.Error("MCP registration dropped on ErrSessionStarting")
	}
	if _, held := a.resuming.Load(uuid); held {
		t.Error("resume guard key not released")
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatalf("blocked Start: %v", err)
	}
}

func TestStartIdeaSession_CoordinatorStartingMapsToInUse(t *testing.T) {
	gate := make(chan struct{})
	a, runner, slug, uuid := newResumeGuardApp(t, gate)
	t.Setenv("IDEATE_IDEAS_DIR", a.ideasDir)
	a.mcpManager.RegisterSession(uuid)
	done := startCoordinatorBlocked(t, a, runner, gate, slug, uuid)

	_, err := a.StartIdeaSession(slug, "testagent", true)
	requireInUse(t, err, uuid)
	if !a.mcpManager.ValidateSession(uuid) {
		t.Error("MCP registration dropped on ErrSessionStarting")
	}
	if _, held := a.resuming.Load(uuid); held {
		t.Error("resume guard key not released")
	}
	close(gate)
	if err := <-done; err != nil {
		t.Fatalf("blocked Start: %v", err)
	}
}

func TestResumeIdeaSession_ClearsOutcome(t *testing.T) {
	t.Parallel()
	a, _, slug, uuid := newResumeGuardApp(t, nil)
	sess, err := a.store.ReadSession(a.ctx, slug, uuid)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	sess.Outcome = "claude transcript deleted"
	if err := a.store.WriteSession(a.ctx, slug, uuid, *sess); err != nil {
		t.Fatalf("WriteSession: %v", err)
	}
	if _, err := a.ResumeIdeaSession(slug, uuid); err != nil {
		t.Fatalf("resume: %v", err)
	}
	got, err := a.store.ReadSession(a.ctx, slug, uuid)
	if err != nil {
		t.Fatalf("ReadSession: %v", err)
	}
	if got.Outcome != "" {
		t.Errorf("Outcome = %q, want empty", got.Outcome)
	}
}

// newStartGuardApp returns an App with a gated counting runner registered
// under the given agent types and one idea.
func newStartGuardApp(t *testing.T, gate chan struct{}, agents ...string) (*App, *countingRunner, string) {
	t.Helper()
	a, _ := newSessionTestApp(t)
	a.mcpManager = ideateMCP.NewManager(a.svc, nil, nil)
	t.Setenv("IDEATE_IDEAS_DIR", a.ideasDir)
	runner := &countingRunner{inner: &agent.TestAgentRunner{BinaryPath: buildGuardTestAgent(t)}, gate: gate}
	for _, ag := range agents {
		a.coordinator.RegisterRunner(ag, runner)
	}
	idea := &model.Idea{Name: "Start Guard", Status: model.StatusActive}
	if err := a.store.Create(a.ctx, idea); err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() {
		sessions, _ := a.store.ListSessions(context.Background(), idea.Slug)
		for _, s := range sessions {
			_ = a.coordinator.Stop(context.Background(), s.UUID)
		}
	})
	return a, runner, idea.Slug
}

func waitRunCalls(t *testing.T, r *countingRunner, want int32) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); r.calls.Load() < want; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("Run calls = %d, want %d", r.calls.Load(), want)
		}
	}
}

func TestStartIdeaSession_ConcurrentNewSessionsSingleWinner(t *testing.T) {
	gate := make(chan struct{})
	a, runner, slug := newStartGuardApp(t, gate, "testagent")

	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := a.StartIdeaSession(slug, "testagent", false)
			errs <- err
		}()
	}
	for i := 0; i < n-1; i++ {
		select {
		case err := <-errs:
			var inUse *SessionInUseError
			if !errors.As(err, &inUse) || !errors.Is(err, ErrSessionAlreadyRunning) {
				t.Fatalf("loser err = %v, want SessionInUseError(AlreadyRunning)", err)
			}
		case <-time.After(30 * time.Second):
			t.Fatal("timed out waiting for losing calls")
		}
	}
	close(gate)
	wg.Wait()
	if err := <-errs; err != nil {
		t.Fatalf("winner err = %v", err)
	}
	if got := runner.calls.Load(); got != 1 {
		t.Errorf("Run calls = %d, want 1", got)
	}
	sessions, err := a.store.ListSessions(a.ctx, slug)
	if err != nil {
		t.Fatalf("ListSessions: %v", err)
	}
	if len(sessions) != 1 {
		t.Errorf("session records = %d, want 1", len(sessions))
	}
}

func TestStartIdeaSession_DifferentAgentsDoNotCollide(t *testing.T) {
	gate := make(chan struct{})
	a, runner, slug := newStartGuardApp(t, gate, "testagent", "testagent2")

	errs := make(chan error, 2)
	for _, ag := range []string{"testagent", "testagent2"} {
		go func() {
			_, err := a.StartIdeaSession(slug, ag, false)
			errs <- err
		}()
	}
	waitRunCalls(t, runner, 2)
	close(gate)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("start err = %v", err)
		}
	}
}

func TestStartIdeaSession_DifferentSlugsDoNotCollide(t *testing.T) {
	gate := make(chan struct{})
	a, runner, slug1 := newStartGuardApp(t, gate, "testagent")
	idea2 := &model.Idea{Name: "Start Guard Two", Status: model.StatusActive}
	if err := a.store.Create(a.ctx, idea2); err != nil {
		t.Fatalf("Create: %v", err)
	}
	t.Cleanup(func() {
		sessions, _ := a.store.ListSessions(context.Background(), idea2.Slug)
		for _, s := range sessions {
			_ = a.coordinator.Stop(context.Background(), s.UUID)
		}
	})

	errs := make(chan error, 2)
	for _, slug := range []string{slug1, idea2.Slug} {
		go func() {
			_, err := a.StartIdeaSession(slug, "testagent", false)
			errs <- err
		}()
	}
	waitRunCalls(t, runner, 2)
	close(gate)
	for i := 0; i < 2; i++ {
		if err := <-errs; err != nil {
			t.Fatalf("start err = %v", err)
		}
	}
}

func TestStartIdeaSession_GuardKeyReleased(t *testing.T) {
	a, _, slug := newStartGuardApp(t, nil, "testagent")

	if _, err := a.StartIdeaSession(slug, "testagent", false); err != nil {
		t.Fatalf("first start: %v", err)
	}
	if _, held := a.starting.Load(slug + "\x00testagent"); held {
		t.Error("start guard key not released")
	}
	// Second start is refused by the running-session check, not the guard.
	_, err := a.StartIdeaSession(slug, "testagent", false)
	var inUse *SessionInUseError
	if !errors.As(err, &inUse) || inUse.UUID == "" {
		t.Fatalf("err = %v, want SessionInUseError carrying the running UUID", err)
	}

	// Guard-only refusal carries an empty UUID, so a non-empty UUID proves release.
	a.starting.Store(slug+"\x00other", struct{}{})
	if _, err := a.StartIdeaSession(slug, "testagent", false); errors.As(err, &inUse) && inUse.UUID == "" {
		t.Error("unrelated held key refused start")
	}
}
