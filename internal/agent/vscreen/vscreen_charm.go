//go:build !ghostty

package vscreen

import (
	"bytes"
	"io"
	"regexp"

	"github.com/charmbracelet/x/vt"
)

// emulator is the charmbracelet/x/vt backend.
type emulator struct {
	vt *vt.Emulator
}

// newEmulator constructs the vt backend.
//
// vt.Emulator's Write path runs response handlers (DA1, cursor-position
// reports, etc.) that push bytes into an internal unbuffered io.Pipe.
// Those responses are meant for the upstream agent, but in Ideate the
// frontend xterm.js already handles terminal-query responses via PTY
// stdin. If nobody drains the pipe, the first response write blocks
// forever inside Feed and the entire drain goroutine deadlocks — frontend
// renders no output at all. So we spawn a goroutine that reads-and-
// discards the emulator's input pipe for the lifetime of the Buffer.
func newEmulator(cols, rows, scrollback int) *emulator {
	e := vt.NewEmulator(cols, rows)
	e.SetScrollbackSize(scrollback)
	go func() {
		_, _ = io.Copy(io.Discard, e)
	}()
	return &emulator{vt: e}
}

func (e *emulator) write(p []byte) { _, _ = e.vt.Write(p) }

// render produces the ANSI snapshot bytes.
//
// vt.Emulator.Render() only renders the visible screen, so we
// concatenate the rendered scrollback ahead of it. vt.Render() (and
// uv.Line.Render()) separate lines with bare LF, but xterm.js (with
// LNM off, the default) treats LF as cursor-down-only — each
// subsequent line would start at the previous line's end column,
// producing a staircased "wrapping offset" pattern. Convert to CRLF
// so every line starts at column 0.
//
// The alt-screen replay path (DECSET ?1049 enter + cursor restore)
// was removed in 2026-06: no agent we run uses alt-screen any more
// (testagent v0.4+ uses bubbletea inline mode; Claude Code v2.1+
// emits zero ?1049h/?1049l, verified by direct PTY probe). The
// emu.IsAltScreen() accessor is kept available in case a future
// agent reintroduces alt-screen mode; the snapshot path was the
// only caller.
func (e *emulator) render() []byte {
	var buf bytes.Buffer
	if sb := e.vt.Scrollback(); sb != nil {
		for _, line := range sb.Lines() {
			buf.WriteString(line.Render())
			buf.WriteString("\r\n")
		}
	}
	buf.Write(bytes.ReplaceAll([]byte(e.vt.Render()), []byte("\n"), []byte("\r\n")))
	return buf.Bytes()
}

func (e *emulator) resize(cols, rows int) { e.vt.Resize(cols, rows) }

func (e *emulator) cellContentAt(x, y int) string {
	c := e.vt.CellAt(x, y)
	if c == nil {
		return ""
	}
	return c.Content
}

func (e *emulator) dimensions() (cols, rows int) { return e.vt.Width(), e.vt.Height() }

// close releases the vt emulator.
//
// Known race: vt.Emulator's `e.closed` field is unsynchronized
// between Read (emulator.go:252) and Close (emulator.go:265), and
// the drain goroutine in newEmulator reads `e.closed` while this close
// writes it. The race detector flags this ~2% of the time, surfacing
// most often as a flake in `TestCoordinator_Write`.
//
// Upstream is aware: charmbracelet/x#850 attempted a fix but was
// reverted 26 minutes later by #851 because the same change "causes
// data races, despite tests looking like they pass", and even a
// follow-up `atomic.Bool` attempt hit "various other places where
// there are data races". The maintainer punted.
//
// Local workarounds (waiting on a drain channel after Close; using
// a DA1 query to wake the parked Read before Close; making Close a
// no-op and leaking the goroutine) each have their own side effects
// — see the discussion archived in the original vscreen race plan.
// We accept the low-frequency flake here rather than fight upstream.
func (e *emulator) close() { _ = e.vt.Close() }

// fixSnapshot repairs backend-specific render bugs before bytes reach xterm.
func fixSnapshot(in []byte) []byte { return fixOSC8Swap(in) }

// osc8SwapRE matches a fully-formed OSC 8 sequence emitted by ultraviolet's
// Buffer.Render(): ESC ] 8 ; <first> ; <second> ST, where ST is BEL (\x07)
// or ESC \. Captures the two semicolon-separated slots so fixOSC8Swap can
// swap them back into spec order.
//
// Charset note: per OSC 8 spec, params can contain '=' and ':'; URIs are
// percent-encoded so semicolons inside the URI are %3B. Splitting on the
// first two semicolons after the '8;' opener is therefore unambiguous.
var osc8SwapRE = regexp.MustCompile("\x1b\\]8;([^;]*);([^\x07\x1b]*)(\x07|\x1b\\\\)")

// fixOSC8Swap reverses the URL/Params swap introduced by
// charmbracelet/x/vt's handleHyperlink. The upstream parser stores
// parts[1] (the params slot in ESC ] 8 ; <params> ; <uri> ST) into
// Link.URL and parts[2] (the uri slot) into Link.Params; when
// ultraviolet later renders the buffer via ansi.SetHyperlink(URL,
// Params), the emitted bytes have the two fields in the OPPOSITE
// slots from what they came in as. The common case — input
// "ESC]8;;<uri>ESC\" with no params — yields output "ESC]8;<uri>;BEL"
// (URI in the params slot, URI slot empty), which xterm.js treats
// as a link with empty URI: visible styling but no hover, no click.
//
// We undo the swap by re-emitting every OSC 8 open sequence with
// the two slots flipped. The close sequence "ESC]8;;BEL" has both
// slots empty so the swap is a no-op.
//
// Upstream bug: github.com/charmbracelet/x/vt/osc.go:handleHyperlink
// (still present on main as of 2026-05-22). Fix submitted as
// https://github.com/charmbracelet/x/pull/868 — TODO: remove this
// workaround when that PR merges and we bump the vt dep. The
// round-trip test in vscreen_test.go will fail loudly if upstream
// lands but the workaround remains, since a fixed vt + our swap
// produces double-swapped output.
func fixOSC8Swap(in []byte) []byte {
	return osc8SwapRE.ReplaceAll(in, []byte("\x1b]8;$2;$1$3"))
}
