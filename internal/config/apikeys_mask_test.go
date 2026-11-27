package config

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
)

const (
	aliceKey = "sk-lm-alice0123456789abcd"
	bobKey   = "sk-lm-bob0123456789wxyz"
)

func keysConfig(t *testing.T) *Config {
	t.Helper()
	cfg := newSectionsConfig(t)
	keys := []APIKey{{Name: "alice", Key: aliceKey, RPM: 60}, {Key: bobKey}}
	if _, err := cfg.UpdateSettings(Settings{APIKeys: &keys}, true); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// TestSettingsShowKeysMasked: Settings never sends a whole key back, only its
// start and end and an id to send it back with.
func TestSettingsShowKeysMasked(t *testing.T) {
	cfg := keysConfig(t)
	s := cfg.GetSettings()
	b, _ := json.Marshal(s)
	if strings.Contains(string(b), aliceKey) || strings.Contains(string(b), bobKey) {
		t.Fatalf("a whole key in the settings: %s", b)
	}
	got := *s.APIKeys
	if len(got) != 2 || got[0].Key != "sk-…abcd" || got[0].ID != KeyID(aliceKey) || got[1].Key != "sk-…wxyz" || got[1].ID != KeyID(bobKey) {
		t.Fatalf("keys: %+v", got)
	}
	if MaskKey("short") != "…" || MaskKey("") != "" {
		t.Errorf("short keys: %q %q", MaskKey("short"), MaskKey(""))
	}

	// Sent back as shown, with changes to the rest, they keep their values
	// and need no password; neither does removing one.
	got[0].RPM, got[1].Name = 30, "bob"
	if reason, err := cfg.UpdateSettings(Settings{APIKeys: &got}, false); err != nil || reason != "" {
		t.Fatalf("round trip: %q %v", reason, err)
	}
	if cfg.APIKeys[0].Key != aliceKey || cfg.APIKeys[0].RPM != 30 || cfg.APIKeys[1].Key != bobKey || cfg.APIKeys[1].Name != "bob" {
		t.Fatalf("after the round trip: %+v", cfg.APIKeys)
	}
	empty := []APIKey{{ID: KeyID(aliceKey), Name: "alice"}}
	if reason, err := cfg.UpdateSettings(Settings{APIKeys: &empty}, false); err != nil || reason != "" || len(cfg.APIKeys) != 1 || cfg.APIKeys[0].Key != aliceKey {
		t.Fatalf("an empty key with its id, bob removed: %q %v %+v", reason, err, cfg.APIKeys)
	}
	// An app that sends the whole key it already has changes nothing either.
	whole := []APIKey{{Name: "alice", Key: aliceKey}}
	if reason, err := cfg.UpdateSettings(Settings{APIKeys: &whole}, false); err != nil || reason != "" {
		t.Errorf("a whole known key: %q %v", reason, err)
	}

	for name, bad := range map[string][]APIKey{
		"a shortened key without its id": {{Name: "x", Key: "sk-…abcd"}},
		"an id nobody has":               {{ID: "0123456789abcdef", Key: "sk-…abcd"}},
	} {
		if _, err := cfg.UpdateSettings(Settings{APIKeys: &bad}, true); err == nil {
			t.Errorf("%s: saved", name)
		}
	}
}

// TestNewKeysNeedThePassword: a new key, or a new value for one, lets
// another app in, so it needs the admin's password.
func TestNewKeysNeedThePassword(t *testing.T) {
	cfg := keysConfig(t)
	shown := *cfg.GetSettings().APIKeys
	for name, keys := range map[string][]APIKey{
		"a new key":         append(append([]APIKey{}, shown...), APIKey{Name: "carol", Key: "sk-lm-carol0123456789"}),
		"a key's new value": {{ID: shown[0].ID, Name: "alice", Key: "sk-lm-alice-new-0123456789"}, shown[1]},
	} {
		reason, err := cfg.UpdateSettings(Settings{APIKeys: &keys}, false)
		if !errors.Is(err, ErrConfirmNeeded) || !strings.Contains(reason, "API key") || len(cfg.APIKeys) != 2 || cfg.APIKeys[0].Key != aliceKey {
			t.Errorf("%s unconfirmed: %q %v %+v", name, reason, err, cfg.APIKeys)
		}
	}
	keys := append(append([]APIKey{}, shown...), APIKey{Name: "carol", Key: "sk-lm-carol0123456789"})
	if _, err := cfg.UpdateSettings(Settings{APIKeys: &keys}, true); err != nil || len(cfg.APIKeys) != 3 {
		t.Fatalf("confirmed: %v %+v", err, cfg.APIKeys)
	}
}

const exportFile = `# my config
server_bin: /usr/bin/true   # keep this comment
api_keys:
  - sk-lm-bob0123456789wxyz
  - name: alice   # her phone
    key: "sk-lm-alice0123456789abcd"
    rpm: 60
  - {name: "dé", key: 'sk-lm-dee0123456789dddd', rpm: 1}
default_model: ""
`

// TestExportMasksKeys: the exported file is the config file with each key
// shortened, everything else byte for byte.
func TestExportMasksKeys(t *testing.T) {
	out, err := MaskAPIKeys([]byte(exportFile))
	if err != nil {
		t.Fatal(err)
	}
	// Each key keeps its quoting, so an import of the export is byte-exact.
	want := strings.NewReplacer(`  - sk-lm-bob0123456789wxyz`, `  - sk-…wxyz`,
		`"sk-lm-alice0123456789abcd"`, `"sk-…abcd"`, `'sk-lm-dee0123456789dddd'`, `'sk-…dddd'`).Replace(exportFile)
	if string(out) != want {
		t.Fatalf("got:\n%s\nwant:\n%s", out, want)
	}
	if same, err := MaskAPIKeys([]byte("server_bin: /x\n")); err != nil || string(same) != "server_bin: /x\n" {
		t.Errorf("no keys: %q %v", same, err)
	}
}

// TestImportRestoresMaskedKeys: importing an exported file keeps the keys
// AI Hub has; a shortened key it doesn't have is refused.
func TestImportRestoresMaskedKeys(t *testing.T) {
	cfg := newSectionsConfig(t)
	if err := os.WriteFile(cfg.Path, []byte(exportFile), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	masked, _ := MaskAPIKeys([]byte(exportFile))
	back, err := cfg.UnmaskAPIKeys(masked)
	if err != nil || string(back) != exportFile {
		t.Fatalf("round trip (%v):\n%s", err, back)
	}
	// An empty key is found by its name.
	back, err = cfg.UnmaskAPIKeys([]byte("server_bin: /x\napi_keys:\n  - name: alice\n    key:\n  - {name: Dé, key: ''}\n"))
	if err != nil || !strings.Contains(string(back), `key: "sk-lm-alice0123456789abcd"`) || !strings.Contains(string(back), `key: 'sk-lm-dee0123456789dddd'`) {
		t.Fatalf("empty keys (%v):\n%s", err, back)
	}
	if _, err := cfg.UnmaskAPIKeys([]byte("server_bin: /x\napi_keys:\n  - \"sk-…zzzz\"\n")); err == nil || !strings.Contains(err.Error(), "sk-…zzzz") {
		t.Errorf("a shortened key AI Hub doesn't have: %v", err)
	}

	n, err := DecodeConfig([]byte(exportFile))
	if err != nil {
		t.Fatal(err)
	}
	if r := cfg.SensitiveChanges(n); len(r) != 0 {
		t.Errorf("the same keys: %v", r)
	}
	n.APIKeys = append(n.APIKeys, APIKey{Name: "eve", Key: "sk-lm-eve0123456789"})
	if r := cfg.SensitiveChanges(n); len(r) != 1 || !strings.HasPrefix(r[0], "api_keys:") {
		t.Errorf("a new key: %v", r)
	}
}
