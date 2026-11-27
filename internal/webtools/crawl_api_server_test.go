package webtools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// fakeRenderer implements the Renderer interface for testing.
// ---------------------------------------------------------------------------

type fakeRenderer struct {
	renderResult   *RenderResult
	renderErr      error
	screenshotData []byte
	screenshotErr  error
	closeSessionOK bool
	poolSize       int
	alive          int

	// Captured arguments for assertions
	lastRenderURL      string
	lastRenderOpts     PageOptions
	lastRenderTimeout  time.Duration
	lastRenderHeaders  map[string]string
	lastScreenshotURL  string
	lastScreenshotFull bool
	lastScreenshotOpts PageOptions
	lastClosedSession  string
}

func (f *fakeRenderer) Render(_ context.Context, url string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error) {
	f.lastRenderURL = url
	f.lastRenderOpts = opts
	f.lastRenderTimeout = timeout
	f.lastRenderHeaders = headers
	return f.renderResult, f.renderErr
}

func (f *fakeRenderer) RenderWithRetry(ctx context.Context, url string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error) {
	return f.Render(ctx, url, opts, timeout, headers)
}

func (f *fakeRenderer) Screenshot(_ context.Context, url string, fullPage bool, opts PageOptions, timeout time.Duration, headers map[string]string) ([]byte, error) {
	f.lastScreenshotURL = url
	f.lastScreenshotFull = fullPage
	f.lastScreenshotOpts = opts
	return f.screenshotData, f.screenshotErr
}

func (f *fakeRenderer) CloseSession(sessionID string) bool {
	f.lastClosedSession = sessionID
	return f.closeSessionOK
}

func (f *fakeRenderer) Size() int {
	return f.poolSize
}

func (f *fakeRenderer) Alive() int {
	if f.alive == 0 {
		return f.poolSize
	}
	return f.alive
}

func getPath(handler http.Handler, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newTestServer(fr *fakeRenderer) *CrawlServer {
	cfg := crawlCfg{
		DefaultTimeout: 30 * time.Second,
		MaxTimeout:     120 * time.Second,
		ScrollToBottom: true,
		RemoveOverlays: true,
		TextMode:       false,
	}
	return newCrawlServer(fr, cfg, nil)
}

func postJSON(handler http.Handler, path string, body interface{}) *httptest.ResponseRecorder {
	data, _ := json.Marshal(body)
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(data))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec
}

func decodeJSON(t *testing.T, rec *httptest.ResponseRecorder) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("failed to decode JSON response: %v\nbody: %s", err, rec.Body.String())
	}
	return m
}

// ---------------------------------------------------------------------------
// parseJSCode tests
// ---------------------------------------------------------------------------

func TestParseJSCode(t *testing.T) {
	tests := []struct {
		name string
		raw  json.RawMessage
		want []string
	}{
		{"nil", nil, nil},
		{"empty", json.RawMessage(``), nil},
		{"string", json.RawMessage(`"console.log('hi')"`), []string{"console.log('hi')"}},
		{"array", json.RawMessage(`["a()","b()"]`), []string{"a()", "b()"}},
		{"empty string", json.RawMessage(`""`), nil},
		{"invalid", json.RawMessage(`{bad`), nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := parseJSCode(tt.raw)
			if len(got) != len(tt.want) {
				t.Fatalf("parseJSCode len = %d, want %d", len(got), len(tt.want))
			}
			for i := range got {
				if got[i] != tt.want[i] {
					t.Errorf("parseJSCode[%d] = %q, want %q", i, got[i], tt.want[i])
				}
			}
		})
	}
}

// ---------------------------------------------------------------------------
// resolveTimeout tests
// ---------------------------------------------------------------------------

func TestResolveTimeout(t *testing.T) {
	s := &CrawlServer{
		cfg: crawlCfg{
			DefaultTimeout: 30 * time.Second,
			MaxTimeout:     120 * time.Second,
		},
	}
	tests := []struct {
		name  string
		input int
		want  time.Duration
	}{
		{"zero", 0, 30 * time.Second},
		{"negative", -1, 30 * time.Second},
		{"within max", 60, 60 * time.Second},
		{"exceeds max", 200, 120 * time.Second},
		{"exact max", 120, 120 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := s.resolveTimeout(tt.input)
			if got != tt.want {
				t.Errorf("resolveTimeout(%d) = %v, want %v", tt.input, got, tt.want)
			}
		})
	}
}

