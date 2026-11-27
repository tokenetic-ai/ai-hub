package webtools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func limitsServer(fr *fakeRenderer, mutate func(*crawlCfg)) http.Handler {
	cfg := crawlCfg{DefaultTimeout: 30 * time.Second, MaxTimeout: 120 * time.Second}
	if mutate != nil {
		mutate(&cfg)
	}
	return newCrawlServer(fr, cfg, nil).Handler()
}

func TestRequestBodyIsCapped(t *testing.T) {
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
	h := limitsServer(fr, nil)
	big := map[string]any{"url": "https://example.com/", "selectors": map[string]string{"a": strings.Repeat("x", 70<<10)}}
	for _, path := range []string{"/scrape", "/screenshot"} {
		rec := postJSON(h, path, big)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Errorf("%s: a 70 KiB body got %d, want 413", path, rec.Code)
		}
	}
	if fr.lastRenderURL != "" || fr.lastScreenshotURL != "" {
		t.Fatal("an oversized request reached the browser")
	}
}

func TestCallerHeadersAreChecked(t *testing.T) {
	refused := []map[string]string{
		{"Host": "internal"},
		{"Cookie": "session=1"},
		{"Authorization": "Bearer x"},
		{"Proxy-Authorization": "Basic x"},
		{"Sec-Fetch-Site": "none"},
		{"X-Forwarded-For": "10.0.0.1"},
		{"Connection": "close"},
		{"X-Long": strings.Repeat("v", 3000)},
		{"X-Split": "a\r\nInjected: 1"},
	}
	many := map[string]string{}
	for i := 0; i < 21; i++ {
		many[fmt.Sprintf("X-H%d", i)] = "v"
	}
	refused = append(refused, many)
	for _, hdrs := range refused {
		for _, path := range []string{"/scrape", "/screenshot"} {
			fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}, screenshotData: []byte("png")}
			rec := postJSON(limitsServer(fr, nil), path, map[string]any{"url": "https://example.com/", "headers": hdrs})
			if rec.Code != http.StatusBadRequest {
				t.Errorf("%s with %d header(s) %v: got %d, want 400", path, len(hdrs), firstKey(hdrs), rec.Code)
			}
		}
	}

	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
	rec := postJSON(limitsServer(fr, nil), "/scrape", map[string]any{"url": "https://example.com/",
		"headers": map[string]string{"Referer": "https://www.example.org/", "Accept-Language": "de", "X-Custom": "1"}})
	if rec.Code != http.StatusOK || fr.lastRenderHeaders["X-Custom"] != "1" {
		t.Fatalf("ordinary headers refused: %d %v", rec.Code, fr.lastRenderHeaders)
	}
}

func firstKey(m map[string]string) string {
	for k := range m {
		return k
	}
	return ""
}

func TestCallerJavaScriptCanBeDisabled(t *testing.T) {
	disabled := func(c *crawlCfg) { c.CallerJSDisabled = true }
	bodies := []map[string]any{
		{"url": "https://example.com/", "js_code": "document.title = 'x'"},
		{"url": "https://example.com/", "js_code": []string{"a()"}},
		{"url": "https://example.com/", "wait": "js:() => true"},
		{"url": "https://example.com/", "wait": "() => true"},
		{"url": "https://example.com/", "wait": "function () { return true }"},
		{"js_only": true, "session_id": "s", "js_code": "1"},
	}
	for _, b := range bodies {
		fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
		rec := postJSON(limitsServer(fr, disabled), "/scrape", b)
		if rec.Code != http.StatusBadRequest || fr.lastRenderURL != "" {
			t.Errorf("%v: got %d (reached the browser: %v), want 400", b, rec.Code, fr.lastRenderURL != "")
		}
	}
	fr := &fakeRenderer{screenshotData: []byte("png")}
	if rec := postJSON(limitsServer(fr, disabled), "/screenshot", map[string]any{"url": "https://example.com/", "js_code": "1"}); rec.Code != http.StatusBadRequest {
		t.Errorf("screenshot with js_code: got %d, want 400", rec.Code)
	}

	for _, wait := range []string{"", "stable", "load", "networkidle", "css:#main", "selector:article"} {
		fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
		if rec := postJSON(limitsServer(fr, disabled), "/scrape", map[string]any{"url": "https://example.com/", "wait": wait}); rec.Code != http.StatusOK {
			t.Errorf("wait %q refused with caller JavaScript off: %d", wait, rec.Code)
		}
	}

	fr = &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
	if rec := postJSON(limitsServer(fr, nil), "/scrape", map[string]any{"url": "https://example.com/", "js_code": "1"}); rec.Code != http.StatusOK {
		t.Errorf("js_code refused with caller JavaScript on: %d", rec.Code)
	}
}

