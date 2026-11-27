// Package logring keeps the last lines of a process's output.
package logring

import (
	"bytes"
	"strings"
)

// MaxLogLine caps one captured log line. The rest of an over-long line is
// dropped, so a single huge line (a template or tool-call dump) can neither
// stall capture nor balloon memory.
const MaxLogLine = 8 * 1024

// LineWriter splits a byte stream into log lines. It is written by a single
// os/exec copy goroutine, so it needs no locking of its own.
type LineWriter struct {
	Add  func(string)
	buf  []byte
	over bool
}

func (w *LineWriter) Write(b []byte) (int, error) {
	n := len(b)
	for len(b) > 0 {
		i := bytes.IndexByte(b, '\n')
		chunk := b
		if i >= 0 {
			chunk = b[:i]
		}
		if !w.over {
			if room := MaxLogLine - len(w.buf); len(chunk) > room {
				w.buf = append(w.buf, chunk[:room]...)
				w.over = true
			} else {
				w.buf = append(w.buf, chunk...)
			}
		}
		if i < 0 {
			break
		}
		w.emit()
		b = b[i+1:]
	}
	return n, nil
}

func (w *LineWriter) emit() {
	line := strings.TrimSuffix(string(w.buf), "\r")
	if w.over {
		line += TruncatedMarker
	}
	w.Add(line)
	w.buf = w.buf[:0]
	w.over = false
}

// Flush emits a final line that ended without a newline.
func (w *LineWriter) Flush() {
	if len(w.buf) > 0 || w.over {
		w.emit()
	}
}

type RingBuffer struct {
	lines []string
	size  int
	pos   int
	full  bool
}

func NewRingBuffer(size int) *RingBuffer {
	return &RingBuffer{
		lines: make([]string, size),
		size:  size,
	}
}

func (rb *RingBuffer) Add(line string) {
	rb.lines[rb.pos] = line
	rb.pos++
	if rb.pos >= rb.size {
		rb.pos = 0
		rb.full = true
	}
}

func (rb *RingBuffer) Lines() []string {
	if !rb.full {
		result := make([]string, rb.pos)
		copy(result, rb.lines[:rb.pos])
		return result
	}
	result := make([]string, rb.size)
	copy(result, rb.lines[rb.pos:])
	copy(result[rb.size-rb.pos:], rb.lines[:rb.pos])
	return result
}

const TruncatedMarker = " ...[truncated]"