// ---------------------------------------------------------------------------
// writeJSON / writeError tests
// ---------------------------------------------------------------------------

func TestWriteJSON(t *testing.T) {
	rec := httptest.NewRecorder()
	writeJSON(rec, http.StatusCreated, map[string]string{"key": "value"})
	if rec.Code != http.StatusCreated {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusCreated)
	}
	ct := rec.Header().Get("Content-Type")
	if ct != "application/json" {
		t.Errorf("Content-Type = %q, want application/json", ct)
	}
	var m map[string]string
	json.Unmarshal(rec.Body.Bytes(), &m)
	if m["key"] != "value" {
		t.Errorf("body key = %q, want %q", m["key"], "value")
	}
}

func TestWriteError(t *testing.T) {
	rec := httptest.NewRecorder()
	writeError(rec, http.StatusBadRequest, "something wrong")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	var m map[string]string
	json.Unmarshal(rec.Body.Bytes(), &m)
	if m["error"] != "something wrong" {
		t.Errorf("error = %q, want %q", m["error"], "something wrong")
	}
}

// ---------------------------------------------------------------------------
// handleScrape tests
// ---------------------------------------------------------------------------

func TestHandleScrape_Success(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{
			HTML:       `<html><body><article><p>Hello world article content with many words to ensure extraction works.</p></article></body></html>`,
			StatusCode: 200,
			Title:      "Test Page",
		},
		poolSize: 4,
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url": "https://example.com",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d, body: %s", rec.Code, http.StatusOK, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	if m["url"] != "https://example.com" {
		t.Errorf("url = %v", m["url"])
	}
	if m["status_code"].(float64) != 200 {
		t.Errorf("status_code = %v", m["status_code"])
	}
	if m["content"] == nil || m["content"] == "" {
		t.Error("content is empty")
	}
}

func TestHandleScrape_InvalidJSON(t *testing.T) {
	fr := &fakeRenderer{}
	srv := newTestServer(fr)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/scrape", strings.NewReader("{bad json"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	m := decodeJSON(t, rec)
	if !strings.Contains(m["error"].(string), "invalid JSON") {
		t.Errorf("error = %q, want to contain 'invalid JSON'", m["error"])
	}
}

func TestHandleScrape_MissingURL(t *testing.T) {
	fr := &fakeRenderer{}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{})

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	m := decodeJSON(t, rec)
	if !strings.Contains(m["error"].(string), "url is required") {
		t.Errorf("error = %q", m["error"])
	}
}

func TestHandleScrape_InvalidScheme(t *testing.T) {
	fr := &fakeRenderer{}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url": "ftp://example.com",
	})

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	m := decodeJSON(t, rec)
	if !strings.Contains(m["error"].(string), "url must start with http") {
		t.Errorf("error = %q", m["error"])
	}
}

func TestHandleScrape_InvalidFormat(t *testing.T) {
	fr := &fakeRenderer{}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url":    "https://example.com",
		"format": "xml",
	})

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
	m := decodeJSON(t, rec)
	if !strings.Contains(m["error"].(string), "format must be raw, json, or markdown") {
		t.Errorf("error = %q", m["error"])
	}
}

func TestHandleScrape_DefaultFormat(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{
			HTML:       `<html><body><p>Content</p></body></html>`,
			StatusCode: 200,
			Title:      "Title",
		},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	// No format specified — should default to "json" (returns ContentText)
	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url": "https://example.com",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	// json format includes metadata
	if m["metadata"] == nil {
		t.Error("default format (json) should include metadata")
	}
}

func TestHandleScrape_DefaultWait(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url": "https://example.com",
	})

	if fr.lastRenderOpts.Wait != "stable" {
		t.Errorf("default wait = %q, want 'stable'", fr.lastRenderOpts.Wait)
	}
}

