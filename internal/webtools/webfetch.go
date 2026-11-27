package webtools

// fetch_url's fetcher (web_tools.fetch): plain HTTP through the SSRF guard
// in webfetch_net.go, content routing (HTML to the extraction, text as it
// is, documents to Tika), a 30-minute page cache and per-host pacing.

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"golang.org/x/net/html/charset"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/htmlmd"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

const (
	fetchCacheTTL       = 30 * time.Minute
	fetchCacheEntries   = 64
	fetchCacheBytes     = 64 << 20
	fetchFocusMemos     = 8
	fetchFocusMemoBytes = 512 << 10
	fetchAccept         = "text/html,application/xhtml+xml,text/plain,application/pdf;q=0.9,*/*;q=0.5"
)

// WebFetcher runs fetch_url; nil while web_tools.fetch is off.
type WebFetcher struct {
	conf   config.WebFetchConf
	Guard  *fetchGuard
	client *http.Client
	pacer  *fetchPacer
	cache  *pageCache
	tika   *tika.TikaClient // nil: documents can't be read
	cfg    *config.Config   // for the general default (chat.web_search)

	crawler    *crawler // the browser and site APIs; nil when off (crawl_fetch.go)
	toolOff    bool     // only the crawl API uses this fetcher: no fetch_url tool
	noRewrites bool     // crawler.url_rewrites is off
	maxExtract int      // crawler.max_extract_bytes
	maxContent int      // crawler.max_content_bytes
	crawlErr   string

	mu       sync.Mutex
	inflight map[string]*fetchCall
	fetches  int
	failures int
	lastErr  string
	lastAt   time.Time
}

type fetchCall struct {
	done chan struct{}
	page *fetchedPage
	err  error
}

func NewWebFetcher(c config.WebFetchConf, tikaClient *tika.TikaClient, cfg *config.Config) *WebFetcher {
	if !c.Enabled {
		return nil
	}
	g := newFetchGuard(c.AllowHosts)
	return &WebFetcher{conf: c, Guard: g, client: g.newClient(), pacer: newFetchPacer(time.Second, 2),
		cache: newPageCache(fetchCacheEntries, fetchCacheBytes, fetchCacheTTL), tika: tikaClient, cfg: cfg, inflight: map[string]*fetchCall{},
		maxExtract: pageMaxExtractBytes, maxContent: pageMaxContentBytes}
}

// fetchError is a failure the model reads as one line.
type fetchError struct{ msg string }

func (e *fetchError) Error() string { return e.msg }

func fetchErr(format string, a ...any) error { return &fetchError{fmt.Sprintf(format, a...)} }

// fetchedPage is a page as fetch_url keeps it.
type fetchedPage struct {
	URL       string // the page's URL as asked for
	FinalURL  string // after redirects
	Title     string
	Site      string
	Published string
	Type      string // media type
	Via       string // html, reddit, text, json or tika
	Status    int
	Bytes     int  // read from the server
	Cut       bool // the answer was larger than max_bytes and cut there

	html string // the main content as HTML (the focus filter reads it); "" for text
	text string // the whole page as Markdown or text

	mu      sync.Mutex
	focused map[string]string
}

func (p *fetchedPage) size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := len(p.html) + len(p.text) + 512
	for k, v := range p.focused {
		n += len(k) + len(v)
	}
	return n
}

// focus returns the page's text, kept to the parts about query when it is
// long (see focusHTML).
func (p *fetchedPage) focus(query string) string {
	query = strings.Join(strings.Fields(query), " ")
	if query == "" {
		return p.text
	}
	p.mu.Lock()
	if s, ok := p.focused[query]; ok {
		p.mu.Unlock()
		return s
	}
	p.mu.Unlock()
	var s string
	if p.html != "" {
		s = capText(htmlmd.PageMarkdown(focusHTML(p.html, query), p.FinalURL))
	} else {
		s = focusText(p.text, query)
	}
	if len(s) > fetchFocusMemoBytes {
		return s
	}
	p.mu.Lock()
	if p.focused == nil || len(p.focused) >= fetchFocusMemos {
		p.focused = map[string]string{}
	}
	p.focused[query] = s
	p.mu.Unlock()
	return s
}

var otherSchemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.-]*:[^0-9]`)

// normalizeFetchURL parses the model's URL: http(s) only, no credentials,
// no fragment; a bare host or path gets https://.
func normalizeFetchURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, fetchErr("url is missing: give the http(s) address of the page")
	}
	if len(raw) > 4096 {
		return nil, fetchErr("the URL is longer than 4096 characters")
	}
	if !strings.Contains(raw, "://") {
		if otherSchemeRe.MatchString(raw) {
			return nil, fetchErr("only http and https URLs can be opened")
		}
		raw = "https://" + strings.TrimPrefix(raw, "//")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return nil, fetchErr("%q is not a URL", textx.TruncateRunes(raw, 200))
	}
	u.Scheme = strings.ToLower(u.Scheme)
	u.Host = strings.ToLower(u.Host)
	u.Fragment, u.RawFragment = "", ""
	return u, nil
}

// read returns the page at rawURL (from the cache when it was read in the
// last 30 minutes) and its text for focus.
// fetchUserAgent says who reads the page: an honest bot name, in the
// "compatible" form sites expect, with where to learn about it.
const fetchUserAgent = "Mozilla/5.0 (compatible; AIHub/1.0; +https://tokenetic.ai)"

func (f *WebFetcher) read(ctx context.Context, rawURL, focus string) (*fetchedPage, string, bool, error) {
	u, err := normalizeFetchURL(rawURL)
	if err != nil {
		return nil, "", false, err
	}
	if err := f.Guard.checkURL(u); err != nil {
		return nil, "", false, f.wrap(ctx, err)
	}
	key := u.String()
	if p := f.cache.get(key); p != nil {
		return p, p.focus(focus), true, nil
	}
	p, err := f.fetchOnce(ctx, key, u)
	if err != nil {
		return nil, "", false, err
	}
	return p, p.focus(focus), false, nil
}

// fetchOnce fetches key once even when calls ask for it at the same time.
func (f *WebFetcher) fetchOnce(ctx context.Context, key string, u *url.URL) (*fetchedPage, error) {
	f.mu.Lock()
	if c, ok := f.inflight[key]; ok {
		f.mu.Unlock()
		select {
		case <-c.done:
			return c.page, c.err
		case <-ctx.Done():
			return nil, f.wrap(ctx, ctx.Err())
		}
	}
	c := &fetchCall{done: make(chan struct{})}
	f.inflight[key] = c
	f.mu.Unlock()

	c.page, c.err = f.fetch(ctx, u)
	f.mu.Lock()
	delete(f.inflight, key)
	f.fetches++
	if c.err != nil && ctx.Err() == nil {
		f.failures++
		f.lastErr, f.lastAt = c.err.Error(), time.Now()
	}
	f.mu.Unlock()
	close(c.done)
	if c.err == nil {
		f.cache.put(key, c.page)
	}
	return c.page, c.err
}

// fetch reads one URL and turns it into text: from a site API, with plain
// HTTP, or in the browser when the page needs one (crawl_fetch.go).
func (f *WebFetcher) fetch(ctx context.Context, u *url.URL) (*fetchedPage, error) {
	asked := u.String()
	reqURL, rewritten := u, false
	if !f.noRewrites {
		reqURL, rewritten = rewriteFetchURL(u)
	}
	if !rewritten {
		if p, ok := f.fromSiteAPI(ctx, asked); ok {
			return p, nil
		}
		if f.browserAlways() {
			p, err := f.render(ctx, asked)
			var doc *DocumentError
			switch {
			case err == nil:
				return p, nil
			case errors.As(err, &doc):
				// A document: plain HTTP gives it to Tika.
			case errors.Is(err, ErrNoChrome), errors.Is(err, ErrCrawler):
				// No working browser: read it without one.
			default:
				return nil, f.browserError(ctx, fetchErr("the browser couldn't read the page"), err)
			}
		}
	}
	p, err, needsBrowser := f.fetchHTTP(ctx, asked, reqURL, rewritten)
	if err != nil && needsBrowser && !rewritten && f.browserOn() && !f.browserAlways() {
		bp, berr := f.render(ctx, asked)
		if berr == nil {
			return bp, nil
		}
		return nil, f.browserError(ctx, err, berr)
	}
	return p, err
}

// fetchHTTP reads asked with plain HTTP. needsBrowser marks a failure a
// browser may get past: no text without JavaScript, or a bot check.
func (f *WebFetcher) fetchHTTP(ctx context.Context, asked string, reqURL *url.URL, rewritten bool) (_ *fetchedPage, _ error, needsBrowser bool) {
	release, err := f.pacer.wait(ctx, reqURL.Hostname())
	if err != nil {
		return nil, f.wrap(ctx, err), false
	}
	defer release()

	nctx, cancel := context.WithTimeout(ctx, f.conf.TimeoutOrDefault())
	defer cancel()
	req, err := http.NewRequestWithContext(nctx, http.MethodGet, reqURL.String(), nil)
	if err != nil {
		return nil, fetchErr("%q is not a URL", textx.TruncateRunes(asked, 200)), false
	}
	req.Header.Set("User-Agent", fetchUserAgent)
	req.Header.Set("Accept", fetchAccept)
	req.Header.Set("Accept-Language", "en-US,en;q=0.7,*;q=0.3")
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, f.wrap(nctx, err), false
	}
	defer resp.Body.Close()
	max := f.conf.MaxBytesOrDefault()
	body, err := io.ReadAll(io.LimitReader(resp.Body, max+1))
	if err != nil {
		return nil, f.wrap(nctx, err), false
	}
	cancel()
	p := &fetchedPage{URL: asked, FinalURL: resp.Request.URL.String(), Status: resp.StatusCode}
	if rewritten && p.FinalURL == reqURL.String() {
		p.FinalURL = asked
	}
	if int64(len(body)) > max {
		body, p.Cut = body[:max], true
	}
	p.Bytes = len(body)
	ctype := tika.MediaType(resp.Header.Get("Content-Type"))
	if ctype == "" || ctype == "application/octet-stream" || ctype == "binary/octet-stream" {
		ctype = sniffType(body, resp.Request.URL.Path, ctype)
	}
	p.Type = ctype
	host := resp.Request.URL.Hostname()
	isHTML := ctype == "text/html" || ctype == "application/xhtml+xml"

	var doc, title, visible string
	if isHTML {
		doc = DecodeText(body, resp.Header.Get("Content-Type"))
		title = htmlTitle(doc)
		visible = visibleText(slimIfLarge(doc))
		kind := detectChallengeIn(pageSignals{Status: resp.StatusCode, Title: title, HTML: doc, Text: visible, TextLen: len(visible), Host: host})
		switch {
		case kind == challengeBlocked && resp.StatusCode < 400:
			return nil, fetchErr("the page shows no text without JavaScript (or it blocks bots)"), true
		case kind != challengeNone && kind != challengeBlocked:
			if penaltyStatus(resp.StatusCode) {
				f.pacer.backoff(host, resp.StatusCode, 0)
			}
			return nil, fetchErr("blocked by bot protection (%s)", kind), true
		}
	}
	if resp.StatusCode >= 400 {
		if penaltyStatus(resp.StatusCode) {
			f.pacer.backoff(host, resp.StatusCode, 0)
		}
		return nil, fetchErr("HTTP %d", resp.StatusCode), false
	}

	switch {
	case isHTML:
		if visible == "" {
			return nil, fetchErr("the page has no readable text (it may need JavaScript)"), true
		}
		ext := f.extract(doc, p.FinalURL)
		p.Via, p.html = "html", ext.ContentHTML
		p.Title, p.Published, p.Site = textx.FirstNonEmpty(ext.Title, title), ext.Date, ext.Sitename
		p.text = f.capText(htmlmd.PageMarkdown(ext.ContentHTML, p.FinalURL))
	case rewritten && (ctype == "application/json" || strings.HasSuffix(ctype, "+json")):
		page, title, ok := redditPage(string(body))
		if !ok {
			p.Via, p.text = "json", f.capText(prettyJSON(body))
			break
		}
		p.Via, p.html, p.Title, p.Site = "reddit", page, title, "Reddit"
		p.text = f.capText(htmlmd.PageMarkdown(page, p.FinalURL))
	case TextType(ctype):
		text := DecodeText(body, resp.Header.Get("Content-Type"))
		p.Via = "text"
		if ctype == "application/json" || strings.HasSuffix(ctype, "+json") {
			p.Via, text = "json", prettyJSON([]byte(text))
		}
		p.text = f.capText(cleanFetchedText(text))
	case documentMIME(ctype):
		if f.tika == nil {
			return nil, fetchErr("document (%s), no reader configured", ctype), false
		}
		if p.Cut {
			return nil, fetchErr("document (%s) is larger than %s", ctype, config.ByteSize(max)), false
		}
		res, err := f.tika.Extract(ctx, body, docName(resp.Request.URL, ctype), ctype)
		if err != nil {
			var ee *tika.ExtractError
			if errors.As(err, &ee) {
				return nil, fetchErr("document (%s): %s", ctype, strings.TrimSuffix(ee.Msg, ".")), false
			}
			return nil, f.wrap(ctx, err), false
		}
		p.Via, p.text = "tika", f.capText(res.Text)
		if res.Truncated {
			p.Cut = true
		}
	default:
		return nil, fetchErr("not a page (%s)", textx.FirstNonEmpty(ctype, "unknown type")), false
	}
	if p.Site == "" {
		p.Site = strings.TrimPrefix(host, "www.")
	}
	if strings.TrimSpace(p.text) == "" {
		return nil, fetchErr("the page has no readable text (it may need JavaScript)"), isHTML
	}
	return p, nil, false
}

// wrap turns a fetch failure into the line the model reads.
func (f *WebFetcher) wrap(ctx context.Context, err error) error {
	var fe *fetchError
	var dns *net.DNSError
	var cert *tls.CertificateVerificationError
	var ne net.Error
	switch {
	case errors.As(err, &fe):
		return fe
	case errors.Is(err, errFetchNotAllowed):
		return &fetchError{errFetchNotAllowed.Error()}
	case errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded):
		return fetchErr("timed out")
	case errors.Is(err, context.Canceled):
		return fetchErr("stopped")
	case errors.As(err, &dns) && dns.IsNotFound:
		return fetchErr("no such host: %s", dns.Name)
	case errors.As(err, &cert):
		return fetchErr("the site's TLS certificate isn't valid")
	case errors.As(err, &ne) && ne.Timeout():
		return fetchErr("timed out")
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	msg := err.Error()
	if strings.Contains(msg, "connection refused") {
		msg = "connection refused"
	}
	return fetchErr("%s", textx.TruncateRunes(textx.OneLine(msg), 200))
}

// sniffType names a type for an answer that didn't say: from its first
// bytes, else from its URL's extension.
func sniffType(body []byte, urlPath, said string) string {
	switch ext := strings.ToLower(path.Ext(urlPath)); {
	case bytes.HasPrefix(body, []byte("%PDF-")):
		return "application/pdf"
	case ext == ".pdf":
		return "application/pdf"
	case ext == ".docx":
		return "application/vnd.openxmlformats-officedocument.wordprocessingml.document"
	case ext == ".xlsx":
		return "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"
	case ext == ".pptx":
		return "application/vnd.openxmlformats-officedocument.presentationml.presentation"
	case ext == ".doc":
		return "application/msword"
	case ext == ".odt":
		return "application/vnd.oasis.opendocument.text"
	case ext == ".epub":
		return "application/epub+zip"
	case ext == ".rtf":
		return "application/rtf"
	}
	if t := tika.MediaType(http.DetectContentType(body)); t != "" && t != "application/octet-stream" {
		return t
	}
	return said
}

// TextType reports types read as text.
func TextType(t string) bool {
	switch t {
	case "text/plain", "text/markdown", "text/x-markdown", "text/csv", "text/xml", "application/json", "application/xml",
		"application/ld+json", "application/rss+xml", "application/atom+xml", "text/x-python", "text/x-go", "text/javascript", "application/javascript":
		return true
	}
	return strings.HasSuffix(t, "+json") || strings.HasSuffix(t, "+xml")
}

// DecodeText decodes body by its declared charset (Content-Type, a byte
// order mark, a meta tag), else as UTF-8 when it is, else as windows-1252.
// Without a charset in contentType, a body that is UTF-8 is taken as it is:
// charset.NewReader looks only at the first 1,024 bytes, so it read a UTF-8
// text whose first KB is ASCII as windows-1252 and garbled every later "—",
// "é" or "“".
func DecodeText(body []byte, contentType string) string {
	if _, params, _ := mime.ParseMediaType(contentType); params["charset"] == "" && isUTF8(body) {
		return strings.ToValidUTF8(strings.TrimPrefix(string(body), "\uFEFF"), "\uFFFD")
	}
	r, err := charset.NewReader(bytes.NewReader(body), contentType)
	if err != nil {
		return strings.ToValidUTF8(string(body), "�")
	}
	out, err := io.ReadAll(r)
	if err != nil && len(out) == 0 {
		return strings.ToValidUTF8(string(body), "�")
	}
	return strings.ToValidUTF8(string(out), "�")
}

// isUTF8 is whether b is UTF-8 text: valid, or valid but for a rune cut at
// its end (a body cut at max_bytes) when it holds other multi-byte runes (a
// lone high byte at the end is more likely windows-1252).
func isUTF8(b []byte) bool {
	if utf8.Valid(b) {
		return true
	}
	for i := len(b) - 1; i >= 0 && i >= len(b)-utf8.UTFMax; i-- {
		if utf8.RuneStart(b[i]) {
			head := b[:i]
			return !utf8.FullRune(b[i:]) && utf8.Valid(head) && utf8.RuneCount(head) < len(head)
		}
	}
	return false
}

// slimIfLarge keeps challenge detection cheap on big pages.
func slimIfLarge(doc string) string {
	if len(doc) > pageMaxExtractBytes {
		return SlimHTML(doc)
	}
	return doc
}

// prettyJSON indents JSON that parses (up to 1 MB); anything else stays as it is.
func prettyJSON(b []byte) string {
	if len(b) <= 1<<20 {
		var out bytes.Buffer
		if json.Indent(&out, bytes.TrimSpace(b), "", "  ") == nil {
			return out.String()
		}
	}
	return string(b)
}

// cleanFetchedText tidies text like an attached document's (no control
// characters, one kind of line break, no runs of blank lines).
func cleanFetchedText(s string) string {
	text, _ := tika.CleanDocText(s, false)
	return text
}

// capText keeps at most the fetcher's content cap of a page's text.
func (f *WebFetcher) capText(s string) string {
	if f.maxContent <= 0 || len(s) <= f.maxContent {
		return s
	}
	return textx.CutUTF8(s, f.maxContent)
}

// extract runs the extraction within the fetcher's size cap.
func (f *WebFetcher) extract(doc, pageURL string) *pageExtraction {
	return extractPageMax(doc, pageURL, f.maxExtract)
}

// capText keeps at most pageMaxContentBytes of a page's text.
func capText(s string) string {
	if len(s) <= pageMaxContentBytes {
		return s
	}
	return textx.CutUTF8(s, pageMaxContentBytes)
}

var docExtByType = map[string]string{
	"application/pdf": ".pdf", "application/x-pdf": ".pdf", "application/msword": ".doc", "application/rtf": ".rtf", "text/rtf": ".rtf",
	"application/epub+zip": ".epub", "application/vnd.ms-excel": ".xls", "application/vnd.ms-powerpoint": ".ppt",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.document":   ".docx",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet":         ".xlsx",
	"application/vnd.openxmlformats-officedocument.presentationml.presentation": ".pptx",
	"application/vnd.oasis.opendocument.text":                                   ".odt",
	"application/vnd.oasis.opendocument.spreadsheet":                            ".ods",
	"application/vnd.oasis.opendocument.presentation":                           ".odp",
}

// docName is a name for a fetched document in Tika's messages; Tika itself
// gets only its extension (tika.go), from the type when the URL has none.
func docName(u *url.URL, ctype string) string {
	name := path.Base(u.Path)
	if name == "." || name == "/" || !utf8.ValidString(name) {
		name = "the document"
	}
	if tika.DocExt(name) == "" || docExtByType[ctype] != "" && tika.DocExt(name) != docExtByType[ctype] {
		name = strings.TrimSuffix(name, path.Ext(name)) + docExtByType[ctype]
	}
	return textx.TruncateRunes(name, 120)
}

// pageCache keeps fetched pages for fetchCacheTTL, least recently used out
// first, within a count and a byte budget.
type pageCache struct {
	maxEntries int
	maxBytes   int
	ttl        time.Duration

	mu    sync.Mutex
	order []string // least recently used first
	items map[string]pageCacheItem
	bytes int
}

type pageCacheItem struct {
	page *fetchedPage
	at   time.Time
	size int
}

func newPageCache(entries, bytes int, ttl time.Duration) *pageCache {
	return &pageCache{maxEntries: entries, maxBytes: bytes, ttl: ttl, items: map[string]pageCacheItem{}}
}

func (c *pageCache) get(key string) *fetchedPage {
	c.mu.Lock()
	defer c.mu.Unlock()
	it, ok := c.items[key]
	if !ok {
		return nil
	}
	if time.Since(it.at) > c.ttl {
		c.removeLocked(key)
		return nil
	}
	c.touchLocked(key)
	return it.page
}

func (c *pageCache) put(key string, p *fetchedPage) {
	size := p.size()
	if size > c.maxBytes {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(key)
	c.items[key] = pageCacheItem{page: p, at: time.Now(), size: size}
	c.order = append(c.order, key)
	c.bytes += size
	for len(c.order) > 0 && (len(c.items) > c.maxEntries || c.bytes > c.maxBytes) {
		c.removeLocked(c.order[0])
	}
}

func (c *pageCache) touchLocked(key string) {
	for i, k := range c.order {
		if k == key {
			c.order = append(append(c.order[:i:i], c.order[i+1:]...), key)
			return
		}
	}
}

func (c *pageCache) removeLocked(key string) {
	it, ok := c.items[key]
	if !ok {
		return
	}
	delete(c.items, key)
	c.bytes -= it.size
	for i, k := range c.order {
		if k == key {
			c.order = append(c.order[:i], c.order[i+1:]...)
			break
		}
	}
}

func (c *pageCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, it := range c.items {
		if time.Since(it.at) <= c.ttl {
			n++
		}
	}
	return n
}
