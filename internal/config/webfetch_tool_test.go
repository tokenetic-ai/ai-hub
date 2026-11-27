package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestWebFetchConfigRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	in := "server_bin: /bin/true\nweb_tools:\n  fetch:\n    enabled: true\n    approve: ask\n    users: false\n    max_bytes: 2MB\n    timeout: 30s\n    allow_hosts: [wiki.lan, 10.0.0.0/8]\n"
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	f := cfg.WebTools.Fetch
	if !f.Enabled || f.Approve != ApproveAsk || f.Users == nil || *f.Users || f.MaxBytes != 2<<20 || f.Timeout.Duration != 30*time.Second || strings.Join(f.AllowHosts, ",") != "wiki.lan,10.0.0.0/8" || cfg.WebTools.Search.Enabled {
		t.Fatalf("loaded %+v", f)
	}
	cfg.Mu.Lock()
	if err := cfg.saveLocked(); err != nil {
		t.Fatal(err)
	}
	cfg.Mu.Unlock()
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "max_bytes: 2MB") {
		t.Errorf("saved:\n%s", b)
	}
	again, err := LoadConfig(path)
	if err != nil || !reflect.DeepEqual(again.WebTools, cfg.WebTools) {
		t.Errorf("after a save: %+v %v", again.WebTools, err)
	}
	for _, bad := range []string{"    max_bytes: lots\n", "    allow_hosts: [127.0.0.1]\n", "    approve: never\n"} {
		os.WriteFile(path, []byte("server_bin: /bin/true\nweb_tools:\n  fetch:\n    enabled: true\n"+bad), 0o600)
		if _, err := LoadConfig(path); err == nil {
			t.Errorf("%q loaded", bad)
		}
	}
}