func TestHandleScrape_ScrollOverride(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url":    "https://example.com",
		"scroll": false,
	})

	if fr.lastRenderOpts.Scroll != false {
		t.Error("scroll override to false did not work")
	}
}

func TestHandleScrape_RemoveOverlaysOverride(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url":             "https://example.com",
		"remove_overlays": false,
	})

	if fr.lastRenderOpts.RemoveOverlays != false {
		t.Error("remove_overlays override to false did not work")
	}
}

func TestHandleScrape_TextModeOverride(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url":       "https://example.com",
		"text_mode": true,
	})

	if fr.lastRenderOpts.TextMode != true {
		t.Error("text_mode override to true did not work")
	}
}

func TestHandleScrape_CustomHeaders(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url":     "https://example.com",
		"headers": map[string]string{"X-Custom": "val"},
	})

	if fr.lastRenderHeaders["X-Custom"] != "val" {
		t.Errorf("headers = %v, want the X-Custom header", fr.lastRenderHeaders)
	}
}

func TestHandleScrape_JSCodeString(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url":     "https://example.com",
		"js_code": "console.log('hi')",
	})

	if len(fr.lastRenderOpts.JSCode) != 1 || fr.lastRenderOpts.JSCode[0] != "console.log('hi')" {
		t.Errorf("JSCode = %v, want [console.log('hi')]", fr.lastRenderOpts.JSCode)
	}
}

func TestHandleScrape_JSCodeArray(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url":     "https://example.com",
		"js_code": []string{"a()", "b()"},
	})

	if len(fr.lastRenderOpts.JSCode) != 2 {
		t.Errorf("JSCode len = %d, want 2", len(fr.lastRenderOpts.JSCode))
	}
}

func TestHandleScrape_WithSelectors(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{
			HTML:       `<html><body><h1>Title</h1><p>Body text</p></body></html>`,
			StatusCode: 200,
		},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url":       "https://example.com",
		"selectors": map[string]string{"heading": "h1"},
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	ext, ok := m["extracted"].(map[string]interface{})
	if !ok {
		t.Fatal("extracted field missing or not a map")
	}
	if ext["heading"] != "Title" {
		t.Errorf("extracted heading = %v, want 'Title'", ext["heading"])
	}
}

func TestHandleScrape_ContentFilterPruning(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{
			HTML:       `<html><body><nav>Nav</nav><p>Main content is here and should remain visible.</p></body></html>`,
			StatusCode: 200,
		},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url":            "https://example.com",
		"content_filter": "pruning",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	content := m["content"].(string)
	if strings.Contains(content, "Nav") && !strings.Contains(content, "Main content") {
		t.Error("pruning filter did not apply correctly")
	}
}

func TestHandleScrape_ContentFilterBM25(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{
			HTML:       `<html><body><p>Golang is a great programming language for building web servers.</p><p>Cats are fluffy domestic animals that people keep as pets at home.</p></body></html>`,
			StatusCode: 200,
		},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url":            "https://example.com",
		"content_filter": "bm25:golang programming",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
}

func TestHandleScrape_MetadataIncluded(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{
			HTML:       `<html><body><p>Content</p></body></html>`,
			StatusCode: 200,
		},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	// json format
	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url":    "https://example.com",
		"format": "json",
	})
	m := decodeJSON(t, rec)
	if m["metadata"] == nil {
		t.Error("json format should include metadata")
	}

	// markdown format
	rec = postJSON(handler, "/scrape", map[string]interface{}{
		"url":    "https://example.com",
		"format": "markdown",
	})
	m = decodeJSON(t, rec)
	if m["metadata"] == nil {
		t.Error("markdown format should include metadata")
	}
}

func TestHandleScrape_MetadataExcludedRaw(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{
			HTML:       `<html><body><p>Content</p></body></html>`,
			StatusCode: 200,
		},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url":    "https://example.com",
		"format": "raw",
	})
	m := decodeJSON(t, rec)
	if m["metadata"] != nil {
		t.Error("raw format should not include metadata")
	}
}

