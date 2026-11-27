package config

import (
	"path/filepath"
	"testing"
)

// TestHubDirPrecedence (P2): matches huggingface_hub: HF_HUB_CACHE, then
// HUGGINGFACE_HUB_CACHE, then HF_HOME/hub, then XDG_CACHE_HOME/huggingface/hub.
func TestHubDirPrecedence(t *testing.T) {
	home := hermeticCaches(t)
	t.Setenv("HF_HOME", "")
	t.Setenv("XDG_CACHE_HOME", "")
	if got, want := HuggingfaceHubDir(), filepath.Join(home, ".cache", "huggingface", "hub"); got != want {
		t.Errorf("default = %q, want %q", got, want)
	}
	t.Setenv("XDG_CACHE_HOME", "/xdg")
	if got := HuggingfaceHubDir(); got != "/xdg/huggingface/hub" {
		t.Errorf("XDG = %q", got)
	}
	t.Setenv("HF_HOME", "/hfhome")
	if got := HuggingfaceHubDir(); got != "/hfhome/hub" {
		t.Errorf("HF_HOME = %q", got)
	}
	t.Setenv("HUGGINGFACE_HUB_CACHE", "/legacy/")
	if got := HuggingfaceHubDir(); got != "/legacy" {
		t.Errorf("HUGGINGFACE_HUB_CACHE = %q, want cleaned /legacy", got)
	}
	t.Setenv("HF_HUB_CACHE", "/hub/")
	if got := HuggingfaceHubDir(); got != "/hub" {
		t.Errorf("HF_HUB_CACHE = %q, want cleaned /hub", got)
	}
}
