package config

import (
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// TestCrawlerIsOffByDefault: an empty crawler section turns nothing on and
// keeps today's behaviour (the Reddit rewrite, one request a second per
// host), with tested values for the browser's page handling.
func TestCrawlerIsOffByDefault(t *testing.T) {
	var c CrawlerConf
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	b := c.Browser
	if b.Enabled || c.Sites.Enabled || c.Sites.YouTube || c.API.Enabled || c.API.AllowJS || c.API.Sessions ||
		b.RegularBrowser || b.GoogleReferer || b.SoftRetry || b.HideCanvas || b.IgnoreTLSErrors || b.NoSandbox ||
		b.TextMode || c.DNSOverHTTPS || c.ProxyURL != "" {
		t.Fatalf("something is on by default: %+v", c)
	}
	if b.ModeOrDefault() != CrawlModeAuto || b.PoolSizeOrDefault() != 1 || b.IdleStopOrDefault() != 5*time.Minute ||
		b.TimeoutOrDefault() != 30*time.Second || b.StableWaitMaxOrDefault() != 4*time.Second || b.ScrollBudgetOrDefault() != 2*time.Second ||
		!b.ScrollOn() || !b.RemoveOverlaysOn() || !b.BlockTrackersOn() || b.MaxHTMLBytesOrDefault() != 5<<20 ||
		b.ChromeVersionOrDefault() != DefaultChromeVersion {
		t.Fatalf("browser defaults: %+v", b)
	}
	if c.HostRPSOrDefault() != 1 || c.HostBurstOrDefault() != 1 || c.HostInflightOrDefault() != 2 ||
		c.CacheTTLOrDefault() != 30*time.Minute || !c.URLRewritesOn() || c.MaxExtractBytesOrDefault() != 2<<20 ||
		c.MaxContentBytesOrDefault() != 2<<20 {
		t.Fatalf("shared defaults: %+v", c)
	}
	a := c.API
	if a.DefaultTimeoutOrDefault() != 30*time.Second || a.MaxTimeoutOrDefault() != 120*time.Second || a.MaxSessionsFor(1) != 1 || a.MaxSessionsFor(4) != 3 ||
		(CrawlAPIConf{MaxSessions: 8}).MaxSessionsFor(2) != 1 || (CrawlAPIConf{MaxSessions: 2}).MaxSessionsFor(4) != 2 {
		t.Fatalf("api defaults: %+v", a)
	}
}

func TestCrawlerParsesAndChecks(t *testing.T) {
	src := `
browser:
  enabled: true
  mode: always
  pool_size: 2
  idle_stop: 10m
  timeout: 45s
  scroll: false
  max_html_bytes: 8MB
  user_agent: "Mozilla/5.0 test"
sites:
  enabled: true
  contact_email: admin@example.com
api:
  enabled: true
  max_timeout: 90s
host_rps: 0.5
host_burst: 3
cache_ttl: 1h
url_rewrites: false
proxy_url: http://proxy.lan:3128
`
	var c CrawlerConf
	if err := yaml.Unmarshal([]byte(src), &c); err != nil {
		t.Fatal(err)
	}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	if c.Browser.ModeOrDefault() != CrawlModeAlways || c.Browser.PoolSizeOrDefault() != 2 || c.Browser.ScrollOn() ||
		c.Browser.MaxHTMLBytesOrDefault() != 8<<20 || c.HostRPSOrDefault() != 0.5 || c.HostBurstOrDefault() != 3 ||
		c.URLRewritesOn() || c.CacheTTLOrDefault() != time.Hour || c.API.MaxTimeoutOrDefault() != 90*time.Second {
		t.Fatalf("parsed: %+v", c)
	}

	for name, bad := range map[string]CrawlerConf{
		"mode":          {Browser: CrawlBrowserConf{Mode: "sometimes"}},
		"pool":          {Browser: CrawlBrowserConf{PoolSize: 9}},
		"idle":          {Browser: CrawlBrowserConf{IdleStop: Duration{time.Second}}},
		"timeout":       {Browser: CrawlBrowserConf{Timeout: Duration{time.Hour}}},
		"version":       {Browser: CrawlBrowserConf{ChromeVersion: "new"}},
		"ua":            {Browser: CrawlBrowserConf{UserAgent: "line\nbreak"}},
		"html":          {Browser: CrawlBrowserConf{MaxHTMLBytes: 10}},
		"email":         {Sites: CrawlSitesConf{ContactEmail: "not an address"}},
		"rps":           {HostRPS: -1},
		"burst":         {HostBurst: 1000},
		"proxy":         {ProxyURL: "ftp://x"},
		"proxy creds":   {ProxyURL: "http://user:pw@proxy.lan:3128"},
		"api timeouts":  {API: CrawlAPIConf{DefaultTimeout: Duration{2 * time.Minute}, MaxTimeout: Duration{time.Minute}}},
		"sessions":      {API: CrawlAPIConf{MaxSessions: 99}},
		"youtube alone": {Sites: CrawlSitesConf{YouTube: true}},
		"api alone":     {API: CrawlAPIConf{Enabled: true}},
	} {
		if err := bad.Check(); err == nil {
			t.Errorf("%s: accepted %+v", name, bad)
		} else if !strings.HasPrefix(err.Error(), "crawler.") {
			t.Errorf("%s: %v (should name the setting)", name, err)
		}
	}
}

// TestCrawlerRiskyChangesNeedThePassword: what runs a program, deceives
// sites, weakens checks, sends pages elsewhere or opens an API asks again.
func TestCrawlerRiskyChangesNeedThePassword(t *testing.T) {
	base := CrawlerConf{}
	risky := map[string]func(c *CrawlerConf){
		"browser on":   func(c *CrawlerConf) { c.Browser.Enabled = true },
		"chrome path":  func(c *CrawlerConf) { c.Browser.ChromePath = "/usr/bin/chromium" },
		"regular":      func(c *CrawlerConf) { c.Browser.RegularBrowser = true },
		"tls":          func(c *CrawlerConf) { c.Browser.IgnoreTLSErrors = true },
		"sandbox":      func(c *CrawlerConf) { c.Browser.NoSandbox = true },
		"sites":        func(c *CrawlerConf) { c.Sites.Enabled = true },
		"youtube":      func(c *CrawlerConf) { c.Sites.YouTube = true },
		"api":          func(c *CrawlerConf) { c.API.Enabled = true },
		"api js":       func(c *CrawlerConf) { c.API.AllowJS = true },
		"api sessions": func(c *CrawlerConf) { c.API.Sessions = true },
		"proxy":        func(c *CrawlerConf) { c.ProxyURL = "http://proxy.lan:3128" },
		"doh":          func(c *CrawlerConf) { c.DNSOverHTTPS = true },
		"referer":      func(c *CrawlerConf) { c.Browser.GoogleReferer = true },
		"user agent":   func(c *CrawlerConf) { c.Browser.UserAgent = "Googlebot" },
	}
	for name, change := range risky {
		c := base
		change(&c)
		if why := crawlerChange(base, c); why == "" {
			t.Errorf("%s: no password asked", name)
		}
	}
	for name, change := range map[string]func(c *CrawlerConf){
		"pool":    func(c *CrawlerConf) { c.Browser.PoolSize = 2 },
		"scroll":  func(c *CrawlerConf) { f := false; c.Browser.Scroll = &f },
		"text":    func(c *CrawlerConf) { c.Browser.TextMode = true },
		"cache":   func(c *CrawlerConf) { c.CacheTTL = Duration{time.Hour} },
		"rate":    func(c *CrawlerConf) { c.HostRPS = 2 },
		"off":     func(c *CrawlerConf) {},
		"email":   func(c *CrawlerConf) { c.Sites.ContactEmail = "a@b.example" },
		"timeout": func(c *CrawlerConf) { c.API.MaxTimeout = Duration{time.Minute} },
	} {
		c := base
		change(&c)
		if why := crawlerChange(base, c); why != "" {
			t.Errorf("%s: asked for the password (%s)", name, why)
		}
	}
	// Turning things off never asks.
	on := CrawlerConf{Browser: CrawlBrowserConf{Enabled: true, RegularBrowser: true}, API: CrawlAPIConf{Enabled: true}}
	if why := crawlerChange(on, CrawlerConf{}); why != "" {
		t.Errorf("turning off asked: %s", why)
	}
}

func TestCrawlerSectionIsRegistered(t *testing.T) {
	cfg := newSectionsConfig(t)
	if _, ok := cfg.Sections()["crawler"]; !ok {
		t.Fatal("no crawler section")
	}
	reason, err := cfg.SetSection("crawler", []byte(`{"browser":{"enabled":true}}`), false)
	if err != ErrConfirmNeeded || reason == "" {
		t.Fatalf("turning the browser on: %q %v", reason, err)
	}
	if _, err := cfg.SetSection("crawler", []byte(`{"browser":{"enabled":true,"pool_size":2}}`), true); err != nil {
		t.Fatal(err)
	}
	if got := cfg.Sections()["crawler"].(CrawlerConf); !got.Browser.Enabled || got.Browser.PoolSize != 2 {
		t.Fatalf("saved: %+v", got)
	}
	if _, err := cfg.SetSection("crawler", []byte(`{"browser":{"enabled":true,"chrome_path":"/nonexistent/chrome"}}`), true); err == nil {
		t.Fatal("a Chrome path that isn't a program was accepted")
	}
}