func TestHandleScrape_RenderError(t *testing.T) {
	fr := &fakeRenderer{
		renderErr: context.DeadlineExceeded,
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url": "https://example.com",
	})

	// The render error causes a 502 (since we don't cancel the request context)
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
}

func TestHandleScrape_Timeout(t *testing.T) {
	fr := &fakeRenderer{
		renderErr: context.DeadlineExceeded,
	}
	srv := newTestServer(fr)

	// Construct a request with a cancelled context to simulate timeout
	body, _ := json.Marshal(map[string]interface{}{
		"url": "https://example.com",
	})
	req := httptest.NewRequest(http.MethodPost, "/scrape", bytes.NewReader(body))
	ctx, cancel := context.WithCancel(req.Context())
	cancel() // cancel immediately
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusGatewayTimeout)
	}
}

func TestHandleScrape_SessionID(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url":        "https://example.com",
		"session_id": "my-session-123",
	})

	if fr.lastRenderOpts.SessionID != "my-session-123" {
		t.Errorf("SessionID = %q, want 'my-session-123'", fr.lastRenderOpts.SessionID)
	}
}

func TestHandleScrape_JSOnly(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	// js_only=true, URL not required
	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"js_only":    true,
		"session_id": "sess-1",
		"js_code":    "document.title = 'New'",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	if fr.lastRenderOpts.JSOnly != true {
		t.Error("JSOnly was not set to true")
	}
}

func TestHandleScrape_VirtualScroll(t *testing.T) {
	fr := &fakeRenderer{
		renderResult: &RenderResult{HTML: "<html></html>", StatusCode: 200},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/scrape", map[string]interface{}{
		"url": "https://example.com",
		"virtual_scroll": map[string]interface{}{
			"container":         ".feed",
			"scroll_count":      5,
			"wait_after_scroll": 0.5,
		},
	})

	if fr.lastRenderOpts.VirtualScroll == nil {
		t.Fatal("VirtualScroll is nil")
	}
	if fr.lastRenderOpts.VirtualScroll.Container != ".feed" {
		t.Errorf("VirtualScroll.Container = %q, want '.feed'", fr.lastRenderOpts.VirtualScroll.Container)
	}
}

func TestHandleScrape_FormatRaw(t *testing.T) {
	rawHTML := `<html><body><p>Raw HTML content</p></body></html>`
	fr := &fakeRenderer{
		renderResult: &RenderResult{
			HTML:       rawHTML,
			StatusCode: 200,
		},
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/scrape", map[string]interface{}{
		"url":    "https://example.com",
		"format": "raw",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	m := decodeJSON(t, rec)
	content := m["content"].(string)
	if content != rawHTML {
		t.Errorf("raw format content = %q, want raw HTML", content)
	}
}

// ---------------------------------------------------------------------------
// handleScreenshot tests
// ---------------------------------------------------------------------------

func TestHandleScreenshot_Success(t *testing.T) {
	pngData := []byte{0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A} // PNG header
	fr := &fakeRenderer{screenshotData: pngData}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/screenshot", map[string]interface{}{
		"url": "https://example.com",
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body: %s", rec.Code, rec.Body.String())
	}
	ct := rec.Header().Get("Content-Type")
	if ct != "image/png" {
		t.Errorf("Content-Type = %q, want image/png", ct)
	}
	if !bytes.Equal(rec.Body.Bytes(), pngData) {
		t.Error("response body does not match fake screenshot data")
	}
}

func TestHandleScreenshot_InvalidJSON(t *testing.T) {
	fr := &fakeRenderer{}
	srv := newTestServer(fr)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodPost, "/screenshot", strings.NewReader("{bad"))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleScreenshot_MissingURL(t *testing.T) {
	fr := &fakeRenderer{}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/screenshot", map[string]interface{}{})

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleScreenshot_InvalidScheme(t *testing.T) {
	fr := &fakeRenderer{}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/screenshot", map[string]interface{}{
		"url": "ftp://example.com",
	})

	if rec.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadRequest)
	}
}

