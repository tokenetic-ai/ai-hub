package webtools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// newTestHTTPServer creates a local HTTP server with controlled test pages.
func newTestHTTPServer() *httptest.Server {
	mux := http.NewServeMux()

	mux.HandleFunc("/simple", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>Simple Page</title></head>
<body>
<article>
<h1>Simple Test Page</h1>
<p>This is a simple test page with enough content for extraction to work properly.</p>
<p>It contains multiple paragraphs to ensure the content extraction engine can identify it.</p>
<p>The third paragraph provides additional text density for reliable results.</p>
</article>
</body></html>`)
	})

	mux.HandleFunc("/lazy", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>Lazy Page</title></head>
<body>
<div id="content">Initial content</div>
<script>
setTimeout(() => {
	document.getElementById('content').innerHTML = '<p>Lazy loaded content appears here after a delay.</p>';
}, 100);
</script>
</body></html>`)
	})

	mux.HandleFunc("/overlay", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>Overlay Page</title></head>
<body>
<article><p>Main content behind overlay should be extracted properly from this page.</p></article>
<div class="cookie-banner" style="position:fixed;z-index:9999;width:100%;height:50%;">
  <p>We use cookies</p>
  <button class="close" aria-label="close">Accept</button>
</div>
</body></html>`)
	})

	mux.HandleFunc("/scroll", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>Scroll Page</title></head>
<body>
<div style="height:3000px">
<p>Top content is visible without scrolling.</p>
</div>
<div id="bottom"><p>Bottom content only visible after scroll.</p></div>
<script>
window.addEventListener('scroll', () => {
	if (window.scrollY > 1000) {
		document.getElementById('bottom').dataset.scrolled = 'true';
	}
});
</script>
</body></html>`)
	})

	mux.HandleFunc("/js-test", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>JS Test</title></head>
<body>
<div id="target">Original</div>
</body></html>`)
	})

	mux.HandleFunc("/css-wait", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>CSS Wait</title></head>
<body>
<script>
setTimeout(() => {
	const el = document.createElement('div');
	el.id = 'target';
	el.textContent = 'Appeared';
	document.body.appendChild(el);
}, 200);
</script>
</body></html>`)
	})

	mux.HandleFunc("/virtual", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<!DOCTYPE html>
<html><head><title>Virtual Scroll</title></head>
<body>
<div class="feed" style="height:300px;overflow:auto;">
  <div>Item 1</div>
  <div>Item 2</div>
  <div>Item 3</div>
</div>
</body></html>`)
	})

	return httptest.NewServer(mux)
}

func newIntegrationPool(t *testing.T) *BrowserPool {
	t.Helper()
	skipIfNoChrome(t)
	cfg := crawlCfg{
		BrowserPoolSize: 1,
		DefaultTimeout:  30 * time.Second,
		MaxTimeout:      60 * time.Second,
		ScrollToBottom:  true,
		RemoveOverlays:  true,
		ChromeVersion:   "144.0.0.0",
	}
	pool := newTestBrowserPool(t, cfg)
	t.Cleanup(func() { pool.Close() })
	return pool
}

// ---------------------------------------------------------------------------
// Render tests
// ---------------------------------------------------------------------------

func TestIntegration_RenderSimplePage(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/simple", PageOptions{
		Wait: "stable",
	}, 30*time.Second, nil)

	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	if result.StatusCode != 200 {
		t.Errorf("StatusCode = %d, want 200", result.StatusCode)
	}
	if result.Title != "Simple Page" {
		t.Errorf("Title = %q, want 'Simple Page'", result.Title)
	}
	if !strings.Contains(result.HTML, "Simple Test Page") {
		t.Error("HTML should contain 'Simple Test Page'")
	}
}

func TestIntegration_RenderWithScroll(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/scroll", PageOptions{
		Wait:   "stable",
		Scroll: true,
	}, 30*time.Second, nil)

	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	if !strings.Contains(result.HTML, "Bottom content") {
		t.Error("HTML should contain bottom content after scroll")
	}
}

func TestIntegration_RenderWithJSCode(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/js-test", PageOptions{
		Wait:   "stable",
		JSCode: []string{`document.getElementById('target').textContent = 'Modified'`},
	}, 30*time.Second, nil)

	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	if !strings.Contains(result.HTML, "Modified") {
		t.Error("HTML should contain 'Modified' after JS execution")
	}
}

func TestIntegration_RenderWithTextMode(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/simple", PageOptions{
		Wait:     "stable",
		TextMode: true,
	}, 30*time.Second, nil)

	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	if result.HTML == "" {
		t.Error("HTML should not be empty in text mode")
	}
}

func TestIntegration_RenderWithSession(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// First request creates session
	result1, err := pool.Render(ctx, ts.URL+"/simple", PageOptions{
		Wait:      "stable",
		SessionID: "test-session",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("First render failed: %v", err)
	}
	if result1.StatusCode != 200 {
		t.Errorf("First render StatusCode = %d", result1.StatusCode)
	}

	// Second request reuses session
	result2, err := pool.Render(ctx, ts.URL+"/js-test", PageOptions{
		Wait:      "stable",
		SessionID: "test-session",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Second render failed: %v", err)
	}
	if result2.HTML == "" {
		t.Error("Second render HTML is empty")
	}
}

func TestIntegration_RenderJSOnly(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create session first
	_, err := pool.Render(ctx, ts.URL+"/js-test", PageOptions{
		Wait:      "stable",
		SessionID: "js-only-sess",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Setup render failed: %v", err)
	}

	// JS-only request
	result, err := pool.Render(ctx, "", PageOptions{
		Wait:      "stable",
		SessionID: "js-only-sess",
		JSOnly:    true,
		JSCode:    []string{`document.getElementById('target').textContent = 'JSOnly'`},
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("JS-only render failed: %v", err)
	}
	if !strings.Contains(result.HTML, "JSOnly") {
		t.Error("JS-only render should contain 'JSOnly'")
	}
}

// ---------------------------------------------------------------------------
// Screenshot tests
// ---------------------------------------------------------------------------

func TestIntegration_Screenshot(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	data, err := pool.Screenshot(ctx, ts.URL+"/simple", false, PageOptions{
		Wait: "stable",
	}, 30*time.Second, nil)

	if err != nil {
		t.Fatalf("Screenshot failed: %v", err)
	}
	// PNG magic bytes
	if len(data) < 8 || data[0] != 0x89 || data[1] != 0x50 || data[2] != 0x4E || data[3] != 0x47 {
		t.Error("Screenshot data does not have PNG magic bytes")
	}
}

func TestIntegration_ScreenshotFullPage(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	data, err := pool.Screenshot(ctx, ts.URL+"/scroll", true, PageOptions{
		Wait:   "stable",
		Scroll: true,
	}, 30*time.Second, nil)

	if err != nil {
		t.Fatalf("Full-page screenshot failed: %v", err)
	}
	if len(data) < 8 {
		t.Error("Full-page screenshot data is too short")
	}
}

// ---------------------------------------------------------------------------
// Session tests
// ---------------------------------------------------------------------------

func TestIntegration_CloseSession(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create session
	_, err := pool.Render(ctx, ts.URL+"/simple", PageOptions{
		Wait:      "stable",
		SessionID: "close-test",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}

	// Close it
	if !pool.CloseSession("close-test") {
		t.Error("CloseSession should return true for existing session")
	}

	// Close again — should be gone
	if pool.CloseSession("close-test") {
		t.Error("CloseSession should return false for already-closed session")
	}
}

// ---------------------------------------------------------------------------
// Wait strategy tests
// ---------------------------------------------------------------------------

func TestIntegration_ApplyWait_Load(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/simple", PageOptions{
		Wait: "load",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render with load wait failed: %v", err)
	}
	if result.HTML == "" {
		t.Error("HTML is empty")
	}
}

func TestIntegration_ApplyWait_Stable(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/simple", PageOptions{
		Wait: "stable",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render with stable wait failed: %v", err)
	}
	if result.HTML == "" {
		t.Error("HTML is empty")
	}
}

func TestIntegration_ApplyWait_CSS(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/css-wait", PageOptions{
		Wait: "css:#target",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render with css wait failed: %v", err)
	}
	if !strings.Contains(result.HTML, "Appeared") {
		t.Error("HTML should contain 'Appeared' after css wait for #target")
	}
}

func TestIntegration_ApplyWait_JS(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/css-wait", PageOptions{
		Wait: "js:() => document.getElementById('target') !== null",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render with js wait failed: %v", err)
	}
	if !strings.Contains(result.HTML, "Appeared") {
		t.Error("HTML should contain 'Appeared' after js wait")
	}
}

func TestIntegration_ApplyWait_NetworkIdle(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/simple", PageOptions{
		Wait: "networkidle",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render with networkidle wait failed: %v", err)
	}
	if result.HTML == "" {
		t.Error("HTML is empty")
	}
}

// ---------------------------------------------------------------------------
// Overlay removal test
// ---------------------------------------------------------------------------

func TestIntegration_OverlayRemoval(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/overlay", PageOptions{
		Wait:           "stable",
		RemoveOverlays: true,
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	// The cookie-banner should be removed
	if strings.Contains(result.HTML, "cookie-banner") {
		t.Error("overlay removal should remove cookie-banner element")
	}
	if !strings.Contains(result.HTML, "Main content behind overlay") {
		t.Error("main content should remain after overlay removal")
	}
}

// ---------------------------------------------------------------------------
// Virtual scroll test
// ---------------------------------------------------------------------------

func TestIntegration_VirtualScroll(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	result, err := pool.Render(ctx, ts.URL+"/virtual", PageOptions{
		Wait: "stable",
		VirtualScroll: &VirtualScrollConfig{
			Container:       ".feed",
			ScrollCount:     3,
			WaitAfterScroll: 0.2,
		},
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}
	if !strings.Contains(result.HTML, "Item 1") {
		t.Error("HTML should contain captured items")
	}
}

// ---------------------------------------------------------------------------
// End-to-end HTTP handler tests
// ---------------------------------------------------------------------------

func TestIntegration_EndToEnd_Scrape(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	cfg := crawlCfg{
		DefaultTimeout: 30 * time.Second,
		MaxTimeout:     60 * time.Second,
		ScrollToBottom: true,
		RemoveOverlays: true,
	}
	srv := newTestCrawlServer(pool, cfg)
	handler := srv.Handler()

	body, _ := json.Marshal(map[string]interface{}{
		"url":    ts.URL + "/simple",
		"format": "json",
	})
	req := httptest.NewRequest(http.MethodPost, "/scrape", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}

	var resp ScrapeResponse
	if err := json.NewDecoder(rec.Body).Decode(&resp); err != nil {
		t.Fatalf("failed to decode response: %v", err)
	}
	if resp.StatusCode != 200 {
		t.Errorf("StatusCode = %d, want 200", resp.StatusCode)
	}
	if resp.Content == "" {
		t.Error("Content is empty")
	}
}

func TestIntegration_EndToEnd_Screenshot(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	cfg := crawlCfg{
		DefaultTimeout: 30 * time.Second,
		MaxTimeout:     60 * time.Second,
		ScrollToBottom: true,
		RemoveOverlays: true,
	}
	srv := newTestCrawlServer(pool, cfg)
	handler := srv.Handler()

	body, _ := json.Marshal(map[string]interface{}{
		"url": ts.URL + "/simple",
	})
	req := httptest.NewRequest(http.MethodPost, "/screenshot", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	ct := rec.Header().Get("Content-Type")
	if ct != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", ct)
	}
	data := rec.Body.Bytes()
	if len(data) < 8 || data[0] != 0x89 || data[1] != 0x50 {
		t.Error("Screenshot response does not have PNG magic bytes")
	}
}

// ---------------------------------------------------------------------------
// Session expiry / eviction tests
// ---------------------------------------------------------------------------

func TestIntegration_SessionExpiry(t *testing.T) {
	ts := newTestHTTPServer()
	defer ts.Close()
	pool := newIntegrationPool(t)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	// Create a real session via render
	_, err := pool.Render(ctx, ts.URL+"/simple", PageOptions{
		Wait:      "stable",
		SessionID: "expiry-test",
	}, 30*time.Second, nil)
	if err != nil {
		t.Fatalf("Render failed: %v", err)
	}

	// Backdate it to make it expired
	pool.mu.Lock()
	if sess, ok := pool.sessions["expiry-test"]; ok {
		sess.lastUsed = time.Now().Add(-31 * time.Minute)
	}
	pool.mu.Unlock()

	pool.cleanExpiredSessions()

	pool.mu.Lock()
	_, exists := pool.sessions["expiry-test"]
	pool.mu.Unlock()

	if exists {
		t.Error("cleanExpiredSessions should have removed the expired session")
	}
}
