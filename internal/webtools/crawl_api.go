package webtools

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/tokenetic-ai/ai-hub/internal/htmlmd"
)

// ScrapeRequest is the JSON body for POST /scrape.
type ScrapeRequest struct {
	URL            string               `json:"url"`
	Format         string               `json:"format"`
	Wait           string               `json:"wait"`
	Timeout        int                  `json:"timeout"`
	Selectors      map[string]string    `json:"selectors"`
	Headers        map[string]string    `json:"headers"`
	Scroll         *bool                `json:"scroll,omitempty"`
	RemoveOverlays *bool                `json:"remove_overlays,omitempty"`
	JSCode         json.RawMessage      `json:"js_code,omitempty"`
	TextMode       *bool                `json:"text_mode,omitempty"`
	SessionID      string               `json:"session_id,omitempty"`
	JSOnly         bool                 `json:"js_only,omitempty"`
	ContentFilter  string               `json:"content_filter,omitempty"`
	VirtualScroll  *VirtualScrollConfig `json:"virtual_scroll,omitempty"`
}

// ScrapeResponse is the JSON response for POST /scrape.
type ScrapeResponse struct {
	URL        string                 `json:"url"`
	StatusCode int                    `json:"status_code"`
	Title      string                 `json:"title"`
	Content    string                 `json:"content"`
	Metadata   *Metadata              `json:"metadata,omitempty"`
	Extracted  map[string]interface{} `json:"extracted,omitempty"`
}

// Metadata holds page metadata from trafilatura.
type Metadata struct {
	Author      string `json:"author,omitempty"`
	Date        string `json:"date,omitempty"`
	Description string `json:"description,omitempty"`
	Sitename    string `json:"sitename,omitempty"`
	Language    string `json:"language,omitempty"`
}

// ScreenshotRequest is the JSON body for POST /screenshot.
type ScreenshotRequest struct {
	URL            string            `json:"url"`
	FullPage       bool              `json:"full_page"`
	Wait           string            `json:"wait"`
	Timeout        int               `json:"timeout"`
	Headers        map[string]string `json:"headers"`
	Scroll         *bool             `json:"scroll,omitempty"`
	RemoveOverlays *bool             `json:"remove_overlays,omitempty"`
	JSCode         json.RawMessage   `json:"js_code,omitempty"`
}

// HealthResponse is the JSON response for GET /health.
type HealthResponse struct {
	Status        string `json:"status"`
	PoolSize      int    `json:"pool_size"`
	Alive         int    `json:"alive"`
	UptimeSeconds int64  `json:"uptime_seconds"`
}

// Renderer abstracts the browser pool so HTTP handlers can be tested with a fake.
type Renderer interface {
	Render(ctx context.Context, url string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error)
	RenderWithRetry(ctx context.Context, url string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error)
	Screenshot(ctx context.Context, url string, fullPage bool, opts PageOptions, timeout time.Duration, headers map[string]string) ([]byte, error)
	CloseSession(sessionID string) bool
	Size() int
	Alive() int
}

// CrawlServer is the crawl API, served by AI Hub at /v1/crawl/
// (internal/app/crawl_api.go mounts it behind /v1's API keys).
type CrawlServer struct {
	pool    Renderer
	cfg     crawlCfg
	startAt time.Time
	cache   Cache
	sites   *siteFetcher
	// guard refuses addresses fetch_url may not open (with
	// allow_hosts); f extracts like fetch_url.
	guard *fetchGuard
	f     *WebFetcher
}

// newCrawlServer makes the API on pool. f is the fetcher whose guard and
// extraction it shares (nil in tests: a guard of its own).
func newCrawlServer(pool Renderer, cfg crawlCfg, f *WebFetcher) *CrawlServer {
	s := &CrawlServer{
		pool:    pool,
		cfg:     cfg,
		startAt: time.Now(),
		cache:   newMemCache(64, 64<<20),
		f:       f,
	}
	if f != nil {
		s.guard = f.Guard
		if f.crawler != nil {
			s.sites = f.crawler.sites
		}
	} else {
		s.guard = newFetchGuard(nil)
	}
	if s.sites == nil && cfg.SiteAPIs {
		s.sites = newSiteFetcher(cfg, s.guard)
	}
	return s
}

