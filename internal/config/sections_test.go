package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func newSectionsConfig(t *testing.T) *Config {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, StarterConfig("/opt/homebrew/bin/llama-server", "metal"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

// Every section reads back as it was written: saving a section the admin
// didn't touch changes nothing and asks for no password.
func TestSectionsRoundTrip(t *testing.T) {
	cfg := newSectionsConfig(t)
	before := cfg.SectionsSig()
	for name, v := range cfg.Sections() {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if reason, err := cfg.SetSection(name, raw, false); err != nil || reason != "" {
			t.Errorf("%s unchanged: reason=%q err=%v (%s)", name, reason, err, raw)
		}
	}
	if cfg.SectionsSig() != before {
		t.Error("saving untouched sections changed them")
	}
}

func TestSectionChangeIsSavedAndValidated(t *testing.T) {
	cfg := newSectionsConfig(t)
	raw := []byte(`{"enabled": true, "url": "http://127.0.0.1:9998", "timeout": "45s"}`)
	if _, err := cfg.SetSection("tika", raw, false); err != nil {
		t.Fatal(err)
	}
	again, err := LoadConfig(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	if !again.Tika.Enabled || again.Tika.URL != "http://127.0.0.1:9998" || again.Tika.Timeout.Duration.String() != "45s" {
		t.Errorf("not saved: %+v", again.Tika)
	}
	sig := cfg.SectionsSig()
	for _, bad := range []struct{ name, raw string }{
		{"tika", `{"enabled": true, "url": "not a url"}`},
		{"tika", `{"enabled": true, "url": "http://x", "nope": 1}`},
		{"network", `{"manager_port": 0}`},
		{"nope", `{}`},
	} {
		if _, err := cfg.SetSection(bad.name, []byte(bad.raw), true); err == nil {
			t.Errorf("%s %s was accepted", bad.name, bad.raw)
		}
	}
	if cfg.SectionsSig() != sig {
		t.Error("a refused change was kept")
	}
}

func TestSensitiveSectionsNeedConfirming(t *testing.T) {
	cfg := newSectionsConfig(t)
	self, err := os.Executable() // an executable file that surely exists
	if err != nil {
		t.Fatal(err)
	}
	change, _ := json.Marshal(ProgramsSection{ServerBin: self})
	reason, err := cfg.SetSection("programs", change, false)
	if !errors.Is(err, ErrConfirmNeeded) || !strings.Contains(reason, "program") {
		t.Fatalf("unconfirmed program change: %q %v", reason, err)
	}
	if cfg.ServerBin == self {
		t.Fatal("an unconfirmed sensitive change was made")
	}
	if _, err := cfg.SetSection("programs", change, true); err != nil || cfg.ServerBin != self {
		t.Fatalf("confirmed: %v %q", err, cfg.ServerBin)
	}

	missing, _ := json.Marshal(ProgramsSection{ServerBin: "/nonexistent/llama-server"})
	if _, err := cfg.SetSection("programs", missing, true); err == nil || !strings.Contains(err.Error(), "no /nonexistent/llama-server") {
		t.Errorf("a missing program: %v", err)
	}
	notExec := filepath.Join(t.TempDir(), "llama-server")
	os.WriteFile(notExec, []byte("x"), 0o644)
	raw, _ := json.Marshal(ProgramsSection{ServerBin: notExec})
	if _, err := cfg.SetSection("programs", raw, true); err == nil || !strings.Contains(err.Error(), "isn't executable") {
		t.Errorf("a file that isn't executable: %v", err)
	}

	for name, raw := range map[string]string{
		"network":    `{"manager_port": 8080, "allowed_hosts": ["ai.home"], "cors_origins": []}`,
		"mcp":        `{"servers": {"fs": {"command": "` + self + `"}}}`,
		"public_api": `{"tailscale_funnel": true}`,
		"cloud":      `{"base_url": "https://example.com/v1"}`,
	} {
		if reason, err := cfg.SetSection(name, []byte(raw), false); !errors.Is(err, ErrConfirmNeeded) || reason == "" {
			t.Errorf("%s: %q %v", name, reason, err)
		}
	}
	// A port change alone isn't sensitive.
	if _, err := cfg.SetSection("network", []byte(`{"manager_port": 8181, "allowed_hosts": [], "cors_origins": []}`), false); err != nil || cfg.ManagerPort != 8181 {
		t.Errorf("port: %v %d", err, cfg.ManagerPort)
	}
}

func TestSecretsStayOutOfTheConfig(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	s, err := LoadSecrets(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Set("GITHUB_TOKEN", "k-123"); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(filepath.Join(dir, SecretsFileName))
	if err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("secrets file: %v %v", st, err)
	}
	UseSecrets(s)
	t.Cleanup(func() { UseSecrets(nil) })
	if v, ok := LookupSecret("GITHUB_TOKEN"); !ok || v != "k-123" {
		t.Errorf("lookup: %q %v", v, ok)
	}
	t.Setenv("ONLY_IN_ENV", "env")
	if v, ok := LookupSecret("ONLY_IN_ENV"); !ok || v != "env" {
		t.Errorf("the environment still counts: %q %v", v, ok)
	}
	again, _ := LoadSecrets(cfgPath)
	if n := again.Names(); len(n) != 1 || n[0] != "GITHUB_TOKEN" {
		t.Errorf("reloaded names: %v", n)
	}
	if err := s.Set("GITHUB_TOKEN", ""); err != nil || len(s.Names()) != 0 {
		t.Errorf("remove: %v %v", err, s.Names())
	}
	for _, bad := range [][2]string{{"1X", "v"}, {"A-B", "v"}, {"OK", "two\nlines"}} {
		if err := s.Set(bad[0], bad[1]); err == nil {
			t.Errorf("accepted %q=%q", bad[0], bad[1])
		}
	}
}

// The example config fills in most sections; each must survive the trip
// through Settings' JSON unchanged.
func TestSectionsRoundTripTheExample(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "example.config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	before := cfg.Sections()
	for name, v := range before {
		raw, _ := json.Marshal(v)
		if reason, err := cfg.SetSection(name, raw, false); err != nil || reason != "" {
			t.Errorf("%s: reason=%q err=%v", name, reason, err)
		}
	}
	after := cfg.Sections()
	for name := range before {
		b1, _ := json.Marshal(before[name])
		b2, _ := json.Marshal(after[name])
		if string(b1) != string(b2) {
			t.Errorf("%s changed:\n%s\n%s", name, b1, b2)
		}
	}
}

// TestServiceAddressesOnOtherMachinesNeedThePassword: Tika and SearXNG on
// this machine (what Settings starts with Docker) need no password; an
// address elsewhere does, since documents or searches go there.
func TestServiceAddressesOnOtherMachinesNeedThePassword(t *testing.T) {
	cfg := newSectionsConfig(t)
	for _, local := range []string{"http://127.0.0.1:9998", "http://localhost:9998", "http://[::1]:9998"} {
		if reason, err := cfg.SetSection("tika", []byte(`{"enabled":true,"url":"`+local+`"}`), false); err != nil || reason != "" {
			t.Errorf("tika at %s: %q %v", local, reason, err)
		}
	}
	if reason, err := cfg.SetSection("tika", []byte(`{"enabled":true,"url":"http://nas.lan:9998"}`), false); !errors.Is(err, ErrConfirmNeeded) || !strings.Contains(reason, "documents") {
		t.Errorf("tika elsewhere: %q %v", reason, err)
	}
	if reason, err := cfg.SetSection("web_tools", []byte(`{"search":{"enabled":true,"url":"http://127.0.0.1:8888"}}`), false); err != nil || reason != "" {
		t.Errorf("searxng here: %q %v", reason, err)
	}
	if reason, err := cfg.SetSection("web_tools", []byte(`{"search":{"enabled":true,"url":"https://searx.example.org"}}`), false); !errors.Is(err, ErrConfirmNeeded) || !strings.Contains(reason, "searches") {
		t.Errorf("searxng elsewhere: %q %v", reason, err)
	}
}
