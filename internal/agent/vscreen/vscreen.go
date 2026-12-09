// Package vscreen wraps a terminal emulator with a mutex so PTY drain goroutines
// can feed bytes concurrently with replay-snapshot reads from binding calls.
//
// The default backend is charmbracelet/x/vt (vscreen_charm.go). Building with
// the ghostty tag swaps in libghostty-vt (vscreen_ghostty.go).
//
// Each session gets one [Buffer]. The PTY drain loop calls [Buffer.Feed] for
// every chunk; the binding's replay path calls [Buffer.Snapshot] to get a
// rendered ANSI string of the current screen state (including SGR + OSC 8
// links) suitable for writing back into xterm.js on a fresh mount.
//
// This replaces the prior 4 MB byte ring: state size is bounded by
// rows × cols (plus scrollback), not by total bytes ever written, so long-
// running sessions and route switches both replay cleanly.
package vscreen

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"time"
)

// snapshotChunkThreshold is the number of Feed chunks between periodic
// disk writes. Chosen to balance write amplification (one write per 500
// chunks) against the worst-case lost output if the process dies between
// writes. At typical 4 KB chunks this is ~2 MB of PTY output between writes.
const snapshotChunkThreshold = 500

// snapshotTimeThreshold is the wall-clock interval between periodic
// disk writes. Ensures a flush even when traffic is bursty then quiet
// (e.g. 100 chunks then silence for 60 s — the 30 s threshold still fires
// on the next Feed call after the deadline passes).
const snapshotTimeThreshold = 30 * time.Second

// Default scrollback. Was xterm.js's 1000-line default; bumped to
// 10000 so users see meaningful backscroll after a session toggle and
// `mcp__ideate__get_session_output` returns more than the most recent
// screenful for long-running agents. Memory cost at 80×10000 is
// roughly 12MB per session, ~24MB at 180×10000 — still well under the
// prior 4MB-byte-ring-per-session cost we shipped before vscreen.
const defaultScrollbackLines = 10000

// scrollbackEnvVar lets power users dial the scrollback up or down
// without rebuilding. Read at Buffer construction; bad values fall
// back to the default.
const scrollbackEnvVar = "IDEATE_VSCREEN_SCROLLBACK"

// Bounds clamp the env-overridden scrollback. The lower bound keeps
// the snapshot useful (a few screenfuls); the upper bound caps memory
// growth at ~250MB per session at 180 cols.
const (
	minScrollbackLines = 100
	maxScrollbackLines = 100000
)

// scrollbackSize returns the scrollback line count, honoring
// IDEATE_VSCREEN_SCROLLBACK when set to a parseable integer in
// [minScrollbackLines, maxScrollbackLines].
func scrollbackSize() int {
	raw := os.Getenv(scrollbackEnvVar)
	if raw == "" {
		return defaultScrollbackLines
	}
	v, err := strconv.Atoi(raw)
	if err != nil {
		return defaultScrollbackLines
	}
	if v < minScrollbackLines {
		return minScrollbackLines
	}
	if v > maxScrollbackLines {
		return maxScrollbackLines
	}
	return v
}

// Buffer is a per-session emulator wrapper.
type Buffer struct {
	mu     sync.Mutex
	emu    *emulator
	closed bool // guarded by mu; makes Close idempotent

	// snapshotPath is the target file for periodic + on-close disk
	// persistence. Empty means no persistence. Injected via
	// SetSnapshotPath from the session construction site.
	snapshotPath string

	// chunksSinceWrite counts Feed calls since the last disk write.
	// Reset on each successful write.
	chunksSinceWrite int

	// lastWriteAt is the wall-clock time of the last successful disk write.
	// Reset on each successful write.
	lastWriteAt time.Time

	// clock returns the current time. Overridden in tests for
	// deterministic time-threshold assertions; production uses time.Now.
	clock func() time.Time
}

// New constructs a buffer at the given column/row dimensions.
func New(cols, rows int) *Buffer {
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	return &Buffer{
		emu:         newEmulator(cols, rows, scrollbackSize()),
		clock:       time.Now,
		lastWriteAt: time.Now(),
	}
}

// SetSnapshotPath sets the file path for periodic and on-close disk
// persistence. Call immediately after New, before the first Feed, from
// the session construction site that already knows the idea directory.
// An empty path disables persistence (the default).
func (b *Buffer) SetSnapshotPath(path string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.snapshotPath = path
	b.lastWriteAt = b.clock()
}

