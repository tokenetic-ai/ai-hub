package app

import (
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/logring"
)

func TestLineWriterTruncatesLongLines(t *testing.T) {
	var got []string
	w := &logring.LineWriter{Add: func(s string) { got = append(got, s) }}
	long := strings.Repeat("x", 3*logring.MaxLogLine)
	// Feed it in small pieces, as a pipe would.
	data := []byte(long + "\nnext\n")
	for len(data) > 0 {
		n := 1000
		if n > len(data) {
			n = len(data)
		}
		w.Write(data[:n])
		data = data[n:]
	}
	if len(got) != 2 {
		t.Fatalf("got %d lines, want 2", len(got))
	}
	if want := strings.Repeat("x", logring.MaxLogLine) + logring.TruncatedMarker; got[0] != want {
		t.Fatalf("long line = %d bytes, want %d bytes ending in the truncation marker", len(got[0]), len(want))
	}
	if got[1] != "next" {
		t.Fatalf("line after the long one = %q, want %q", got[1], "next")
	}
}