// NewCrawlServer is the crawl API on f's browser; nil when f has none.
func NewCrawlServer(f *WebFetcher) *CrawlServer {
	if f == nil || f.crawler == nil || f.crawler.pool == nil {
		return nil
	}
	return newCrawlServer(f.crawler.pool, f.crawler.cfg, f)
}

// Handler returns the HTTP handler with all routes registered.
func (s *CrawlServer) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /scrape", s.handleScrape)
	mux.HandleFunc("POST /screenshot", s.handleScreenshot)
	mux.HandleFunc("DELETE /session/{id}", s.handleDeleteSession)
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /openapi.yaml", handleOpenAPISpec)
	return mux
}

// parseJSCode parses the js_code field which accepts either a string or []string.
func parseJSCode(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	// Try as string first
	var single string
	if err := json.Unmarshal(raw, &single); err == nil && single != "" {
		return []string{single}
	}
	// Try as []string
	var multi []string
	if err := json.Unmarshal(raw, &multi); err == nil {
		return multi
	}
	return nil
}

// decodeBody reads a JSON request body of at most maxRequestBodyBytes,
// answering 413 or 400 itself when it cannot.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	limitBody(w, r)
	if err := json.NewDecoder(r.Body).Decode(v); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeError(w, http.StatusRequestEntityTooLarge, "request body too large")
			return false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON: "+err.Error())
		return false
	}
	return true
}

// checkCallerInput applies the limits every request shares: headers, the
// caller's JavaScript.
func (s *CrawlServer) checkCallerInput(headers map[string]string, scripts []string, wait string, jsOnly bool) (int, string) {
	if err := checkHeaders(headers); err != nil {
		return http.StatusBadRequest, err.Error()
	}
	if len(scripts) > maxScripts {
		return http.StatusBadRequest, fmt.Sprintf("at most %d js_code scripts", maxScripts)
	}
	if s.cfg.CallerJSDisabled && usesCallerJS(scripts, wait, jsOnly) {
		return http.StatusBadRequest, "caller JavaScript is disabled (js_code, js: waits, js_only); an admin can allow it in Settings, Web tools, Crawl API for apps"
	}
	return 0, ""
}