func TestTooManySelectorsRefused(t *testing.T) {
	sel := map[string]string{}
	for i := 0; i < 51; i++ {
		sel[fmt.Sprintf("s%d", i)] = "p"
	}
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>x</p>", StatusCode: 200}}
	if rec := postJSON(limitsServer(fr, nil), "/scrape", map[string]any{"url": "https://example.com/", "selectors": sel}); rec.Code != http.StatusBadRequest {
		t.Fatalf("51 selectors: got %d, want 400", rec.Code)
	}
}

func TestContentIsCapped(t *testing.T) {
	body := "<html><body><article>" + strings.Repeat("<p>Lithium recovery from spent cells. ü</p>", 4000) + "</article></body></html>"
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: body, StatusCode: 200}}
	h := limitsServer(fr, func(c *crawlCfg) { c.MaxContentBytes = 10_001 })
	for _, format := range []string{"markdown", "raw", "json"} {
		rec := postJSON(h, "/scrape", map[string]any{"url": "https://example.com/", "format": format})
		var resp ScrapeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("%s: %v", format, err)
		}
		if len(resp.Content) > 10_001 || len(resp.Content) < 9_000 {
			t.Errorf("%s: content %d bytes, want just under the 10,001 cap", format, len(resp.Content))
		}
		if strings.Contains(resp.Content, "\uFFFD") {
			t.Errorf("%s: cut inside a character", format)
		}
		if rec.Header().Get("X-Crawl-Truncated") != "true" {
			t.Errorf("%s: no X-Crawl-Truncated header", format)
		}
	}
}

func TestShortContentIsNotMarkedTruncated(t *testing.T) {
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<html><body><p>short</p></body></html>", StatusCode: 200}}
	rec := postJSON(limitsServer(fr, nil), "/scrape", map[string]any{"url": "https://example.com/"})
	if rec.Header().Get("X-Crawl-Truncated") != "" {
		t.Fatal("a short page is marked truncated")
	}
}

func TestTruncatedRenderIsMarked(t *testing.T) {
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<html><body><p>x</p></body></html>", StatusCode: 200, Truncated: true}}
	rec := postJSON(limitsServer(fr, nil), "/scrape", map[string]any{"url": "https://example.com/"})
	if rec.Header().Get("X-Crawl-Truncated") != "true" {
		t.Fatal("a page the browser cut is not marked truncated")
	}
}

func TestOversizedHTMLIsCutBeforeProcessing(t *testing.T) {
	body := "<html><body>" + strings.Repeat("<p>filler text</p>", 20000) + "<p id=tail>TAILMARKER</p></body></html>"
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: body, StatusCode: 200}}
	rec := postJSON(limitsServer(fr, func(c *crawlCfg) { c.MaxHTMLBytes = 50_000 }), "/scrape",
		map[string]any{"url": "https://example.com/", "format": "raw", "selectors": map[string]string{"tail": "#tail"}})
	var resp ScrapeResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if len(resp.Content) > 50_000 || strings.Contains(resp.Content, "TAILMARKER") {
		t.Fatalf("HTML beyond MAX_HTML_BYTES was processed (%d bytes)", len(resp.Content))
	}
	if resp.Extracted["tail"] != nil {
		t.Fatal("selectors ran on HTML beyond MAX_HTML_BYTES")
	}
}

func TestGoneCallerGetsNoProcessing(t *testing.T) {
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<html><body><p>x</p></body></html>", StatusCode: 200}}
	srv := newCrawlServer(fr, crawlCfg{DefaultTimeout: 30 * time.Second, MaxTimeout: 120 * time.Second}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	rec := httptest.NewRecorder()
	srv.respondScrape(ctx, rec, &ScrapeRequest{URL: "https://example.com/", Format: "markdown"}, fr.renderResult)
	if rec.Body.Len() != 0 {
		t.Fatalf("wrote %d bytes for a caller that went away", rec.Body.Len())
	}
}
