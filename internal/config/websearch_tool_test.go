package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestWebToolsConfigCheck(t *testing.T) {
	yes := true
	for _, ok := range []WebToolsConf{
		{},
		{Search: WebSearchConf{URL: "http://127.0.0.1:8888"}},
		{MaxRounds: 25, Search: WebSearchConf{Enabled: true, URL: "https://search.home.lan/", SafeSearch: "strict", Approve: "ask", Users: &yes}},
	} {
		if err := ok.Check(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	for name, bad := range map[string]WebToolsConf{
		"rounds":     {MaxRounds: 26},
		"neg rounds": {MaxRounds: -1},
		"no url":     {Search: WebSearchConf{Enabled: true}},
		"not http":   {Search: WebSearchConf{Enabled: true, URL: "ftp://x"}},
		"user":       {Search: WebSearchConf{Enabled: true, URL: "http://u:p@x"}},
		"query":      {Search: WebSearchConf{Enabled: true, URL: "http://x/?q=1"}},
		"safe":       {Search: WebSearchConf{SafeSearch: "high"}},
		"approve":    {Search: WebSearchConf{Approve: "never"}},
	} {
		if err := bad.Check(); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	if c := (WebSearchConf{}); c.SafeLevel() != 1 || !c.UsersMay() {
		t.Errorf("defaults: %d %v", c.SafeLevel(), c.UsersMay())
	}
	if (WebSearchConf{SafeSearch: "off"}).SafeLevel() != 0 || (WebSearchConf{SafeSearch: "strict"}).SafeLevel() != 2 {
		t.Error("safe levels")
	}
}

func TestWebToolsConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	in := "server_bin: /bin/true\nweb_tools:\n  max_rounds: 4\n  search:\n    enabled: true\n    url: http://127.0.0.1:8888\n    safe_search: strict\n    approve: ask\n    users: false\n"
	if err := os.WriteFile(path, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	w := cfg.WebTools
	if w.MaxRounds != 4 || !w.Search.Enabled || w.Search.URL != "http://127.0.0.1:8888" || w.Search.SafeSearch != "strict" ||
		w.Search.Approve != ApproveAsk || w.Search.Users == nil || *w.Search.Users {
		t.Fatalf("loaded %+v", w)
	}
	cfg.Mu.Lock()
	if err := cfg.saveLocked(); err != nil {
		t.Fatal(err)
	}
	cfg.Mu.Unlock()
	again, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(again.WebTools, w) {
		t.Errorf("after a save: %+v, want %+v", again.WebTools, w)
	}
	if err := os.WriteFile(path, []byte("server_bin: /bin/true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, _ = LoadConfig(path)
	cfg.Mu.Lock()
	cfg.saveLocked()
	cfg.Mu.Unlock()
	if b, _ := os.ReadFile(path); strings.Contains(string(b), "web_tools") {
		t.Errorf("a config without web tools gained the section:\n%s", b)
	}
	// The scraped engines are gone: their keys don't load any more.
	if err := os.WriteFile(path, []byte("server_bin: /bin/true\nweb_tools:\n  search:\n    engines: [bing]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(path); err == nil || !strings.Contains(err.Error(), "asks SearXNG now") {
		t.Errorf("an old engines list loaded: %v", err)
	}
}
