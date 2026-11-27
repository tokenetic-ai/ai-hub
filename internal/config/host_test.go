package config

import (
	"errors"
	"strings"
	"testing"
)

// TestHostDefaultsToLoopback: without a host, the model servers listen only
// on this machine and are reached through AI Hub; a file that sets one keeps
// it.
func TestHostDefaultsToLoopback(t *testing.T) {
	cfg, err := LoadConfig(writeConfig(t, validBase))
	if err != nil || cfg.Host != "127.0.0.1" {
		t.Fatalf("default host = %q (%v)", cfg.Host, err)
	}
	cfg, err = LoadConfig(writeConfig(t, validBase+"host: 0.0.0.0\n"))
	if err != nil || cfg.Host != "0.0.0.0" {
		t.Fatalf("a file's host = %q (%v)", cfg.Host, err)
	}
	for _, bad := range []string{"a b", "-x", "0.0.0.0 --tools", "http://x"} {
		if _, err := decodeAndValidate(validBase + "host: '" + bad + "'\n"); err == nil || !strings.Contains(err.Error(), "host") {
			t.Errorf("host %q: %v", bad, err)
		}
	}
	for _, ok := range []string{"127.0.0.1", "::1", "localhost", "0.0.0.0", "192.168.1.5", "ai.lan", "::"} {
		if _, err := decodeAndValidate(validBase + "host: '" + ok + "'\n"); err != nil {
			t.Errorf("host %q: %v", ok, err)
		}
	}
}

// TestHostChangeNeedsThePassword: a host other than this machine lets the
// network reach the models without signing in or a key, so Settings and an
// import make that change only with the admin's password.
func TestHostChangeNeedsThePassword(t *testing.T) {
	cfg := newSectionsConfig(t)
	if cfg.Host != "127.0.0.1" {
		t.Fatalf("starter host %q", cfg.Host)
	}
	reason, err := cfg.UpdateSettings(Settings{Host: "0.0.0.0"}, false)
	if !errors.Is(err, ErrConfirmNeeded) || !strings.Contains(reason, "without signing in") || cfg.Host != "127.0.0.1" {
		t.Fatalf("unconfirmed: %q %v %q", reason, err, cfg.Host)
	}
	if _, err := cfg.UpdateSettings(Settings{Host: "bad host"}, true); err == nil || !strings.Contains(err.Error(), "host") {
		t.Errorf("a bad host: %v", err)
	}
	n, _ := LoadConfig(cfg.Path)
	n.Host = "0.0.0.0"
	if r := cfg.SensitiveChanges(n); len(r) != 1 || !strings.HasPrefix(r[0], "host:") {
		t.Errorf("import: %v", r)
	}
	if _, err := cfg.UpdateSettings(Settings{Host: "0.0.0.0"}, true); err != nil || cfg.Host != "0.0.0.0" {
		t.Fatalf("confirmed: %v %q", err, cfg.Host)
	}
	// The same address again, and back to this machine, need none.
	for _, h := range []string{"0.0.0.0", "localhost", "::1", "127.0.0.1"} {
		if reason, err := cfg.UpdateSettings(Settings{Host: h}, false); err != nil || reason != "" || cfg.Host != h {
			t.Errorf("%s: %q %v %q", h, reason, err, cfg.Host)
		}
	}
	n, _ = LoadConfig(cfg.Path)
	if r := cfg.SensitiveChanges(n); len(r) != 0 {
		t.Errorf("same file: %v", r)
	}
}