// Feed writes PTY bytes into the emulator. Safe to call from the drain
// goroutine while other callers read [Buffer.Snapshot].
//
// When a snapshotPath is set, Feed also checks the periodic-write
// thresholds (500 chunks or 30 s since last write) and flushes to disk
// when either fires. The write is inline — no background goroutine.
func (b *Buffer) Feed(p []byte) {
	if len(p) == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.emu.write(p)

	if b.snapshotPath == "" {
		return
	}
	b.chunksSinceWrite++
	now := b.clock()
	if b.chunksSinceWrite >= snapshotChunkThreshold || now.Sub(b.lastWriteAt) >= snapshotTimeThreshold {
		b.writeSnapshotLocked()
	}
}

// writeSnapshotLocked writes the current snapshot to snapshotPath using an
// atomic temp+rename. Must be called with b.mu held. Resets chunksSinceWrite
// and lastWriteAt on success; on failure it only logs (best-effort).
//
// The raw render() bytes are written as-is; fixSnapshot is applied on read
// (ReadSnapshot) and on in-process Snapshot(), matching how the live
// terminal-render path works.
func (b *Buffer) writeSnapshotLocked() {
	if b.snapshotPath == "" {
		return
	}
	data := b.emu.render()
	path := b.snapshotPath
	b.chunksSinceWrite = 0
	b.lastWriteAt = b.clock()
	b.mu.Unlock()
	_ = atomicWriteFile(path, data) // best-effort; failure doesn't disrupt PTY drain
	b.mu.Lock()
}

// atomicWriteFile writes data to path via a temp file in the same
// directory, then renames it into place. The parent directory must
// already exist. This avoids torn reads if the process dies between
// the write and rename.
func atomicWriteFile(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("creating snapshot dir: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".snap-*")
	if err != nil {
		return fmt.Errorf("creating temp snapshot: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() { _ = os.Remove(tmpName) }
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		cleanup()
		return fmt.Errorf("writing temp snapshot: %w", err)
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		return fmt.Errorf("closing temp snapshot: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		cleanup()
		return fmt.Errorf("renaming temp snapshot: %w", err)
	}
	return nil
}

// Snapshot returns the current screen state serialized as ANSI bytes.
// The result is suitable for writing into a fresh xterm.js instance to
// reproduce the visual state at the moment of the call — including
// scrollback. xterm processes the byte stream line-by-line: scrollback
// lines we emit first are pushed into xterm's own scrollback as later
// rows scroll them off the visible window, so the user can scroll up
// in the re-mounted terminal to see history beyond the visible
// screen. Lines are CRLF-separated so each starts at column 0 under
// xterm's default LNM-off mode.
func (b *Buffer) Snapshot() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return fixSnapshot(b.emu.render())
}

// Resize updates the emulator's dimensions. Should be called whenever the
// PTY is resized so cursor positioning and line-wrap behavior in the
// snapshot match what the live xterm renders.
func (b *Buffer) Resize(cols, rows int) {
	if cols <= 0 || rows <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.emu.resize(cols, rows)
}

// CellContentAt returns the visible-screen cell content at the given
// (x, y) position. Test affordance — production callers go through
// Snapshot. Returns "" if outside the grid.
func (b *Buffer) CellContentAt(x, y int) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.emu.cellContentAt(x, y)
}

// Dimensions returns the current width/height of the visible screen.
// Test affordance.
func (b *Buffer) Dimensions() (cols, rows int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.emu.dimensions()
}

// Close persists the final snapshot and releases emulator resources.
// Safe to call more than once; only the first call does work.
func (b *Buffer) Close() {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return
	}
	b.closed = true
	// Persist the final snapshot before closing the emulator so
	// Task 3a's dormant-session view has something to render even
	// when the session died unexpectedly (no graceful app shutdown).
	b.writeSnapshotLocked() // may unlock+relock internally
	b.emu.close()
	b.mu.Unlock()
}

// ReadSnapshot reads the persisted snapshot file at path and applies
// fixSnapshot to produce bytes suitable for streaming into xterm.js.
// Returns (nil, nil) when the file does not exist.
func ReadSnapshot(path string) ([]byte, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("reading snapshot: %w", err)
	}
	return fixSnapshot(data), nil
}
