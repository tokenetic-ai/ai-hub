package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadModeSettings(t *testing.T) {
	cfg := &Config{ServerBin: "/x", Path: filepath.Join(t.TempDir(), "config.yaml")}
	if s := cfg.GetSettings(); s.LoadMode == nil || *s.LoadMode != LoadModeDefault {
		t.Errorf("unset reads as default: %v", s.LoadMode)
	}
	dio := "dio"
	if _, err := cfg.UpdateSettings(Settings{LoadMode: &dio}, true); err != nil {
		t.Fatal(err)
	}
	if cfg.LoadMode != "dio" {
		t.Errorf("load_mode = %q", cfg.LoadMode)
	}
	def := LoadModeDefault
	if _, err := cfg.UpdateSettings(Settings{LoadMode: &def}, true); err != nil || cfg.LoadMode != "" {
		t.Errorf("default is stored as unset: %q %v", cfg.LoadMode, err)
	}
	bad := "mlock"
	if _, err := cfg.UpdateSettings(Settings{LoadMode: &bad}, true); err == nil || !strings.Contains(err.Error(), "load_mode") {
		t.Errorf("mlock isn't offered: %v", err)
	}
	if err := ValidateInstance(InstanceConf{Name: "a", Model: "/m.gguf", Port: 1, GPUIDs: []int{0}, LoadMode: "fast"}); err == nil {
		t.Error("an instance's load_mode is checked")
	}
	if _, err := decodeAndValidate("server_bin: /x\nload_mode: weird\n"); err == nil {
		t.Error("a file's load_mode is checked")
	}
}
