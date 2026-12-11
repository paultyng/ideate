package vscreen

import (
	"log/slog"
	"math"

	"go.mitchellh.com/libghostty"
)

// emulator is the libghostty-vt backend.
//
// No WithWritePty callback is registered: xterm.js in the frontend answers
// terminal queries, and answering here too would double-reply to the agent.
type emulator struct {
	term *libghostty.Terminal
	fmt  *libghostty.Formatter
}

// clampDim bounds a dimension to libghostty's uint16 size range.
func clampDim(n int) uint16 {
	return uint16(min(max(n, 1), math.MaxUint16))
}

func newEmulator(cols, rows, scrollback int) *emulator {
	term, err := libghostty.NewTerminal(
		libghostty.WithSize(clampDim(cols), clampDim(rows)),
		libghostty.WithMaxScrollbackLines(uint(scrollback)),
		// The default byte cap is ~10 KB (a few hundred rows); lift it so
		// the line cap governs.
		libghostty.WithMaxScrollbackBytes(1<<40),
	)
	if err != nil {
		// Only fails on invalid size or allocation failure; New already
		// clamps size, so this is out-of-memory territory.
		panic("vscreen: libghostty.NewTerminal: " + err.Error())
	}
	// ExtrasNone: the default extras emit an OSC 4 palette dump that would
	// override the xterm.js theme, and a cursor CUP the main-screen replay
	// must not carry. Trim off: trimming drops trailing blank rows, which
	// leaves the replayed cursor rows above where the agent expects it.
	f, err := libghostty.NewFormatter(term,
		libghostty.WithFormatterFormat(libghostty.FormatterFormatVT),
		libghostty.WithFormatterExtras(libghostty.FormatterExtrasNone),
		libghostty.WithFormatterTrim(false),
	)
	if err != nil {
		term.Close()
		panic("vscreen: libghostty.NewFormatter: " + err.Error())
	}
	return &emulator{term: term, fmt: f}
}

func (e *emulator) write(p []byte) { e.term.VTWrite(p) }

// render emits scrollback plus the active screen as VT sequences. The
// formatter separates rows with CRLF.
func (e *emulator) render() []byte {
	out, err := e.fmt.Format()
	if err != nil {
		slog.Warn("vscreen: ghostty format failed", "err", err)
		return nil
	}
	return out
}

func (e *emulator) resize(cols, rows int) {
	if err := e.term.Resize(clampDim(cols), clampDim(rows), 0, 0); err != nil {
		slog.Warn("vscreen: ghostty resize failed", "cols", cols, "rows", rows, "err", err)
	}
}

func (e *emulator) cellContentAt(x, y int) string {
	if x < 0 || y < 0 {
		return ""
	}
	ref, err := e.term.GridRef(libghostty.Point{Tag: libghostty.PointTagActive, X: uint16(x), Y: uint32(y)})
	if err != nil {
		return ""
	}
	cps, err := ref.Graphemes()
	if err != nil {
		return ""
	}
	r := make([]rune, len(cps))
	for i, cp := range cps {
		r[i] = rune(cp)
	}
	return string(r)
}

func (e *emulator) dimensions() (cols, rows int) {
	c, err := e.term.Cols()
	if err != nil {
		return 0, 0
	}
	r, err := e.term.Rows()
	if err != nil {
		return 0, 0
	}
	return int(c), int(r)
}

func (e *emulator) close() {
	e.fmt.Close()
	e.term.Close()
}
