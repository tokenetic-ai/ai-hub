package config

import (
	"testing"
)

// TestReadPagesIsOnByDefault: page reading (web_tools.fetch) and the chat's
// Read pages switch start on; web search stays off until it is set up.
func TestReadPagesIsOnByDefault(t *testing.T) {
	cfg, err := DecodeConfig([]byte("server_bin: /bin/true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.WebTools.Fetch.Enabled || !cfg.Chat.ReadPagesOn() {
		t.Fatalf("page reading %v, the Read pages switch %v", cfg.WebTools.Fetch.Enabled, cfg.Chat.ReadPagesOn())
	}
	if cfg.WebTools.Search.Enabled || cfg.Chat.WebSearch {
		t.Fatal("web search came on too")
	}
	// A section that doesn't say keeps the default; enabled: false is off.
	for yml, want := range map[string]bool{
		"web_tools:\n  max_rounds: 5\n":                 true,
		"web_tools:\n  fetch:\n    approve: ask\n":      true,
		"web_tools:\n  fetch:\n    enabled: false\n":    false,
		"web_tools:\n  fetch:\n    enabled: true\n":     true,
		"chat:\n  read_pages: false\n":                  true, // the switch only
		"chat:\n  web_search: true\n  max_tokens: 10\n": true,
	} {
		cfg, err := DecodeConfig([]byte(yml))
		if err != nil {
			t.Fatalf("%q: %v", yml, err)
		}
		if cfg.WebTools.Fetch.Enabled != want {
			t.Errorf("%q: page reading %v, want %v", yml, cfg.WebTools.Fetch.Enabled, want)
		}
	}
	cfg, _ = DecodeConfig([]byte("chat:\n  read_pages: false\n"))
	if cfg.Chat.ReadPagesOn() {
		t.Error("read_pages: false left the switch on")
	}
}

// TestReadPagesOffSurvivesARestart: an admin who turns page reading or the
// switch off in Settings finds it still off after AI Hub starts again (the
// saved file must say so, since leaving it out now means on).
func TestReadPagesOffSurvivesARestart(t *testing.T) {
	cfg := newSectionsConfig(t)
	if !cfg.Sections()["web_tools"].(WebToolsConf).Fetch.Enabled {
		t.Fatal("a new config has page reading off")
	}
	if _, err := cfg.SetSection("web_tools", []byte(`{"fetch":{"enabled":false}}`), false); err != nil {
		t.Fatal(err)
	}
	off := false
	if _, err := cfg.UpdateSettings(Settings{Chat: &ChatConf{ReadPages: &off}}, false); err != nil {
		t.Fatal(err)
	}
	back, err := LoadConfig(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	if back.WebTools.Fetch.Enabled || back.Chat.ReadPagesOn() {
		t.Fatalf("after a restart: page reading %v, the switch %v", back.WebTools.Fetch.Enabled, back.Chat.ReadPagesOn())
	}
	// On again with a setting of its own keeps both.
	if _, err := back.SetSection("web_tools", []byte(`{"fetch":{"enabled":true,"approve":"ask"}}`), false); err != nil {
		t.Fatal(err)
	}
	if again, err := LoadConfig(cfg.Path); err != nil || !again.WebTools.Fetch.Enabled || again.WebTools.Fetch.Approve != ApproveAsk {
		t.Fatalf("turned on again: %+v %v", again.WebTools.Fetch, err)
	}
}
