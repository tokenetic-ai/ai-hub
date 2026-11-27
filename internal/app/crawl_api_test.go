package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func crawlDo(ws *WebServer, method, path, key, body string) *httptest.ResponseRecorder {
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	ws.ServeHTTP(rr, req)
	return rr
}

// TestCrawlerIsOffByDefault: nothing of the crawler runs or answers until
// the admin turns it on.
func TestCrawlerIsOffByDefault(t *testing.T) {
	ws, _ := newTestServer(t)
	if ws.crawl != nil {
		t.Fatal("a crawl engine with page reading and the crawler off")
	}
	if rr := crawlDo(ws, http.MethodGet, "/v1/crawl/openapi.yaml", "", ""); rr.Code != http.StatusNotFound {
		t.Fatalf("/v1/crawl with the API off: %d", rr.Code)
	}
	if rr := crawlDo(ws, http.MethodPost, "/v1/crawl/scrape", "", `{"url":"https://example.com/"}`); rr.Code != http.StatusNotFound {
		t.Fatalf("scrape with the API off: %d", rr.Code)
	}
}

// TestCrawlAPIIsBehindTheKeys: the API answers its requests under
// /v1/crawl with /v1's key check, and refuses private targets.
func TestCrawlAPIIsBehindTheKeys(t *testing.T) {
	ws, _ := newTestServerWith(t, func(c *config.Config) {
		c.Crawler = config.CrawlerConf{
			Browser: config.CrawlBrowserConf{Enabled: true, ChromePath: "/nonexistent/chrome"},
			API:     config.CrawlAPIConf{Enabled: true},
		}
	})
	t.Cleanup(ws.crawl.Close)
	if ws.webFetch != nil {
		t.Fatal("fetch_url is on with only the API turned on")
	}
	const key = "sk-crawl-test-key-0123456789"
	setAPIKeys(t, ws, config.APIKey{Key: key})

	if rr := crawlDo(ws, http.MethodGet, "/v1/crawl/openapi.yaml", "", ""); rr.Code != http.StatusUnauthorized {
		t.Fatalf("without a key: %d %s", rr.Code, rr.Body)
	}
	rr := crawlDo(ws, http.MethodGet, "/v1/crawl/openapi.yaml", key, "")
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), "/v1/crawl") {
		t.Fatalf("the description: %d %.200s", rr.Code, rr.Body)
	}
	for _, target := range []string{"http://127.0.0.1:8080/", "http://192.168.1.1/", "http://localhost/", "file:///etc/passwd"} {
		rr := crawlDo(ws, http.MethodPost, "/v1/crawl/scrape", key, `{"url":"`+target+`"}`)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", target, rr.Code, rr.Body)
		}
	}
	// Caller JavaScript and sessions are off unless their settings are on.
	if rr := crawlDo(ws, http.MethodPost, "/v1/crawl/scrape", key, `{"url":"https://example.com/","js_code":"1"}`); rr.Code != http.StatusBadRequest {
		t.Errorf("js_code with allow_js off: %d", rr.Code)
	}
	if rr := crawlDo(ws, http.MethodPost, "/v1/crawl/scrape", key, `{"url":"https://example.com/","session_id":"s1"}`); rr.Code != http.StatusBadRequest {
		t.Errorf("a session with sessions off: %d", rr.Code)
	}
	// No Chrome: 503 crawler_unavailable, and health says so.
	rr = crawlDo(ws, http.MethodPost, "/v1/crawl/scrape", key, `{"url":"https://example.com/"}`)
	var e map[string]any
	json.Unmarshal(rr.Body.Bytes(), &e)
	if rr.Code != http.StatusServiceUnavailable || e["error"] != "crawler_unavailable" {
		t.Errorf("no Chrome: %d %s", rr.Code, rr.Body)
	}
	if rr := crawlDo(ws, http.MethodGet, "/v1/crawl/health", key, ""); rr.Code != http.StatusServiceUnavailable || !strings.Contains(rr.Body.String(), "degraded") {
		t.Errorf("health without Chrome: %d %s", rr.Code, rr.Body)
	}
	st := ws.crawl.CrawlStatus()
	if st == nil || !st.Browser || st.LastError == "" {
		t.Errorf("status: %+v", st)
	}
}

// TestChromeDownloadNeedsTheAdminsPassword: the download is the admin's,
// asks for the password, and points the browser at what it fetched.
func TestChromeDownloadNeedsTheAdminsPassword(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.ManagerPort = 8092 // the rig's config has none; saving validates it
	rig.ws.Cfg.Mu.Unlock()
	calls := 0
	old := chromeDownload
	chromeDownload = func(context.Context) (string, string, error) {
		calls++
		return "/bin/sh", "158.0.0.0", nil
	}
	t.Cleanup(func() { chromeDownload = old })

	if code, _ := bob.do(http.MethodPost, "/api/crawler/chrome", map[string]string{"password": "bob-password"}); code != http.StatusForbidden {
		t.Fatalf("a user: %d", code)
	}
	if code, _ := admin.do(http.MethodPost, "/api/crawler/chrome", map[string]string{}); code != http.StatusPreconditionRequired {
		t.Fatalf("without the password: %d", code)
	}
	if code, _ := admin.do(http.MethodPost, "/api/crawler/chrome", map[string]string{"password": "wrong-password"}); code == http.StatusOK {
		t.Fatal("a wrong password downloaded")
	}
	if calls != 0 {
		t.Fatalf("downloaded %d times before the password", calls)
	}
	code, body := admin.do(http.MethodPost, "/api/crawler/chrome", map[string]string{"password": "root-password"})
	if code != http.StatusOK || calls != 1 {
		t.Fatalf("with the password: %d %s", code, body)
	}
	got := rig.ws.Cfg.Sections()["crawler"].(config.CrawlerConf)
	if got.Browser.ChromePath != "/bin/sh" {
		t.Fatalf("chrome_path %q", got.Browser.ChromePath)
	}
}

// TestCrawlAPINeedsAKey: with no API keys /v1 is open to the network, but
// the crawl API (a browser others could drive) answers only with a key.
func TestCrawlAPINeedsAKey(t *testing.T) {
	ws, _ := newTestServerWith(t, func(c *config.Config) {
		c.Crawler = config.CrawlerConf{
			Browser: config.CrawlBrowserConf{Enabled: true, ChromePath: "/nonexistent/chrome"},
			API:     config.CrawlAPIConf{Enabled: true},
		}
	})
	t.Cleanup(ws.crawl.Close)
	rr := crawlDo(ws, http.MethodPost, "/v1/crawl/scrape", "", `{"url":"https://example.com/"}`)
	if rr.Code != http.StatusForbidden || !strings.Contains(rr.Body.String(), "API key") {
		t.Fatalf("without keys: %d %s", rr.Code, rr.Body)
	}
}