func (s *CrawlServer) handleScrape(w http.ResponseWriter, r *http.Request) {
	var req ScrapeRequest
	if !decodeBody(w, r, &req) {
		return
	}

	if req.URL == "" && !req.JSOnly {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}

	if req.URL != "" && !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
		writeError(w, http.StatusBadRequest, "url must start with http:// or https://")
		return
	}
	if req.URL != "" {
		if err := s.checkTarget(req.URL); err != nil {
			writeError(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	if req.SessionID != "" && s.cfg.SessionsDisabled {
		writeError(w, http.StatusBadRequest, "sessions are disabled; an admin can allow them in Settings, Web tools, Crawl API for apps")
		return
	}

	if req.Format == "" {
		req.Format = "json"
	}
	if req.Format != "raw" && req.Format != "json" && req.Format != "markdown" {
		writeError(w, http.StatusBadRequest, "format must be raw, json, or markdown")
		return
	}

	if req.Wait == "" {
		req.Wait = "stable"
	}
	if len(req.Selectors) > maxSelectors {
		writeError(w, http.StatusBadRequest, fmt.Sprintf("at most %d selectors", maxSelectors))
		return
	}
	scripts := parseJSCode(req.JSCode)
	if status, msg := s.checkCallerInput(req.Headers, scripts, req.Wait, req.JSOnly); status != 0 {
		writeError(w, status, msg)
		return
	}

	scroll := s.cfg.ScrollToBottom
	if req.Scroll != nil {
		scroll = *req.Scroll
	}

	removeOverlays := s.cfg.RemoveOverlays
	if req.RemoveOverlays != nil {
		removeOverlays = *req.RemoveOverlays
	}

	textMode := s.cfg.TextMode
	if req.TextMode != nil {
		textMode = *req.TextMode
	}

	opts := PageOptions{
		Wait:           req.Wait,
		Scroll:         scroll,
		RemoveOverlays: removeOverlays,
		JSCode:         scripts,
		TextMode:       textMode,
		VirtualScroll:  req.VirtualScroll,
		SessionID:      sessionFor(r.Context(), req.SessionID),
		JSOnly:         req.JSOnly,
	}

	timeout := s.resolveTimeout(req.Timeout)
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	if s.sites != nil && req.URL != "" && req.SessionID == "" && !opts.JSOnly {
		if rendered, ok := s.sites.Fetch(ctx, req.URL); ok {
			w.Header().Set("X-Crawl-Source", "site-api")
			s.respondScrape(r.Context(), w, &req, rendered)
			return
		}
	}

	// A cached page is its caller's own (AI Hub has a key per app), and a render the caller shaped (its headers,
	// scripts, JavaScript waits, virtual scroll) isn't cached at all.
	cKey := cacheKey(strings.Join([]string{callerOf(r.Context()), req.URL, waitAlias(req.Wait),
		fmt.Sprint(opts.TextMode, opts.Scroll, opts.RemoveOverlays)}, "|"), req.ContentFilter)
	cacheable := s.cache != nil && req.URL != "" && req.SessionID == "" && opts.JSOnly == false && req.Format != "raw" &&
		len(req.Headers) == 0 && len(scripts) == 0 && !isJSWait(req.Wait) && req.VirtualScroll == nil
	if cacheable {
		if cached, ok, err := s.cache.Get(ctx, cKey); err != nil {
			log.Printf("cache: get error: %v", err)
		} else if ok && cached != nil {
			w.Header().Set("X-Crawl-Cache", "hit")
			s.respondScrape(r.Context(), w, &req, cached)
			return
		}
	}

	rendered, err := s.pool.RenderWithRetry(ctx, req.URL, opts, timeout, req.Headers)
	if err != nil {
		var chErr *ChallengeError
		if errors.As(err, &chErr) {
			writeChallenge(w, chErr)
			return
		}
		var docErr *DocumentError
		if errors.As(err, &docErr) {
			writeJSON(w, http.StatusUnsupportedMediaType, map[string]interface{}{
				"error":        "document",
				"content_type": docErr.ContentType,
				"url":          docErr.URL,
				"status_code":  docErr.StatusCode,
			})
			return
		}
		if errors.Is(err, ErrTooManySessions) {
			writeError(w, http.StatusTooManyRequests, "too many sessions")
			return
		}
		if ctx.Err() != nil {
			writeError(w, http.StatusGatewayTimeout, "scrape timed out")
			return
		}
		log.Printf("render error: %v", err)
		if errors.Is(err, ErrCrawler) {
			writeError(w, http.StatusServiceUnavailable, "crawler_unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "failed to render page: "+err.Error())
		return
	}
	if rendered != nil && rendered.Partial {
		w.Header().Set("X-Crawl-Partial", "true")
	}

	if cacheable && rendered != nil && rendered.StatusCode < 400 && len(rendered.HTML) > 0 {
		if err := s.cache.Put(ctx, cKey, rendered, s.cfg.CacheTTL); err != nil {
			log.Printf("cache: put error: %v", err)
		}
		w.Header().Set("X-Crawl-Cache", "miss")
	}

	s.respondScrape(r.Context(), w, &req, rendered)
}

// respondScrape filters, extracts and formats a rendered page. A caller that
// has gone away (ctx) gets nothing and costs no more work.
func (s *CrawlServer) respondScrape(ctx context.Context, w http.ResponseWriter, req *ScrapeRequest, rendered *RenderResult) {
	if ctx.Err() != nil {
		return
	}
	rawHTML := rendered.HTML
	pageTitle := rendered.Title
	truncated := rendered.Truncated
	if max := s.maxHTMLBytes(); len(rawHTML) > max {
		rawHTML = truncateUTF8(rawHTML, max)
		truncated = true
	}
	if raw := redditJSON(rendered); raw != "" {
		if page, t, ok := redditPage(raw); ok {
			rawHTML, pageTitle = page, firstNonEmpty(t, pageTitle)
		}
	}

	// Pruning works on the page before extraction; BM25 on the extracted
	// main content, so the extractor still sees the whole page (removing
	// paragraphs first misled it) and the filter sees only the article.
	filteredHTML := rawHTML
	if req.ContentFilter == "pruning" {
		filteredHTML = PruningFilter(filteredHTML)
	}
	if ctx.Err() != nil {
		return
	}

	ext := s.extract(filteredHTML, req.URL)
	if ctx.Err() != nil {
		return
	}
	if query, ok := strings.CutPrefix(req.ContentFilter, "bm25:"); ok && query != "" {
		ext.ContentHTML = focusHTML(ext.ContentHTML, query)
		ext.ContentText = blockText(ext.ContentHTML)
		filteredHTML = ext.ContentHTML
	}
	if rendered.ContentKind != "" {
		w.Header().Set("X-Crawl-Content", rendered.ContentKind)
	}

	title := pageTitle
	if ext.Title != "" {
		title = ext.Title
	}

	content := FormatContent(req.Format, filteredHTML, ext)
	if max := s.maxContentBytes(); len(content) > max {
		content = truncateUTF8(content, max)
		truncated = true
	}
	if truncated {
		w.Header().Set("X-Crawl-Truncated", "true")
	}

	resp := ScrapeResponse{
		URL:        req.URL,
		StatusCode: rendered.StatusCode,
		Title:      title,
		Content:    content,
	}

	if req.Format == "json" || req.Format == "markdown" {
		resp.Metadata = &Metadata{
			Author:      ext.Author,
			Date:        ext.Date,
			Description: ext.Description,
			Sitename:    ext.Sitename,
			Language:    ext.Language,
		}
	}

	if len(req.Selectors) > 0 {
		resp.Extracted = ExtractSelectors(rawHTML, req.Selectors)
	}

	writeJSON(w, http.StatusOK, resp)
}

// extract runs fetch_url's extraction within the size limit.
func (s *CrawlServer) extract(pageHTML, pageURL string) *ExtractionResult {
	max := s.cfg.MaxExtractBytes
	if s.f != nil {
		max = s.f.maxExtract
	}
	return extractPageMax(pageHTML, pageURL, max)
}

// checkTarget refuses what fetch_url may not open: other schemes, this
// machine, private addresses not in allow_hosts. Names are checked again
// when each connection is made (the guarded proxy).
func (s *CrawlServer) checkTarget(raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Errorf("url is not valid")
	}
	if err := s.guard.checkURL(u); err != nil {
		if errors.Is(err, errFetchNotAllowed) {
			return errTargetNotPublic
		}
		return err
	}
	return nil
}

func (s *CrawlServer) maxHTMLBytes() int {
	if s.cfg.MaxHTMLBytes > 0 {
		return s.cfg.MaxHTMLBytes
	}
	return defaultMaxHTMLBytes
}

func (s *CrawlServer) maxContentBytes() int {
	if s.cfg.MaxContentBytes > 0 {
		return s.cfg.MaxContentBytes
	}
	return defaultMaxContentBytes
}

func (s *CrawlServer) handleScreenshot(w http.ResponseWriter, r *http.Request) {
	var req ScreenshotRequest
	if !decodeBody(w, r, &req) {
		return
	}

	if req.URL == "" {
		writeError(w, http.StatusBadRequest, "url is required")
		return
	}

	if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
		writeError(w, http.StatusBadRequest, "url must start with http:// or https://")
		return
	}
	if err := s.checkTarget(req.URL); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}

	if req.Wait == "" {
		req.Wait = "stable"
	}
	scripts := parseJSCode(req.JSCode)
	if status, msg := s.checkCallerInput(req.Headers, scripts, req.Wait, false); status != 0 {
		writeError(w, status, msg)
		return
	}

	scroll := s.cfg.ScrollToBottom
	if req.Scroll != nil {
		scroll = *req.Scroll
	}

	removeOverlays := s.cfg.RemoveOverlays
	if req.RemoveOverlays != nil {
		removeOverlays = *req.RemoveOverlays
	}

	opts := PageOptions{
		Wait:           req.Wait,
		Scroll:         scroll,
		RemoveOverlays: removeOverlays,
		JSCode:         scripts,
	}

	timeout := s.resolveTimeout(req.Timeout)
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()

	data, err := s.pool.Screenshot(ctx, req.URL, req.FullPage, opts, timeout, req.Headers)
	if err != nil {
		if ctx.Err() != nil {
			writeError(w, http.StatusGatewayTimeout, "screenshot timed out")
			return
		}
		log.Printf("screenshot error: %v", err)
		if errors.Is(err, ErrCrawler) {
			writeError(w, http.StatusServiceUnavailable, "crawler_unavailable")
			return
		}
		writeError(w, http.StatusBadGateway, "failed to take screenshot: "+err.Error())
		return
	}

	w.Header().Set("Content-Type", "image/png")
	w.WriteHeader(http.StatusOK)
	w.Write(data)
}

func (s *CrawlServer) handleDeleteSession(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if id == "" {
		writeError(w, http.StatusBadRequest, "session id is required")
		return
	}
	if s.pool.CloseSession(sessionFor(r.Context(), id)) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "closed"})
	} else {
		writeError(w, http.StatusNotFound, "session not found")
	}
}

