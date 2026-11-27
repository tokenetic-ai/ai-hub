package llm

import (
	"strings"
	"testing"
)

func TestFenceOutlastsBackticksInside(t *testing.T) {
	if got := Fence("plain"); got != "```\nplain\n```" {
		t.Errorf("plain: %q", got)
	}
	got := Fence("a\n```go\nx\n```\n")
	if !strings.HasPrefix(got, "````\n") || !strings.HasSuffix(got, "\n````") {
		t.Errorf("a document with its own fences must get a longer one: %q", got)
	}
}
