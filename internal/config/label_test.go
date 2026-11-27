package config

import (
	"strings"
	"testing"
)

func TestInstanceLabels(t *testing.T) {
	base := InstanceConf{Name: "qwen3-0.6b", Model: "/m/qwen.gguf", Port: 9090, GPUIDs: []int{0}}
	for label, ok := range map[string]bool{
		"":                      true,
		"Assistant":             true,
		"Mom's helper 🙂":        true,
		"Помощник":              true,
		strings.Repeat("a", 64): true,
		strings.Repeat("a", 65): false,
		" Assistant":            false,
		"two\nlines":            false,
		"tab\there":             false,
	} {
		ic := base
		ic.Label = label
		if err := ValidateInstance(ic); (err == nil) != ok {
			t.Errorf("label %q: err=%v, want ok=%v", label, err, ok)
		}
	}
}

func TestNewChatModelIsAnInstanceName(t *testing.T) {
	for v, ok := range map[string]bool{"": true, "qwen3-0.6b": true, " Assistant ": true, "a/b": false, "<x>": false} {
		c, err := ChatConf{NewChatModel: v}.clean()
		if (err == nil) != ok {
			t.Errorf("%q: err=%v, want ok=%v", v, err, ok)
		}
		if ok && c.NewChatModel != strings.TrimSpace(v) {
			t.Errorf("%q cleaned to %q", v, c.NewChatModel)
		}
	}
}
