package agent

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/creack/pty"

	"github.com/paultyng/ideate/internal/agent/vscreen"
)

func TestSession_WriteAndRead(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	cmd := exec.Command("cat")
	cmd.SysProcAttr = newSysProcAttr()

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("starting cat: %v", err)
	}

	var mu sync.Mutex
	var buf bytes.Buffer
	outputFunc := func(data []byte) {
		mu.Lock()
		buf.Write(data)
		mu.Unlock()
	}

	s := newSession("test-1", "test", "cat", ptmx, cmd, outputFunc, sessionInit{})
	t.Cleanup(func() { _ = s.Stop() })

	if err := s.Write([]byte("hello\n")); err != nil {
		t.Fatalf("writing to session: %v", err)
	}

	// Wait for the echo to come back.
	deadline := time.After(5 * time.Second)
	for {
		mu.Lock()
		got := buf.String()
		mu.Unlock()
		if strings.Contains(got, "hello") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("timed out waiting for echo; got %q", got)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}

	info := s.Info()
	if info.Status != StatusRunning {
		t.Errorf("expected status %q, got %q", StatusRunning, info.Status)
	}
}

func TestSession_Resize(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	cmd := exec.Command("cat")
	cmd.SysProcAttr = newSysProcAttr()

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("starting cat: %v", err)
	}

	s := newSession("test-resize", "resize-test", "cat", ptmx, cmd, nil, sessionInit{})
	t.Cleanup(func() { _ = s.Stop() })

	if err := s.Resize(40, 120); err != nil {
		t.Errorf("resize returned error: %v", err)
	}
}

func TestSession_Stop(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	cmd := exec.Command("cat")
	cmd.SysProcAttr = newSysProcAttr()

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("starting cat: %v", err)
	}

	s := newSession("test-stop", "stop-test", "cat", ptmx, cmd, nil, sessionInit{})

	if err := s.Stop(); err != nil {
		t.Fatalf("stop returned error: %v", err)
	}

	select {
	case <-s.Wait():
		// OK
	case <-time.After(10 * time.Second):
		t.Fatal("done channel not closed after stop")
	}

	info := s.Info()
	if info.Status != StatusStopped {
		t.Errorf("expected status %q, got %q", StatusStopped, info.Status)
	}
}

// Regression for a deadlock in the drain pipeline: vt.Emulator's response
// handlers (DA1, cursor-position-report, etc.) push bytes into an
// unbuffered internal io.Pipe. Without a reader, the first such handler
// blocks the drainLoop under the screen mutex and the outputFunc callback
// never fires — frontend renders nothing. The vscreen package now spawns
// a drain goroutine; this test guards the integration: feed query escapes
// through a real PTY and assert the post-query bytes still reach the
// callback.
func TestSession_OutputFlowsWhenInputContainsResponseQueries(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	cmd := exec.Command("cat")
	cmd.SysProcAttr = newSysProcAttr()

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("starting cat: %v", err)
	}

	var mu sync.Mutex
	var buf bytes.Buffer
	outputFunc := func(data []byte) {
		mu.Lock()
		buf.Write(data)
		mu.Unlock()
	}

	s := newSession("test-queries", "test", "cat", ptmx, cmd, outputFunc, sessionInit{})
	t.Cleanup(func() { _ = s.Stop() })

	// DA1 + CPR queries followed by a marker. cat echoes everything back,
	// so the drainLoop sees these bytes and feeds them to vscreen.
	if err := s.Write([]byte("\x1b[c\x1b[6nMARKER\n")); err != nil {
		t.Fatalf("writing to session: %v", err)
	}

	deadline := time.After(5 * time.Second)
	for {
		mu.Lock()
		got := buf.String()
		mu.Unlock()
		if strings.Contains(got, "MARKER") {
			break
		}
		select {
		case <-deadline:
			t.Fatalf("post-query marker never delivered to outputFunc — drain deadlock regression. got=%q", got)
		default:
			time.Sleep(10 * time.Millisecond)
		}
	}
}

