package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestTikaConfigRules(t *testing.T) {
	for in, ok := range map[string]bool{
		"tika: {enabled: true, url: http://127.0.0.1:9998}":                true,
		"tika: {enabled: true, url: 'https://tika.lan/base', timeout: 5m}": true,
		"tika: {enabled: false, url: http://x:9998}":                       true,
		"tika: {enabled: true}":                                            false,
		"tika: {enabled: true, url: 'ftp://x'}":                            false,
		"tika: {enabled: true, url: 'http://x:9998/?q=1'}":                 false,
		"tika: {enabled: true, url: http://x, timeout: -1s}":               false,
		"tika: {enabled: true, uri: http://x}":                             false,
	} {
		cfg, err := DecodeConfig([]byte("server_bin: /bin/true\n" + in))
		if err == nil {
			err = cfg.Validate()
		}
		if (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok %v", in, err, ok)
		}
	}

	// A save must keep the section, and not add one to configs without it.
	dir := t.TempDir()
	for name, in := range map[string]string{"with": "server_bin: /bin/true\ntika:\n  enabled: true\n  url: http://127.0.0.1:9998\n  timeout: 90s\n", "without": "server_bin: /bin/true\n"} {
		path := filepath.Join(dir, name+".yaml")
		os.WriteFile(path, []byte(in), 0o600)
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Mu.Lock()
		cfg.NGL = 12
		err = cfg.saveLocked()
		cfg.Mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		out, _ := os.ReadFile(path)
		again, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if name == "with" && (again.Tika != TikaConf{Enabled: true, URL: "http://127.0.0.1:9998", Timeout: Duration{90 * time.Second}}) {
			t.Errorf("tika section lost on save:\n%s", out)
		}
		if name == "without" && strings.Contains(string(out), "tika") {
			t.Errorf("a config without Tika gained a tika section:\n%s", out)
		}
	}
}

func TestCloudConfigRules(t *testing.T) {
	for in, ok := range map[string]bool{
		"":                        true,
		"cloud: {enabled: false}": true,
		"cloud: {base_url: 'https://api.tokenetic.ai/v1', max_concurrent: 8}": true,
		"cloud: {base_url: 'https://openrouter.ai/api/v1/'}":                  true,
		"cloud: {base_url: 'http://127.0.0.1:9000/v1'}":                       true,
		"cloud: {base_url: 'http://localhost:9000/v1'}":                       true,
		"cloud: {base_url: 'http://api.tokenetic.ai/v1'}":                     false,
		"cloud: {base_url: 'https://api.tokenetic.ai'}":                       false,
		"cloud: {base_url: 'https://u:p@api.tokenetic.ai/v1'}":                false,
		"cloud: {base_url: 'https://api.tokenetic.ai/v1?x=1'}":                false,
		"cloud: {base_url: 'ftp://api.tokenetic.ai/v1'}":                      false,
		"cloud: {max_concurrent: -1}":                                         false,
		"cloud: {max_concurrent: 1000}":                                       false,
		"cloud: {key: 'ai-x'}":                                                false,
	} {
		path := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(path, []byte("server_bin: /bin/true\n"+in+"\n"), 0o600)
		cfg, err := LoadConfig(path)
		if (err == nil) != ok {
			t.Errorf("%q: %v", in, err)
		}
		if err == nil && in == "" && (!cfg.Cloud.On() || cfg.Cloud.URL() != "https://api.tokenetic.ai" || cfg.Cloud.Concurrent() != 4) {
			t.Errorf("defaults: %+v", cfg.Cloud)
		}
	}
	if u := (CloudConf{BaseURL: "https://openrouter.ai/api/v1/"}).URL(); u != "https://openrouter.ai/api" {
		t.Errorf("URL: %s", u)
	}
}
