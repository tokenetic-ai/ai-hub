package openaiapi

import (
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestKeyAllowsMatchesNamesAndPatterns(t *testing.T) {
	k := config.APIKey{Key: "k", Models: []string{"c", "Qwen*", "img-?"}}
	for name, want := range map[string]bool{"c": true, "C": true, "qwen3-32b": true, "QWEN": true, "img-1": true, "img-10": false, "cc": false, "glm": false} {
		if got := k.Allows(name); got != want {
			t.Errorf("%q: %v, want %v", name, got, want)
		}
	}
	if !(config.APIKey{Key: "k"}).Allows("anything") {
		t.Error("a key without models may use every one")
	}
	if got := groupDigits(2000000); got != "2,000,000" {
		t.Errorf("groupDigits: %s", got)
	}
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 123456: "123,456", 1000000000000: "1,000,000,000,000"} {
		if got := groupDigits(n); got != want {
			t.Errorf("groupDigits(%d) = %s", n, got)
		}
	}
}
