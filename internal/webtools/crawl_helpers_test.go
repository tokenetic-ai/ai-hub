package webtools

import (
	"context"
	"net/netip"
	"os"
	"strings"
	"testing"
	"time"
)

// needChrome skips a test that needs a real browser when there is none, and
// fails it instead when AIHUB_REQUIRE_CHROME=1 (CI), so a browser test is
// never skipped silently where it should run.
func needChrome(t *testing.T) string {
	t.Helper()
	bin := findChrome(os.Getenv("AIHUB_CHROME"))
	if bin == "" {
		if os.Getenv("AIHUB_REQUIRE_CHROME") == "1" {
			t.Fatal("AIHUB_REQUIRE_CHROME=1 but no Chrome or Chromium was found")
		}
		t.Skip("no Chrome or Chromium on this machine")
	}
	return bin
}

// skipIfNoChrome is needChrome.
func skipIfNoChrome(t *testing.T) { t.Helper(); needChrome(t) }

// testCrawlCfg is the crawler's default configuration, for its tests.
func testCrawlCfg() crawlCfg {
	return crawlCfg{
		BrowserPoolSize:    4,
		DefaultTimeout:     30 * time.Second,
		MaxTimeout:         120 * time.Second,
		ScrollToBottom:     true,
		ChromeVersion:      "147.0.0.0",
		RemoveOverlays:     true,
		RotateFingerprint:  true,
		Stealth:            true,
		HostRPS:            1,
		HostBurst:          2,
		HostInflightMax:    2,
		RewritesEnabled:    true,
		CacheTTL:           time.Hour,
		SoftRetry:          true,
		MaxSessions:        3,
		StableWaitMax:      4 * time.Second,
		ScrollBudget:       2 * time.Second,
		SiteAPIs:           true,
		MaxHTMLBytes:       5 << 20,
		MaxExtractBytes:    2 << 20,
		MaxContentBytes:    2 << 20,
		YouTubeTranscripts: true,
	}
}

// loopbackPublicGuard is a fetch guard for tests whose "internet" is
// httptest servers on 127.0.0.1: loopback counts as public, everything
// else is judged as usual.
func loopbackPublicGuard() *fetchGuard {
	g := newFetchGuard(nil)
	g.TestPublic = func(ap netip.AddrPort) bool { return ap.Addr().IsLoopback() }
	real := g.lookup
	g.lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		// The tests' made-up names (page.test) are this machine.
		if strings.HasSuffix(strings.TrimSuffix(host, "."), ".test") {
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		}
		return real(ctx, host)
	}
	return g
}

// newTestBrowserPool is a pool behind a guarded proxy whose guard lets the
// test's local servers through: every request still goes through the proxy.
func newTestBrowserPool(t *testing.T, cfg crawlCfg) *BrowserPool {
	t.Helper()
	bin := needChrome(t)
	if cfg.ChromePath == "" {
		cfg.ChromePath = bin
	}
	if cfg.BrowserPoolSize == 0 {
		cfg.BrowserPoolSize = 1
	}
	if cfg.ProfileDir == "" {
		cfg.ProfileDir = t.TempDir()
	}
	cfg.ChromeSandbox = os.Getenv("AIHUB_CHROME_NO_SANDBOX") != "1"
	p, err := newBrowserProxy(loopbackPublicGuard(), cfg.ProxyURL)
	if err != nil {
		t.Fatal(err)
	}
	pool := NewBrowserPool(cfg, p, newFetchPacer(0, 8))
	t.Cleanup(func() { pool.Close(); p.Close() })
	return pool
}

// newTestCrawlServer is the API on pool with a guard that lets the test's
// local servers through.
func newTestCrawlServer(pool Renderer, cfg crawlCfg) *CrawlServer {
	s := newCrawlServer(pool, cfg, nil)
	s.guard = loopbackPublicGuard()
	return s
}

func TestChromeCommandLine(t *testing.T) {
	cfg := crawlCfg{ChromeSandbox: true}
	args := strings.Join(chromeArgs(cfg, "127.0.0.1:5555", "/p"), " ")
	for _, want := range []string{"--headless=new", "--proxy-server=http://127.0.0.1:5555", "--proxy-bypass-list=<-loopback>",
		"--remote-debugging-pipe", "--user-data-dir=/p", "--disable-quic", "--disable-gpu",
		"--webrtc-ip-handling-policy=disable_non_proxied_udp", "--enable-automation"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %s in %s", want, args)
		}
	}
	for _, not := range []string{"--no-sandbox", "AutomationControlled", "--ignore-certificate-errors", "--user-agent=", "--remote-debugging-port"} {
		if strings.Contains(args, not) {
			t.Errorf("%s by default: %s", not, args)
		}
	}
	cfg = crawlCfg{Stealth: true, IgnoreTLSErrors: true, HideCanvas: true, UserAgent: "UA/1", ChromeSandbox: false}
	args = strings.Join(chromeArgs(cfg, "127.0.0.1:1", "/p"), " ")
	for _, want := range []string{"--disable-blink-features=AutomationControlled", "--no-sandbox", "--ignore-certificate-errors",
		"--fingerprinting-canvas-image-data-noise", "--user-agent=UA/1", "--proxy-server=http://127.0.0.1:1"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %s in %s", want, args)
		}
	}
	if strings.Contains(args, "--enable-automation") {
		t.Error("the regular browser says it's automated")
	}
}

// TestChromeGetsNoSecrets: Chrome gets only the environment it needs, none
// of AI Hub's (its secrets may be there).
func TestChromeGetsNoSecrets(t *testing.T) {
	t.Setenv("AIHUB_TEST_SECRET", "do-not-pass")
	t.Setenv("OPENAI_API_KEY", "sk-do-not-pass")
	env := strings.Join(chromeEnv(), "\n")
	if strings.Contains(env, "do-not-pass") {
		t.Fatalf("Chrome's environment holds a secret:\n%s", env)
	}
	if home, _ := os.UserHomeDir(); home != "" && !strings.Contains(env, "HOME=") {
		t.Fatal("Chrome gets no HOME")
	}
}
