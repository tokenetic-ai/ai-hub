package webtools

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// asCaller posts body as the API key caller (its KeyID).
func asCaller(h http.Handler, caller, method, path string, body any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	req = req.WithContext(WithCaller(req.Context(), caller))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// TestCrawlSessionsBelongToTheirKey: AI Hub has a key per app, so one key can't drive or close another key's session by
// naming the same session_id.
func TestCrawlSessionsBelongToTheirKey(t *testing.T) {
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}, closeSessionOK: true, poolSize: 2, alive: 2}
	srv := newTestServer(fr)
	srv.cfg.SessionsDisabled = false
	h := srv.Handler()
	asCaller(h, "aaaa1111", http.MethodPost, "/scrape", map[string]string{"url": "https://example.com/", "session_id": "s1"})
	a := fr.lastRenderOpts.SessionID
	asCaller(h, "bbbb2222", http.MethodPost, "/scrape", map[string]string{"url": "https://example.com/", "session_id": "s1"})
	b := fr.lastRenderOpts.SessionID
	if a == b || !strings.Contains(a, "aaaa1111") || !strings.Contains(b, "bbbb2222") {
		t.Fatalf("two keys share a session: %q %q", a, b)
	}
	// A key can't reach another's by spelling its prefix.
	asCaller(h, "bbbb2222", http.MethodPost, "/scrape", map[string]string{"url": "https://example.com/", "session_id": a})
	if fr.lastRenderOpts.SessionID == a {
		t.Fatal("a key reached another key's session by its full name")
	}
	asCaller(h, "bbbb2222", http.MethodDelete, "/session/s1", nil)
	if fr.lastClosedSession != b {
		t.Fatalf("closed %q, want the caller's own %q", fr.lastClosedSession, b)
	}
	// Without keys everyone is one caller: the name is kept.
	asCaller(h, "", http.MethodPost, "/scrape", map[string]string{"url": "https://example.com/", "session_id": "s1"})
	if fr.lastRenderOpts.SessionID != "s1" {
		t.Fatalf("without keys: %q", fr.lastRenderOpts.SessionID)
	}
}

// TestCrawlCacheIsPerKeyAndPlain: a cached page is the caller's own, and a
// render shaped by the caller's headers or scripts isn't cached at all.
func TestCrawlCacheIsPerKeyAndPlain(t *testing.T) {
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<article><h1>T</h1><p>" + strings.Repeat("words ", 50) + "</p></article>", StatusCode: 200}, poolSize: 1, alive: 1}
	srv := newTestServer(fr)
	srv.cfg.CallerJSDisabled = false
	h := srv.Handler()
	if rec := asCaller(h, "aaaa1111", http.MethodPost, "/scrape", map[string]string{"url": "https://example.com/p"}); rec.Header().Get("X-Crawl-Cache") != "miss" {
		t.Fatalf("first: %q", rec.Header().Get("X-Crawl-Cache"))
	}
	if rec := asCaller(h, "aaaa1111", http.MethodPost, "/scrape", map[string]string{"url": "https://example.com/p"}); rec.Header().Get("X-Crawl-Cache") != "hit" {
		t.Fatalf("the same key again: %q", rec.Header().Get("X-Crawl-Cache"))
	}
	if rec := asCaller(h, "bbbb2222", http.MethodPost, "/scrape", map[string]string{"url": "https://example.com/p"}); rec.Header().Get("X-Crawl-Cache") == "hit" {
		t.Fatal("another key got the first key's cached page")
	}
	for name, body := range map[string]map[string]any{
		"headers": {"url": "https://example.com/h", "headers": map[string]string{"X-Token": "secret"}},
		"script":  {"url": "https://example.com/s", "js_code": "document.body.innerHTML='mine'"},
		"js wait": {"url": "https://example.com/w", "wait": "js:() => true"},
	} {
		for i := 0; i < 2; i++ {
			if rec := asCaller(h, "aaaa1111", http.MethodPost, "/scrape", body); rec.Header().Get("X-Crawl-Cache") != "" {
				t.Errorf("%s: cached (%q)", name, rec.Header().Get("X-Crawl-Cache"))
			}
		}
	}
}