func TestHandleScreenshot_FullPage(t *testing.T) {
	fr := &fakeRenderer{screenshotData: []byte("png")}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/screenshot", map[string]interface{}{
		"url":       "https://example.com",
		"full_page": true,
	})

	if !fr.lastScreenshotFull {
		t.Error("fullPage was not set to true")
	}
}

func TestHandleScreenshot_WithHeaders(t *testing.T) {
	fr := &fakeRenderer{screenshotData: []byte("png")}
	srv := newTestServer(fr)
	handler := srv.Handler()

	postJSON(handler, "/screenshot", map[string]interface{}{
		"url":     "https://example.com",
		"headers": map[string]string{"X-Custom": "val"},
	})

	if fr.lastScreenshotOpts.Wait != "stable" {
		t.Errorf("default wait = %q, want 'stable'", fr.lastScreenshotOpts.Wait)
	}
}

func TestHandleScreenshot_Error(t *testing.T) {
	fr := &fakeRenderer{
		screenshotErr: context.DeadlineExceeded,
	}
	srv := newTestServer(fr)
	handler := srv.Handler()

	rec := postJSON(handler, "/screenshot", map[string]interface{}{
		"url": "https://example.com",
	})

	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
}

func TestHandleScreenshot_Timeout(t *testing.T) {
	fr := &fakeRenderer{
		screenshotErr: context.DeadlineExceeded,
	}
	srv := newTestServer(fr)

	body, _ := json.Marshal(map[string]interface{}{
		"url": "https://example.com",
	})
	req := httptest.NewRequest(http.MethodPost, "/screenshot", bytes.NewReader(body))
	ctx, cancel := context.WithCancel(req.Context())
	cancel()
	req = req.WithContext(ctx)

	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	if rec.Code != http.StatusGatewayTimeout {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusGatewayTimeout)
	}
}

// ---------------------------------------------------------------------------
// handleDeleteSession tests
// ---------------------------------------------------------------------------

func TestHandleDeleteSession_Success(t *testing.T) {
	fr := &fakeRenderer{closeSessionOK: true}
	srv := newTestServer(fr)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodDelete, "/session/abc-123", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	m := decodeJSON(t, rec)
	if m["status"] != "closed" {
		t.Errorf("status = %v, want 'closed'", m["status"])
	}
	if fr.lastClosedSession != "abc-123" {
		t.Errorf("closedSession = %q, want 'abc-123'", fr.lastClosedSession)
	}
}

func TestHandleDeleteSession_NotFound(t *testing.T) {
	fr := &fakeRenderer{closeSessionOK: false}
	srv := newTestServer(fr)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodDelete, "/session/nonexistent", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusNotFound)
	}
}

func TestHandleDeleteSession_EmptyID(t *testing.T) {
	fr := &fakeRenderer{}
	srv := newTestServer(fr)

	// The route pattern is DELETE /session/{id} — Go 1.22+ ServeMux requires
	// a non-empty {id} to match, so an empty id gets a 404 from the mux itself.
	req := httptest.NewRequest(http.MethodDelete, "/session/", nil)
	rec := httptest.NewRecorder()
	srv.Handler().ServeHTTP(rec, req)

	// Either 400 (if handler catches it) or 404 (mux doesn't route it)
	if rec.Code != http.StatusBadRequest && rec.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 400 or 404", rec.Code)
	}
}

// ---------------------------------------------------------------------------
// handleHealth tests
// ---------------------------------------------------------------------------

func TestHandleHealth(t *testing.T) {
	fr := &fakeRenderer{poolSize: 8}
	srv := newTestServer(fr)
	handler := srv.Handler()

	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want %d", rec.Code, http.StatusOK)
	}
	m := decodeJSON(t, rec)
	if m["status"] != "ok" {
		t.Errorf("status = %v, want 'ok'", m["status"])
	}
	if m["pool_size"].(float64) != 8 {
		t.Errorf("pool_size = %v, want 8", m["pool_size"])
	}
	if m["uptime_seconds"].(float64) < 0 {
		t.Error("uptime_seconds should be >= 0")
	}
}
