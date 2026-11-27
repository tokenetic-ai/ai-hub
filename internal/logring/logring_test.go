package logring

import (
	"reflect"
	"testing"
)

func TestLineWriterSplitsLines(t *testing.T) {
	var got []string
	w := &LineWriter{Add: func(s string) { got = append(got, s) }}
	for _, chunk := range []string{"alpha\nbe", "ta\r\n\ngam", "ma"} {
		if n, err := w.Write([]byte(chunk)); err != nil || n != len(chunk) {
			t.Fatalf("Write(%q) = %d, %v", chunk, n, err)
		}
	}
	w.Flush()
	want := []string{"alpha", "beta", "", "gamma"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("lines = %q, want %q", got, want)
	}
}
