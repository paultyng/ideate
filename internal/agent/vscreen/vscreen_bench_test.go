package vscreen

import (
	"fmt"
	"strings"
	"testing"
)

// benchFixture is 10,000 lines of mixed plain, SGR-colored and OSC 8
// linked text, roughly the shape of agent output.
func benchFixture() []byte {
	var sb strings.Builder
	for i := range 10000 {
		switch i % 4 {
		case 0:
			fmt.Fprintf(&sb, "%05d %s\r\n", i, strings.Repeat("plain text ", 9))
		case 1:
			fmt.Fprintf(&sb, "%05d \x1b[1;32mok\x1b[0m \x1b[38;5;214m%s\x1b[0m\r\n", i, strings.Repeat("colored ", 10))
		case 2:
			fmt.Fprintf(&sb, "%05d see \x1b]8;;https://example.com/%d\x1b\\link %d\x1b]8;;\x1b\\ done\r\n", i, i, i)
		default:
			fmt.Fprintf(&sb, "%05d %s\r\n", i, strings.Repeat("x", 150)) // wraps at 120
		}
	}
	return []byte(sb.String())
}

func feedChunks(b *Buffer, data []byte) {
	const chunk = 4096
	for len(data) > 0 {
		n := min(chunk, len(data))
		b.Feed(data[:n])
		data = data[n:]
	}
}

func BenchmarkFeed(b *testing.B) {
	data := benchFixture()
	b.SetBytes(int64(len(data)))
	b.ReportAllocs()
	for b.Loop() {
		buf := New(120, 40)
		feedChunks(buf, data)
		buf.Close()
	}
}

func BenchmarkSnapshot(b *testing.B) {
	buf := New(120, 40)
	defer buf.Close()
	feedChunks(buf, benchFixture())
	b.ReportAllocs()
	var n int
	for b.Loop() {
		n = len(buf.Snapshot())
	}
	b.ReportMetric(float64(n), "snapshot-bytes")
}