func TestSession_DoneOnExit(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	cmd := exec.Command("echo", "bye")
	cmd.SysProcAttr = newSysProcAttr()

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("starting echo: %v", err)
	}

	s := newSession("test-done", "done-test", "echo", ptmx, cmd, nil, sessionInit{})

	select {
	case <-s.Wait():
		// OK
	case <-time.After(10 * time.Second):
		t.Fatal("done channel not closed after process exit")
	}

	info := s.Info()
	if info.Status != StatusExited {
		t.Errorf("expected status %q, got %q", StatusExited, info.Status)
	}
}

// TestSession_NaturalExitWritesSnapshot guards that the on-stop snapshot is
// written when the process exits on its own (PTY EOF path), without an explicit
// Stop() call. Previously readLoop returned without calling screen.Close(), so
// the on-disk snapshot was silently skipped for the most common exit path.
func TestSession_NaturalExitWritesSnapshot(t *testing.T) {
	t.Parallel()
	requirePTY(t)

	dir := t.TempDir()
	snapPath := filepath.Join(dir, "test.snapshot.ans")

	// Writes output then sleeps briefly before exiting. The sleep lets
	// readLoop drain the PTY into vscreen before EOF arrives — without
	// it, a contended scheduler (CI macOS-14, parallel agent tests)
	// can race readLoop's return against the natural exit and snapshot
	// an empty buffer. See backlog 01c99406.
	cmd := exec.Command("sh", "-c", "printf 'natural-exit-marker\\r\\n'; sleep 0.1")
	cmd.SysProcAttr = newSysProcAttr()

	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("starting printf: %v", err)
	}

	s := newSession("test-natural-snap", "snap-test", "printf", ptmx, cmd, func([]byte) {}, sessionInit{
		snapshotPath: snapPath,
	})

	select {
	case <-s.Wait():
		// OK — process exited naturally
	case <-time.After(10 * time.Second):
		t.Fatal("session did not exit within timeout")
	}

	// readLoop must have called screen.Close() before closing done, which
	// triggers the final snapshot write. Assert the file exists and is non-empty.
	data, err := os.ReadFile(snapPath)
	if err != nil {
		t.Fatalf("snapshot not written after natural exit: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("snapshot file is empty after natural exit")
	}
	if !bytes.Contains(data, []byte("natural-exit-marker")) {
		t.Errorf("snapshot missing expected output; got %q", data)
	}
}

// A resumed session preloads the prior life's snapshot, then must keep the
// whole history and still accept input below it.
func TestSession_PreloadLargeSnapshotAcceptsInput(t *testing.T) {
	// Not parallel: pins the default 10,000-line scrollback via Setenv.
	t.Setenv("IDEATE_VSCREEN_SCROLLBACK", "")
	requirePTY(t)

	// Below the cap so the first line survives the live rows added on top.
	const lines = 9000
	prior := vscreen.New(80, 24)
	for i := range lines {
		prior.Feed(fmt.Appendf(nil, "history-%05d\r\n", i))
	}
	snap := prior.Snapshot()
	prior.Close()

	cmd := exec.Command("cat")
	cmd.SysProcAttr = newSysProcAttr()
	ptmx, err := pty.StartWithSize(cmd, &pty.Winsize{Rows: 24, Cols: 80})
	if err != nil {
		t.Fatalf("starting cat: %v", err)
	}
	s := newSession("test-preload", "preload", "cat", ptmx, cmd, func([]byte) {}, sessionInit{})
	t.Cleanup(func() { _ = s.Stop() })

	s.PreloadSnapshot(snap)
	if err := s.Write([]byte("after-resume\n")); err != nil {
		t.Fatalf("writing to session: %v", err)
	}

	deadline := time.Now().Add(15 * time.Second)
	var replay []byte
	for {
		replay = s.Replay()
		if bytes.Contains(replay, []byte("after-resume")) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("input never reached the replay; tail %q", replay[max(0, len(replay)-200):])
		}
		time.Sleep(10 * time.Millisecond)
	}

	first := bytes.Index(replay, []byte("history-00000"))
	last := bytes.Index(replay, fmt.Appendf(nil, "history-%05d", lines-1))
	input := bytes.Index(replay, []byte("after-resume"))
	if first < 0 || last < 0 {
		t.Fatalf("preloaded history lost: first=%d last=%d", first, last)
	}
	if first >= last || last >= input {
		t.Errorf("want history then input; first=%d last=%d input=%d", first, last, input)
	}
}
