package webtools

// How fetch_url uses the crawler. A page is read the cheapest way that
// works:
//  1. a site API, when crawler.sites covers the address (scholarly works,
//     Stack Exchange, YouTube with crawler.sites.youtube);
//  2. plain HTTP, as before;
//  3. the browser, when crawler.browser is on and the page needs one: it
//     shows no text without JavaScript, or a bot check stopped it (a check
//     that passes by itself does, in a browser). With mode always, the
//     browser comes first and plain HTTP only reads documents.

import (
	"context"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/htmlmd"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// crawler is the browser and site APIs behind a fetcher; nil when the
// crawler section turns none of them on.
type crawler struct {
	conf  config.CrawlerConf
	cfg   crawlCfg
	proxy *browserProxy // nil without the browser
	pool  *BrowserPool  // nil: the browser is off
	sites *siteFetcher  // nil: site APIs are off
	// render is the pool, or a fake in tests.
	render pageRenderer
}

// pageRenderer renders a page in a browser: the pool, or a test's fake.
type pageRenderer interface {
	RenderWithRetry(ctx context.Context, target string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error)
}

// NewCrawlEngine is the fetcher with the crawler: fetch_url's engine when
// web_tools.fetch is on, and the crawl API's when crawler.api is. Nil when
// neither is on.
func NewCrawlEngine(c config.WebFetchConf, cr config.CrawlerConf, tikaClient *tika.TikaClient, cfg *config.Config) *WebFetcher {
	if !c.Enabled && !cr.API.Enabled {
		return nil
	}
	tool := c.Enabled
	c.Enabled = true
	f := NewWebFetcher(c, tikaClient, cfg)
	f.toolOff = !tool
	f.pacer = newHostPacer(cr)
	f.cache = newPageCache(fetchCacheEntries, fetchCacheBytes, cr.CacheTTLOrDefault())
	f.maxExtract, f.maxContent = int(cr.MaxExtractBytesOrDefault()), int(cr.MaxContentBytesOrDefault())
	f.noRewrites = !cr.URLRewritesOn()
	if cr.DNSOverHTTPS {
		f.Guard.lookup = newDoHLookup(dohEndpoint)
	}
	if !cr.Browser.Enabled && !cr.Sites.Enabled {
		return f
	}
	cc := newCrawlCfg(cr, nil)
	k := &crawler{conf: cr, cfg: cc}
	if cr.Sites.Enabled {
		k.sites = newSiteFetcher(cc, f.Guard)
	}
	if cr.Browser.Enabled {
		cc.ProfileDir = profileDir(findChrome(cc.ChromePath))
		k.cfg = cc
		p, err := newBrowserProxy(f.Guard, cc.ProxyURL)
		if err != nil {
			f.crawlErr = "the browser's proxy didn't start: " + err.Error()
		} else {
			k.proxy = p
			k.pool = NewBrowserPool(cc, p, f.pacer)
			k.render = k.pool
		}
	}
	f.crawler = k
	return f
}

// profileDir is where the browsers' profiles go: AI Hub's cache folder, not
// /tmp (Ubuntu's snap Chromium has a /tmp of its own and can't read hidden
// folders, so it gets one in its own snap folder).
func profileDir(bin string) string {
	home, _ := os.UserHomeDir()
	if strings.HasPrefix(bin, "/snap/") && home != "" {
		return filepath.Join(home, "snap", "chromium", "common", "ai-hub-profiles")
	}
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "ai-hub", "chrome-profiles")
	}
	return filepath.Join(os.TempDir(), "ai-hub-chrome-profiles")
}

// Close stops the browsers and the proxy.
func (f *WebFetcher) Close() {
	if f == nil || f.crawler == nil {
		return
	}
	if f.crawler.pool != nil {
		f.crawler.pool.Close()
	}
	if f.crawler.proxy != nil {
		f.crawler.proxy.Close()
	}
}

func (f *WebFetcher) browserOn() bool { return f.crawler != nil && f.crawler.render != nil }

func (f *WebFetcher) browserAlways() bool {
	return f.browserOn() && f.crawler.conf.Browser.ModeOrDefault() == config.CrawlModeAlways
}

// fromSiteAPI answers u from a site API; ok is false when none covers it or
// the API failed (then the page is read as usual).
func (f *WebFetcher) fromSiteAPI(ctx context.Context, asked string) (*fetchedPage, bool) {
	if f.crawler == nil || f.crawler.sites == nil {
		return nil, false
	}
	r, ok := f.crawler.sites.Fetch(ctx, asked)
	if !ok || r == nil || strings.TrimSpace(r.HTML) == "" {
		return nil, false
	}
	p := &fetchedPage{URL: asked, FinalURL: textx.FirstNonEmpty(r.FinalURL, asked), Status: 200, Type: "text/html", Bytes: len(r.HTML)}
	if err := f.htmlFrom(p, r.HTML, r.Title); err != nil {
		return nil, false
	}
	p.Via = "site-api"
	return p, true
}

