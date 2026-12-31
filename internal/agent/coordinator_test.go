package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/creack/pty"
)

func buildTestAgent(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "testagent")
	// testagent is a go-tool dependency (see go.mod's `tool
	// github.com/paultyng/testagent` directive). `go build` against the
	// module path resolves through the module cache without needing an
	// in-tree main package.
	cmd := exec.Command("go", "build", "-o", bin, "github.com/paultyng/testagent")
	cmd.Dir = filepath.Join("..", "..")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building testagent: %s\n%s", err, out)
	}
	return bin
}

func TestCoordinator_StartListStop(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	bin := buildTestAgent(t)
	configDir := t.TempDir()
	coord := NewCoordinator(configDir)
	coord.RegisterRunner("testagent", &TestAgentRunner{BinaryPath: bin})

	ctx := context.Background()

	id, err := coord.Start(ctx, SessionConfig{
		Name:       "test session",
		WorkingDir: t.TempDir(),
		AgentUUID:  "uuid-" + t.Name(),
		AgentType:  "testagent",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	if id == "" {
		t.Errorf("expected non-empty session ID")
	}

	sessions := coord.List()
	if len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %d", len(sessions))
	}
	if sessions[0].Status != StatusRunning {
		t.Errorf("expected status %q, got %q", StatusRunning, sessions[0].Status)
	}

	// Verify manifest was written.
	manifests, err := scanManifests(configDir)
	if err != nil {
		t.Fatalf("scanManifests: %v", err)
	}
	if len(manifests) != 1 {
		t.Fatalf("expected 1 manifest, got %d", len(manifests))
	}

	if err := coord.Stop(ctx, id); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Wait for exit watcher to clean up.
	deadline := time.After(10 * time.Second)
	for len(coord.List()) > 0 {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for session removal")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Manifest is cleaned up asynchronously by the exit watcher goroutine.
	manifestDeadline := time.After(5 * time.Second)
	for {
		manifests, err = scanManifests(configDir)
		if err != nil {
			t.Fatalf("scanManifests: %v", err)
		}
		if len(manifests) == 0 {
			break
		}
		select {
		case <-manifestDeadline:
			t.Fatalf("expected 0 manifests after stop, got %d", len(manifests))
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestCoordinator_Write(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	bin := buildTestAgent(t)
	configDir := t.TempDir()

	var mu sync.Mutex
	var outputBuf bytes.Buffer

	coord := NewCoordinator(configDir)
	coord.RegisterRunner("testagent", &TestAgentRunner{BinaryPath: bin})
	coord.SetOutputHandler(func(_ string, data []byte) {
		mu.Lock()
		outputBuf.Write(data)
		mu.Unlock()
	})

	ctx := context.Background()
	id, err := coord.Start(ctx, SessionConfig{
		Name:       "write-test",
		WorkingDir: t.TempDir(),
		AgentUUID:  "uuid-" + t.Name(),
		AgentType:  "testagent",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { coord.Shutdown(ctx) })

	// Wait for the upstream testagent banner to appear before writing.
	// "/help for commands" is the last banner line; once it's present
	// the bubbletea TUI is ready for input.
	deadline := time.After(10 * time.Second)
	for {
		mu.Lock()
		got := outputBuf.String()
		mu.Unlock()
		if strings.Contains(got, "/help for commands") {
			break
		}
		select {
		case <-deadline:
			mu.Lock()
			t.Fatalf("timed out waiting for banner; got %q", outputBuf.String())
			mu.Unlock()
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Bubbletea reads stdin in raw mode — Enter is CR (\r), not LF.
	if err := coord.Write(id, []byte("ping\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Wait for the echoed prompt. The TUI echoes user input back into
	// history as "> ping" (see upstream internal/engine/tui.go).
	deadline = time.After(10 * time.Second)
	for {
		mu.Lock()
		got := outputBuf.String()
		mu.Unlock()
		if strings.Contains(got, "ping") {
			break
		}
		select {
		case <-deadline:
			mu.Lock()
			t.Fatalf("timed out waiting for echo; got %q", outputBuf.String())
			mu.Unlock()
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestCoordinator_StatusHandler(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	bin := buildTestAgent(t)
	configDir := t.TempDir()

	var statusMu sync.Mutex
	var gotID, gotStatus string

	var outMu sync.Mutex
	var outBuf bytes.Buffer

	coord := NewCoordinator(configDir)
	coord.RegisterRunner("testagent", &TestAgentRunner{BinaryPath: bin})
	coord.SetOutputHandler(func(_ string, data []byte) {
		outMu.Lock()
		outBuf.Write(data)
		outMu.Unlock()
	})
	coord.SetStatusHandler(func(sessionID string, _ SessionMeta, status string, _ int) {
		statusMu.Lock()
		gotID = sessionID
		gotStatus = status
		statusMu.Unlock()
	})

	ctx := context.Background()
	id, err := coord.Start(ctx, SessionConfig{
		Name:       "status-test",
		WorkingDir: t.TempDir(),
		AgentUUID:  "uuid-" + t.Name(),
		AgentType:  "testagent",
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}

	// Wait for upstream's bubbletea TUI to finish initialization
	// before sending /exit — input written before raw mode is set up
	// goes to the PTY's line discipline and the slash command is
	// silently dropped.
	bannerDeadline := time.After(10 * time.Second)
	for {
		outMu.Lock()
		ready := strings.Contains(outBuf.String(), "/help for commands")
		outMu.Unlock()
		if ready {
			break
		}
		select {
		case <-bannerDeadline:
			t.Fatal("timed out waiting for banner before /exit")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	// Tell testagent to exit. Upstream's slash command is /exit;
	// bubbletea reads stdin in raw mode so Enter is CR.
	if err := coord.Write(id, []byte("/exit\r")); err != nil {
		t.Fatalf("Write: %v", err)
	}

	// Wait for the status handler to fire.
	deadline := time.After(10 * time.Second)
	for {
		statusMu.Lock()
		sid := gotID
		st := gotStatus
		statusMu.Unlock()
		if sid != "" {
			if sid != id {
				t.Errorf("expected status for %q, got %q", id, sid)
			}
			if st != StatusExited {
				t.Errorf("expected status %q, got %q", StatusExited, st)
			}
			break
		}
		select {
		case <-deadline:
			t.Fatal("timed out waiting for status handler")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestCoordinator_UnknownAgentType(t *testing.T) {
	t.Parallel()

	coord := NewCoordinator(t.TempDir())
	_, err := coord.Start(context.Background(), SessionConfig{
		Name:      "bad",
		AgentType: "nonexistent",
	})
	if err == nil {
		t.Fatal("expected error for unknown agent type")
	}
}

func TestCoordinator_Shutdown(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	bin := buildTestAgent(t)
	configDir := t.TempDir()

	coord := NewCoordinator(configDir)
	coord.RegisterRunner("testagent", &TestAgentRunner{BinaryPath: bin})

	ctx := context.Background()
	for i := 0; i < 3; i++ {
		_, err := coord.Start(ctx, SessionConfig{
			Name:       "shutdown-test",
			WorkingDir: t.TempDir(),
			AgentUUID:  fmt.Sprintf("uuid-%s-%d", t.Name(), i),
			AgentType:  "testagent",
		})
		if err != nil {
			t.Fatalf("Start: %v", err)
		}
	}

	if n := len(coord.List()); n != 3 {
		t.Fatalf("expected 3 sessions, got %d", n)
	}

	coord.Shutdown(ctx)

	// Wait for exit watchers to clean up.
	deadline := time.After(10 * time.Second)
	for len(coord.List()) > 0 {
		select {
		case <-deadline:
			t.Fatal("timed out waiting for shutdown cleanup")
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

type gatingRunner struct {
	inner AgentRunner
	gate  chan struct{}
	calls atomic.Int32
}

func (g *gatingRunner) Run(ctx context.Context, cfg SessionConfig, out OutputFunc) (*Session, error) {
	g.calls.Add(1)
	if g.gate != nil {
		<-g.gate
	}
	return g.inner.Run(ctx, cfg, out)
}

type errorRunner struct{}

func (errorRunner) Run(context.Context, SessionConfig, OutputFunc) (*Session, error) {
	return nil, errors.New("boom")
}

func TestCoordinator_StartConcurrentSameUUID(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	bin := buildTestAgent(t)
	coord := NewCoordinator(t.TempDir())
	gr := &gatingRunner{inner: &TestAgentRunner{BinaryPath: bin}, gate: make(chan struct{})}
	coord.RegisterRunner("testagent", gr)
	t.Cleanup(func() { _ = coord.Stop(context.Background(), "dup-uuid") })

	cfg := SessionConfig{Name: "dup", WorkingDir: t.TempDir(), AgentUUID: "dup-uuid", AgentType: "testagent"}
	const n = 8
	errs := make(chan error, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := coord.Start(context.Background(), cfg)
			errs <- err
		}()
	}
	// Losers return immediately; the winner is blocked on the gate.
	for i := 0; i < n-1; i++ {
		select {
		case err := <-errs:
			if !errors.Is(err, ErrSessionStarting) {
				t.Fatalf("loser err = %v, want ErrSessionStarting", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for rejected starts")
		}
	}
	close(gr.gate)
	wg.Wait()
	if err := <-errs; err != nil {
		t.Fatalf("winner Start: %v", err)
	}
	if got := gr.calls.Load(); got != 1 {
		t.Errorf("Run calls = %d, want 1", got)
	}
	if !coord.IsRunning("dup-uuid") {
		t.Error("expected session running")
	}
	// A start while the session is live is also rejected.
	if _, err := coord.Start(context.Background(), cfg); !errors.Is(err, ErrSessionStarting) {
		t.Errorf("start of running uuid err = %v, want ErrSessionStarting", err)
	}
}

func TestCoordinator_StartFailedRunClearsInFlight(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	bin := buildTestAgent(t)
	coord := NewCoordinator(t.TempDir())
	cfg := SessionConfig{Name: "retry", WorkingDir: t.TempDir(), AgentUUID: "retry-uuid", AgentType: "testagent"}

	coord.RegisterRunner("testagent", errorRunner{})
	if _, err := coord.Start(context.Background(), cfg); err == nil || errors.Is(err, ErrSessionStarting) {
		t.Fatalf("first Start err = %v, want run failure", err)
	}
	if coord.IsRunning("retry-uuid") {
		t.Fatal("failed start left a session")
	}

	coord.RegisterRunner("testagent", &TestAgentRunner{BinaryPath: bin})
	if _, err := coord.Start(context.Background(), cfg); err != nil {
		t.Fatalf("second Start: %v", err)
	}
	t.Cleanup(func() { _ = coord.Stop(context.Background(), "retry-uuid") })
}

func TestCoordinator_StartExitThenRestart(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	bin := buildTestAgent(t)
	configDir := t.TempDir()
	coord := NewCoordinator(configDir)
	coord.RegisterRunner("testagent", &TestAgentRunner{BinaryPath: bin})
	ctx := context.Background()
	cfg := SessionConfig{Name: "again", WorkingDir: t.TempDir(), AgentUUID: "again-uuid", AgentType: "testagent"}

	if _, err := coord.Start(ctx, cfg); err != nil {
		t.Fatalf("first Start: %v", err)
	}
	if err := coord.Stop(ctx, "again-uuid"); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for coord.IsRunning("again-uuid") {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for exit")
		}
		time.Sleep(5 * time.Millisecond)
	}

	if _, err := coord.Start(ctx, cfg); err != nil {
		t.Fatalf("restart: %v", err)
	}
	t.Cleanup(func() { _ = coord.Stop(ctx, "again-uuid") })

	// Restart after exit must write a fresh manifest.
	time.Sleep(200 * time.Millisecond)
	if _, err := os.Stat(manifestPath(configDir, "again-uuid")); err != nil {
		t.Errorf("restarted session manifest missing: %v", err)
	}
	if !coord.IsRunning("again-uuid") {
		t.Error("restarted session not running")
	}
}

// Shutdown persistence can run after a session's drain loop closed its
// screen but before the coordinator dropped it; the entry must still carry
// the final screen, not empty bytes.
func TestCoordinator_SnapshotForPersistenceAfterScreenClose(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	cmd := exec.Command("sh", "-c", "printf 'persist-after-close\\r\\n'; sleep 0.1")
	cmd.SysProcAttr = newSysProcAttr()
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("starting sh: %v", err)
	}
	s := newSession("closed-screen", "closed", "testagent", ptmx, cmd, func([]byte) {}, sessionInit{})
	select {
	case <-s.Wait():
	case <-time.After(10 * time.Second):
		t.Fatal("session did not exit")
	}

	coord := NewCoordinator(t.TempDir())
	coord.mu.Lock()
	coord.sessions["closed-screen"] = s
	coord.sessionMetas["closed-screen"] = SessionMeta{AgentType: "testagent"}
	coord.mu.Unlock()

	entries := coord.SnapshotAllRunningForPersistence()
	if len(entries) != 1 {
		t.Fatalf("got %d entries, want 1", len(entries))
	}
	e := entries[0]
	if !bytes.Contains(e.Snapshot, []byte("persist-after-close")) {
		t.Errorf("snapshot of closed screen lost the final output: %q", e.Snapshot)
	}
	if e.Cols != 80 || e.Rows != 24 {
		t.Errorf("dims of closed screen = %dx%d, want 80x24", e.Cols, e.Rows)
	}
}

// recordingRunner remembers every session its inner runner produced.
type recordingRunner struct {
	gatingRunner
	mu   sync.Mutex
	sess []*Session
}

func (r *recordingRunner) Run(ctx context.Context, cfg SessionConfig, out OutputFunc) (*Session, error) {
	s, err := r.gatingRunner.Run(ctx, cfg, out)
	if err == nil {
		r.mu.Lock()
		r.sess = append(r.sess, s)
		r.mu.Unlock()
	}
	return s, err
}

func (r *recordingRunner) sessions() []*Session {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]*Session(nil), r.sess...)
}

func waitRunCalls(t *testing.T, r *recordingRunner, n int32) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for r.calls.Load() < n {
		if time.Now().After(deadline) {
			t.Fatalf("runner reached %d calls, want %d", r.calls.Load(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

func requireExited(t *testing.T, s *Session) {
	t.Helper()
	select {
	case <-s.Wait():
	case <-time.After(10 * time.Second):
		t.Fatal("session process still alive")
	}
}

func newRecordingCoordinator(t *testing.T, gated bool) (*AgentCoordinator, *recordingRunner) {
	t.Helper()
	requirePTY(t)
	rr := &recordingRunner{gatingRunner: gatingRunner{inner: &TestAgentRunner{BinaryPath: buildTestAgent(t)}}}
	if gated {
		rr.gate = make(chan struct{})
	}
	coord := NewCoordinator(t.TempDir())
	coord.RegisterRunner("testagent", rr)
	return coord, rr
}

func shutdownCfg(t *testing.T, id string) SessionConfig {
	return SessionConfig{Name: id, WorkingDir: t.TempDir(), AgentUUID: id, AgentType: "testagent"}
}

// Invariant: after Shutdown returns, no session (running or mid-Start,
// including several of each at once) has a live process.
func TestCoordinator_Shutdown_StopsInFlightStarts(t *testing.T) {
	t.Parallel()
	coord, rr := newRecordingCoordinator(t, true)

	const n = 2
	startErrs := make(chan error, n)
	for i := 0; i < n; i++ {
		cfg := shutdownCfg(t, fmt.Sprintf("inflight-%d", i))
		go func() {
			_, err := coord.Start(context.Background(), cfg)
			startErrs <- err
		}()
	}
	waitRunCalls(t, rr, n)

	done := make(chan struct{})
	go func() {
		coord.Shutdown(context.Background())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Shutdown returned before in-flight Starts finished")
	case <-time.After(50 * time.Millisecond):
	}

	close(rr.gate)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Shutdown did not return after Starts completed")
	}
	for i := 0; i < n; i++ {
		if err := <-startErrs; err != nil {
			t.Errorf("Start: %v", err)
		}
	}
	got := rr.sessions()
	if len(got) != n {
		t.Fatalf("got %d sessions, want %d", len(got), n)
	}
	for _, s := range got {
		requireExited(t, s)
	}
}

// Invariant: Start never reaches the runner once Shutdown has begun, and a
// repeated Shutdown is harmless.
func TestCoordinator_Shutdown_RejectsStartAfter(t *testing.T) {
	t.Parallel()
	coord, rr := newRecordingCoordinator(t, false)

	coord.Shutdown(context.Background())
	coord.Shutdown(context.Background())

	_, err := coord.Start(context.Background(), shutdownCfg(t, "after"))
	if !errors.Is(err, ErrCoordinatorClosed) {
		t.Fatalf("Start after Shutdown: got %v, want ErrCoordinatorClosed", err)
	}
	if n := rr.calls.Load(); n != 0 {
		t.Errorf("runner called %d times after Shutdown", n)
	}
}

// Invariant: Shutdown with nothing to stop returns at once.
func TestCoordinator_Shutdown_NoSessions(t *testing.T) {
	t.Parallel()
	coord := NewCoordinator(t.TempDir())
	done := make(chan struct{})
	go func() {
		coord.Shutdown(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Shutdown with no sessions hung")
	}
}

// Invariant: Shutdown returns by its ctx deadline even with a stuck Start,
// and that Start's late session is stopped and reported as closed.
func TestCoordinator_Shutdown_CtxExpiresWithStuckStart(t *testing.T) {
	t.Parallel()
	coord, rr := newRecordingCoordinator(t, true)

	startErr := make(chan error, 1)
	go func() {
		_, err := coord.Start(context.Background(), shutdownCfg(t, "stuck"))
		startErr <- err
	}()
	waitRunCalls(t, rr, 1)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	go func() {
		coord.Shutdown(ctx)
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown hung past its ctx deadline")
	}

	close(rr.gate)
	select {
	case err := <-startErr:
		if !errors.Is(err, ErrCoordinatorClosed) {
			t.Fatalf("late Start: got %v, want ErrCoordinatorClosed", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("late Start did not return")
	}
	for _, s := range rr.sessions() {
		requireExited(t, s)
	}
	if n := len(coord.List()); n != 0 {
		t.Errorf("late session registered: %d listed", n)
	}
}

// Invariant: Shutdown does not return while a session's process is alive,
// even when another Stop already flipped its status (Stop then returns early).
func TestCoordinator_Shutdown_WaitsForStopInProgress(t *testing.T) {
	t.Parallel()
	coord, rr := newRecordingCoordinator(t, false)

	if _, err := coord.Start(context.Background(), shutdownCfg(t, "stopping")); err != nil {
		t.Fatalf("Start: %v", err)
	}
	sess := rr.sessions()[0]
	sess.mu.Lock()
	sess.status = StatusStopped // simulate a concurrent Stop mid-flight
	pid := sess.cmd.Process.Pid
	sess.mu.Unlock()

	done := make(chan struct{})
	go func() {
		coord.Shutdown(context.Background())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Shutdown returned while process still alive")
	case <-time.After(200 * time.Millisecond):
	}

	_ = syscall.Kill(-pid, syscall.SIGKILL)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Shutdown did not return after process exited")
	}
	requireExited(t, sess)
}

// Invariant: one running and one mid-Start session are both stopped.
func TestCoordinator_Shutdown_RunningAndInFlight(t *testing.T) {
	t.Parallel()
	coord, rr := newRecordingCoordinator(t, true)

	gate := rr.gate
	rr.gate = nil
	if _, err := coord.Start(context.Background(), shutdownCfg(t, "running")); err != nil {
		t.Fatalf("Start running: %v", err)
	}
	rr.gate = gate

	startErr := make(chan error, 1)
	go func() {
		_, err := coord.Start(context.Background(), shutdownCfg(t, "midstart"))
		startErr <- err
	}()
	waitRunCalls(t, rr, 2)

	done := make(chan struct{})
	go func() {
		coord.Shutdown(context.Background())
		close(done)
	}()
	time.Sleep(50 * time.Millisecond)
	close(gate)
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("Shutdown hung")
	}
	if err := <-startErr; err != nil {
		t.Errorf("Start: %v", err)
	}
	got := rr.sessions()
	if len(got) != 2 {
		t.Fatalf("got %d sessions, want 2", len(got))
	}
	for _, s := range got {
		requireExited(t, s)
	}
}