func (s *CrawlServer) handleHealth(w http.ResponseWriter, _ *http.Request) {
	resp := HealthResponse{
		Status:        "ok",
		PoolSize:      s.pool.Size(),
		Alive:         s.pool.Alive(),
		UptimeSeconds: int64(time.Since(s.startAt).Seconds()),
	}
	degraded := resp.Alive < resp.PoolSize
	if d, ok := s.pool.(interface{ Degraded() bool }); ok {
		// Browsers that start on demand: fewer running isn't a problem.
		degraded = d.Degraded()
	}
	if degraded {
		resp.Status = "degraded"
		writeJSON(w, http.StatusServiceUnavailable, resp)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *CrawlServer) resolveTimeout(requestTimeout int) time.Duration {
	if requestTimeout <= 0 {
		return s.cfg.DefaultTimeout
	}
	d := time.Duration(requestTimeout) * time.Second
	if d > s.cfg.MaxTimeout {
		return s.cfg.MaxTimeout
	}
	return d
}

func writeJSON(w http.ResponseWriter, status int, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeChallenge(w http.ResponseWriter, chErr *ChallengeError) {
	writeJSON(w, http.StatusServiceUnavailable, map[string]interface{}{
		"error":       "challenge_detected",
		"kind":        string(chErr.Kind),
		"url":         chErr.URL,
		"status_code": chErr.StatusCode,
	})
}

// ExtractionResult is the extraction's result (fetch_url's).
type ExtractionResult = pageExtraction

// FormatContent formats a page for the API: raw HTML, its main content as
// Markdown, or as text (json).
func FormatContent(format string, rawHTML string, ext *ExtractionResult) string {
	switch format {
	case "raw":
		return rawHTML
	case "markdown":
		if md := strings.TrimSpace(htmlmd.PageMarkdown(ext.ContentHTML, "")); md != "" {
			return md
		}
		return ext.ContentText
	default:
		return ext.ContentText
	}
}

// ExtractSelectors applies CSS selectors to raw HTML: one match is its
// text, several a list of texts, none null.
func ExtractSelectors(rawHTML string, selectors map[string]string) map[string]interface{} {
	if len(selectors) == 0 {
		return nil
	}
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawHTML))
	if err != nil {
		return nil
	}
	results := make(map[string]interface{}, len(selectors))
	for name, sel := range selectors {
		matches := doc.Find(sel)
		if matches.Length() == 0 {
			results[name] = nil
		} else if matches.Length() == 1 {
			results[name] = strings.TrimSpace(matches.Text())
		} else {
			texts := make([]string, 0, matches.Length())
			matches.Each(func(_ int, s *goquery.Selection) {
				texts = append(texts, strings.TrimSpace(s.Text()))
			})
			results[name] = texts
		}
	}
	return results
}