// render reads asked with the browser.
func (f *WebFetcher) render(ctx context.Context, asked string) (*fetchedPage, error) {
	k := f.crawler
	b := k.conf.Browser
	timeout := b.TimeoutOrDefault()
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	opts := PageOptions{Wait: "stable", Scroll: b.ScrollOn(), RemoveOverlays: b.RemoveOverlaysOn(), TextMode: b.TextMode}
	r, err := k.render.RenderWithRetry(rctx, asked, opts, timeout, nil)
	if err != nil {
		return nil, err
	}
	p := &fetchedPage{URL: asked, FinalURL: textx.FirstNonEmpty(r.FinalURL, asked), Status: r.StatusCode, Type: "text/html", Bytes: len(r.HTML), Cut: r.Truncated}
	if r.StatusCode >= 400 {
		return nil, fetchErr("HTTP %d", r.StatusCode)
	}
	if err := f.htmlFrom(p, r.HTML, r.Title); err != nil {
		return nil, err
	}
	p.Via = "browser"
	if u, err := url.Parse(p.FinalURL); err == nil && p.Site == "" {
		p.Site = strings.TrimPrefix(u.Hostname(), "www.")
	}
	return p, nil
}

// htmlFrom fills p from a page's HTML: its main content, as Markdown.
func (f *WebFetcher) htmlFrom(p *fetchedPage, doc, title string) error {
	ext := f.extract(doc, p.FinalURL)
	p.html = ext.ContentHTML
	p.Title, p.Published, p.Site = textx.FirstNonEmpty(ext.Title, title, htmlTitle(doc)), ext.Date, textx.FirstNonEmpty(ext.Sitename, p.Site)
	p.text = f.capText(htmlmd.PageMarkdown(ext.ContentHTML, p.FinalURL))
	if strings.TrimSpace(p.text) == "" {
		return fetchErr("the page has no readable text")
	}
	return nil
}

// browserError is what the model reads when the browser failed too: the
// browser's own reason when it says more than the plain fetch's.
func (f *WebFetcher) browserError(ctx context.Context, plain, berr error) error {
	var ch *ChallengeError
	switch {
	case errors.As(berr, &ch):
		return fetchErr("blocked by bot protection (%s), also in a browser", ch.Kind)
	case errors.Is(berr, ErrNoChrome):
		return fetchErr("%s; the browser that could read it isn't available: %s", plain.Error(), ErrNoChrome.Error())
	case errors.Is(berr, context.DeadlineExceeded) && ctx.Err() == nil:
		return fetchErr("%s; the browser timed out too", plain.Error())
	}
	return plain
}

// CrawlStatus is GET /api/webtools' crawler part.
type CrawlStatus struct {
	Browser   bool   `json:"browser"`
	Mode      string `json:"mode,omitempty"`
	Chrome    string `json:"chrome,omitempty"`
	Version   string `json:"version,omitempty"`
	Running   int    `json:"running"`
	PoolSize  int    `json:"pool_size,omitempty"`
	LastError string `json:"last_error,omitempty"`
	Sites     bool   `json:"sites"`
	YouTube   bool   `json:"youtube"`
	Regular   bool   `json:"regular_browser"`
	// Downloaded is a Chrome for Testing AI Hub fetched: it never updates
	// by itself, so Settings offers to fetch the current one.
	Downloaded   bool `json:"downloaded,omitempty"`
	DNSOverHTTPS bool `json:"dns_over_https"`
}

// CrawlStatus reports the crawler; nil without one.
func (f *WebFetcher) CrawlStatus() *CrawlStatus {
	if f == nil {
		return nil
	}
	st := &CrawlStatus{LastError: f.crawlErr}
	k := f.crawler
	if k == nil {
		return st
	}
	st.Sites, st.YouTube, st.Regular, st.DNSOverHTTPS = k.sites != nil, k.conf.Sites.YouTube, k.conf.Browser.RegularBrowser, k.conf.DNSOverHTTPS
	if k.pool != nil {
		st.Browser, st.Mode, st.PoolSize = true, k.conf.Browser.ModeOrDefault(), k.cfg.BrowserPoolSize
		st.Chrome, st.Version, st.Running = k.pool.bin, k.pool.realVersion(), k.pool.Alive()
		k.pool.mu.Lock()
		st.LastError = textx.FirstNonEmpty(k.pool.lastErr, st.LastError)
		k.pool.mu.Unlock()
		if st.Chrome == "" {
			st.LastError = ErrNoChrome.Error()
		}
		if rel, err := filepath.Rel(ChromeDownloadDir(), st.Chrome); err == nil && !strings.HasPrefix(rel, "..") {
			st.Downloaded = true
		}
	}
	return st
}

// renderTimeout is the most a page may take in the browser, for the tool's
// own timeout.
func (f *WebFetcher) renderTimeout() time.Duration {
	if !f.browserOn() {
		return 0
	}
	return f.crawler.conf.Browser.TimeoutOrDefault()
}
