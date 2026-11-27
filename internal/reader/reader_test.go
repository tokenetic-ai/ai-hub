package reader

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestCleanDescription(t *testing.T) {
	for in, want := range map[string]string{
		"<think>\nlet me look\n</think>\n\nA dog.": "A dog.",
		"<think>still thinking":                    "",
		"Plain\r\n\r\n\r\ntext​":                   "Plain\n\ntext",
	} {
		if got, _ := cleanDescription(in); got != want {
			t.Errorf("cleanDescription(%q) = %q, want %q", in, got, want)
		}
	}
	long, cut := cleanDescription(strings.Repeat("é", config.MaxReaderTextBytes))
	if !cut || len(long) > config.MaxReaderTextBytes || !utf8.ValidString(long) {
		t.Errorf("long description: cut %v, %d bytes", cut, len(long))
	}
}