// pruneShareLimit: the pruning filter never removes an element holding more
// than this share of the page's text.
const pruneShareLimit = 0.4

// PruningFilter removes low-value elements (navigation, footers, ads, empty
// blocks) before extraction (content_filter: pruning).
func PruningFilter(html string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(html))
	if err != nil {
		return html
	}
	total := len(strings.TrimSpace(doc.Find("body").Text()))
	removeSmall := func(sel *goquery.Selection) {
		sel.Each(func(_ int, s *goquery.Selection) {
			if s.Is("html, body, main, article") || s.Find("main, article").Length() > 0 {
				return
			}
			if total > 0 && float64(len(strings.TrimSpace(s.Text()))) > pruneShareLimit*float64(total) {
				return
			}
			s.Remove()
		})
	}
	for _, tag := range []string{"nav", "footer", "header", "aside", "form", "noscript"} {
		removeSmall(doc.Find(tag))
	}
	lowValueSelectors := []string{
		"[class*='cookie-banner' i]", "[class*='cookie-consent' i]",
		"[class*='sidebar' i]", "[id*='sidebar' i]",
		"[class*='ad-container' i]", "[class*='ad-slot' i]", "[class*='ad-wrapper' i]",
		"[class*='advertisement' i]", "[id*='advertisement' i]",
		"[class*='promo-' i]", "[class*='promotion' i]",
		"[class*='social-share' i]", "[class*='share-button' i]",
		"[class*='newsletter-signup' i]", "[class*='newsletter-form' i]",
		"[class*='subscribe-form' i]",
		"[class*='comment-section' i]", "[id*='comments' i]",
		"[class*='related-posts' i]", "[class*='related-articles' i]",
	}
	for _, sel := range lowValueSelectors {
		removeSmall(doc.Find(sel))
	}
	doc.Find("div, span, section, article").Each(func(_ int, s *goquery.Selection) {
		if s.Children().Length() == 0 && len(strings.Fields(strings.TrimSpace(s.Text()))) < 5 {
			s.Remove()
		}
	})
	result, err := doc.Html()
	if err != nil {
		return html
	}
	return result
}

