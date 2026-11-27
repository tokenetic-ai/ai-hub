package webtools

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestScrapeRefusesNonPublicAddresses(t *testing.T) {
	blocked := []string{
		"http://127.0.0.1:8080/",
		"http://127.1/",
		"http://2130706433/",
		"http://0x7f000001/",
		"http://0x7f.1/",
		"http://0177.0.0.1/",
		"http://[::1]/",
		"http://[::ffff:127.0.0.1]/",
		"http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/",
		"http://192.168.1.1/",
		"http://172.16.0.1/",
		"http://100.64.0.1/",
		"http://0.0.0.0/",
		"http://[fd00::1]/",
		"http://[fe80::1]/",
		"http://localhost/",
		"http://LOCALHOST./",
		"http://dashboard.localhost/",
	}
	for _, u := range blocked {
		fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
		rec := postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": u})
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", u, rec.Code)
		}
		if fr.lastRenderURL != "" {
			t.Errorf("%s reached the browser", u)
		}
	}
	for _, u := range []string{"https://example.com/", "http://93.184.215.14/", "https://[2606:4700::1111]/"} {
		fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
		rec := postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": u})
		if rec.Code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", u, rec.Code)
		}
	}
}

func TestScreenshotRefusesNonPublicAddresses(t *testing.T) {
	fr := &fakeRenderer{screenshotData: []byte("png")}
	rec := postJSON(newTestServer(fr).Handler(), "/screenshot", map[string]string{"url": "http://169.254.169.254/"})
	if rec.Code != http.StatusBadRequest || fr.lastScreenshotURL != "" {
		t.Fatalf("status %d, reached the browser: %v", rec.Code, fr.lastScreenshotURL != "")
	}
}

func TestSessionsCanBeDisabled(t *testing.T) {
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
	srv := newTestServer(fr)
	srv.cfg.SessionsDisabled = true
	rec := postJSON(srv.Handler(), "/scrape", map[string]string{"url": "https://example.com/", "session_id": "a"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("session with sessions disabled: status %d, want 400", rec.Code)
	}
	if fr.lastRenderURL != "" {
		t.Fatal("the browser was used")
	}
}

func TestTooManySessionsIsRefused(t *testing.T) {
	fr := &fakeRenderer{renderErr: fmt.Errorf("render: %w", ErrTooManySessions)}
	rec := postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": "https://example.com/", "session_id": "z"})
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("status %d, want 429", rec.Code)
	}
}

func TestInternalFailureIsCrawlerUnavailable(t *testing.T) {
	fr := &fakeRenderer{renderErr: fmt.Errorf("stealth page: %w: use of closed network connection", ErrCrawler)}
	rec := postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": "https://example.com/"})
	body := decodeJSON(t, rec)
	if rec.Code != http.StatusServiceUnavailable || body["error"] != "crawler_unavailable" {
		t.Fatalf("status %d body %v, want 503 crawler_unavailable", rec.Code, body)
	}

	fr = &fakeRenderer{renderErr: errors.New("navigate: net::ERR_NAME_NOT_RESOLVED")}
	rec = postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": "https://example.com/"})
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("a target failure: status %d, want 502", rec.Code)
	}
}

func TestHealthReportsMissingBrowsers(t *testing.T) {
	fr := &fakeRenderer{poolSize: 3, alive: 2}
	rec := getPath(newTestServer(fr).Handler(), "/health")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("2 of 3 browsers: status %d, want 503", rec.Code)
	}
	fr.alive = 3
	if rec := getPath(newTestServer(fr).Handler(), "/health"); rec.Code != http.StatusOK {
		t.Fatalf("3 of 3 browsers: status %d, want 200", rec.Code)
	}
}

func TestRequestHeadersAreOnlyTheCallers(t *testing.T) {
	referer, rest := splitReferer(map[string]string{"Referer": "https://www.google.com/search?q=x", "X-Test": "1", " referer ": "dup"})
	if referer != "https://www.google.com/search?q=x" && referer != "dup" {
		t.Fatalf("referer %q", referer)
	}
	if len(rest) != 1 || rest["X-Test"] != "1" {
		t.Fatalf("headers sent on every request: %v, want only the caller's non-Referer headers", rest)
	}
	if _, rest := splitReferer(nil); len(rest) != 0 {
		t.Fatalf("no caller headers must mean no extra headers, got %v", rest)
	}
	if testCrawlCfg().GoogleReferer {
		t.Fatal("GOOGLE_REFERER must be off unless set")
	}
}

func TestGreasedBrandsMatchChrome(t *testing.T) {
	join := func(list []brandVersion) string {
		parts := make([]string, len(list))
		for i, b := range list {
			parts[i] = fmt.Sprintf("%q;v=%q", b.Brand, b.Version)
		}
		return strings.Join(parts, ", ")
	}
	cases := []struct {
		major int
		brand string
		want  string
	}{
		{120, "Google Chrome", `"Not_A Brand";v="8", "Chromium";v="120", "Google Chrome";v="120"`},
		{131, "Google Chrome", `"Google Chrome";v="131", "Chromium";v="131", "Not_A Brand";v="24"`},
		{120, "", `"Not_A Brand";v="8", "Chromium";v="120"`},
		{131, "", `"Chromium";v="131", "Not_A Brand";v="24"`},
		{147, "", `"Chromium";v="147", "Not.A/Brand";v="8"`},
	}
	for _, c := range cases {
		if got := join(greasedBrands(c.major, c.brand, fmt.Sprint(c.major))); got != c.want {
			t.Errorf("major %d brand %q:\n got  %s\n want %s", c.major, c.brand, got, c.want)
		}
	}
}

func TestDefaultFingerprintIsTheRealBrowser(t *testing.T) {
	bp := &BrowserPool{cfg: crawlCfg{}}
	bp.setRealVersion("141.0.7390.54", "arm64")
	fp := bp.buildFingerprint("")
	if fp.UserAgent != "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36" {
		t.Fatalf("user agent %q", fp.UserAgent)
	}
	if fp.PlatformOS != "Linux" || fp.Platform != "Linux aarch64" || fp.Architecture != "arm" {
		t.Fatalf("platform %q %q %q", fp.PlatformOS, fp.Platform, fp.Architecture)
	}
	var major, full string
	for _, b := range fp.Brands {
		if b.Brand == "Chromium" {
			major = b.Version
		}
	}
	for _, b := range fp.FullBrands {
		if b.Brand == "Chromium" {
			full = b.Version
		}
	}
	if len(fp.Brands) != 2 || major != "141" || full != "141.0.7390.54" {
		t.Fatalf("brands %+v full %+v", fp.Brands, fp.FullBrands)
	}
	if strings.Contains(fp.AcceptLanguage, ";q=") {
		t.Fatalf("accept language %q: Chrome adds the q values itself", fp.AcceptLanguage)
	}
}

func TestRotatedFingerprintsCarryNoQValues(t *testing.T) {
	for i := 0; i < 50; i++ {
		fp := NewSessionFingerprint(fmt.Sprint("seed", i), "141.0.7390.54")
		if strings.Contains(fp.AcceptLanguage, ";q=") {
			t.Fatalf("accept language %q: Chrome adds the q values itself", fp.AcceptLanguage)
		}
	}
}