// redditJSON is the JSON a rendered Reddit page shows, or "".
func redditJSON(rendered *RenderResult) string {
	text := strings.TrimSpace(visibleText(rendered.HTML))
	if strings.HasPrefix(text, `{"kind":`) || strings.HasPrefix(text, `[{"kind":`) {
		return text
	}
	return ""
}

// callerKey carries who calls the API: the KeyID of the request's /v1 key
// (internal/app sets it), "" when AI Hub has no keys.
type callerKey struct{}

// WithCaller marks ctx as a request from the API key with KeyID caller.
func WithCaller(ctx context.Context, caller string) context.Context {
	return context.WithValue(ctx, callerKey{}, caller)
}

func callerOf(ctx context.Context) string {
	c, _ := ctx.Value(callerKey{}).(string)
	return c
}

// sessionFor is the pool's name for a caller's session: its key's ID before
// the name it chose, so one key can never use or close another's page (a
// key that spells another's prefix gets its own prefix in front). Without
// keys everyone is one caller and the name stays as it is.
func sessionFor(ctx context.Context, id string) string {
	if id == "" {
		return ""
	}
	if c := callerOf(ctx); c != "" {
		return c + "/" + id
	}
	return id
}

// errTargetNotPublic refuses a URL naming this machine or a private
// address.
var errTargetNotPublic = errors.New("url points to a local or private address")

// Cache keeps rendered pages for the API, in memory.
type Cache interface {
	Get(ctx context.Context, key string) (*RenderResult, bool, error)
	Put(ctx context.Context, key string, r *RenderResult, ttl time.Duration) error
}

func cacheKey(rawURL, contentFilter string) string {
	h := sha256.Sum256([]byte("v1|" + rawURL + "|" + contentFilter))
	return hex.EncodeToString(h[:])
}

// memCache is a small in-memory Cache: at most entries pages and bytes of
// HTML, the oldest out first.
type memCache struct {
	mu      sync.Mutex
	entries int
	bytes   int
	size    int
	order   []string
	items   map[string]memItem
}

type memItem struct {
	r   RenderResult
	exp time.Time
}

func newMemCache(entries, bytes int) *memCache {
	return &memCache{entries: entries, bytes: bytes, items: map[string]memItem{}}
}

func (c *memCache) Get(_ context.Context, key string) (*RenderResult, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[key]
	if !ok || time.Now().After(it.exp) {
		return nil, false, nil
	}
	r := it.r
	return &r, true, nil
}

func (c *memCache) Put(_ context.Context, key string, r *RenderResult, ttl time.Duration) error {
	if r == nil || len(r.HTML) > c.bytes {
		return nil
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if old, ok := c.items[key]; ok {
		c.size -= len(old.r.HTML)
		c.removeLocked(key)
	}
	for len(c.order) > 0 && (len(c.order) >= c.entries || c.size+len(r.HTML) > c.bytes) {
		k := c.order[0]
		c.size -= len(c.items[k].r.HTML)
		c.removeLocked(k)
	}
	exp := time.Now().Add(ttl)
	if ttl <= 0 {
		// Like Redis without a TTL: kept until pushed out.
		exp = time.Now().Add(100 * 365 * 24 * time.Hour)
	}
	c.items[key] = memItem{r: *r, exp: exp}
	c.order = append(c.order, key)
	c.size += len(r.HTML)
	return nil
}

func (c *memCache) removeLocked(key string) {
	delete(c.items, key)
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

//go:embed crawl_openapi.yaml
var openapiSpec []byte

// handleOpenAPISpec serves the API's description (no Swagger UI: it loads
// from a CDN, which AI Hub's pages don't).
func handleOpenAPISpec(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	w.Write(openapiSpec)
}
