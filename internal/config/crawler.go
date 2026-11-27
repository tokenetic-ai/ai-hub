package config

// The crawler (crawler in config.yaml).
// fetch_url reads pages with plain HTTP; the crawler adds a headless Chrome
// for pages that need one, answers from public site APIs, and an HTTP API
// for apps. Everything in it is off until the admin
// turns it on, and the risky switches ask for the password (crawlerChange).

import (
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// CrawlerConf is the crawler section.
type CrawlerConf struct {
	Browser CrawlBrowserConf `yaml:"browser,omitempty" json:"browser"`
	Sites   CrawlSitesConf   `yaml:"sites,omitempty" json:"sites"`
	API     CrawlAPIConf     `yaml:"api,omitempty" json:"api"`

	// ProxyURL sends the browser's and the site APIs' traffic through this
	// HTTP proxy. AI Hub still checks every address first; the proxy
	// resolves names itself.
	ProxyURL string `yaml:"proxy_url,omitempty" json:"proxy_url"`
	// DNSOverHTTPS resolves the crawler's and fetch_url's names through
	// Cloudflare's DNS over HTTPS instead of this machine's resolver.
	DNSOverHTTPS bool `yaml:"dns_over_https,omitempty" json:"dns_over_https"`
	// HostRPS, HostBurst and HostInflight pace requests to one host:
	// requests a second (0: 1), how many may go at once after a pause
	// (0: 1) and how many may be open at the same time (0: 2).
	HostRPS      float64 `yaml:"host_rps,omitempty" json:"host_rps"`
	HostBurst    int     `yaml:"host_burst,omitempty" json:"host_burst"`
	HostInflight int     `yaml:"host_inflight,omitempty" json:"host_inflight"`
	// CacheTTL keeps a read page for this long (0: 30m).
	CacheTTL Duration `yaml:"cache_ttl,omitempty" json:"cache_ttl"`
	// URLRewrites reads Reddit threads from Reddit's JSON (nil: on).
	URLRewrites *bool `yaml:"url_rewrites,omitempty" json:"url_rewrites,omitempty"`
	// MaxExtractBytes is the largest page the extraction reads; a larger
	// one loses its scripts and styles first, then gives its text (0: 2MB).
	MaxExtractBytes ByteSize `yaml:"max_extract_bytes,omitempty" json:"max_extract_bytes"`
	// MaxContentBytes caps a page's text (0: 2MB).
	MaxContentBytes ByteSize `yaml:"max_content_bytes,omitempty" json:"max_content_bytes"`
}

// CrawlBrowserConf is crawler.browser: a headless Chrome AI Hub starts when
// a page needs it.
type CrawlBrowserConf struct {
	Enabled bool `yaml:"enabled,omitempty" json:"enabled"`
	// Mode is auto (default: only pages that need a browser) or always.
	Mode string `yaml:"mode,omitempty" json:"mode"`
	// ChromePath is the browser program; empty finds Chrome or Chromium.
	ChromePath string `yaml:"chrome_path,omitempty" json:"chrome_path"`
	// PoolSize is how many browsers run at once (0: 1, at most 4).
	PoolSize int `yaml:"pool_size,omitempty" json:"pool_size"`
	// IdleStop stops the browsers after this long unused (0: 5m).
	IdleStop Duration `yaml:"idle_stop,omitempty" json:"idle_stop"`
	// Timeout bounds one page in the browser (0: 30s).
	Timeout Duration `yaml:"timeout,omitempty" json:"timeout"`
	// StableWaitMax is the longest wait for a page to settle (0: 4s).
	StableWaitMax Duration `yaml:"stable_wait_max,omitempty" json:"stable_wait_max"`
	// Scroll scrolls each page to load lazy content (nil: on), for at most
	// ScrollBudget (0: 2s).
	Scroll       *bool    `yaml:"scroll,omitempty" json:"scroll,omitempty"`
	ScrollBudget Duration `yaml:"scroll_budget,omitempty" json:"scroll_budget"`
	// RemoveOverlays removes cookie banners and dialogs (nil: on).
	RemoveOverlays *bool `yaml:"remove_overlays,omitempty" json:"remove_overlays,omitempty"`
	// BlockTrackers doesn't load ad and analytics hosts (nil: on).
	BlockTrackers *bool `yaml:"block_trackers,omitempty" json:"block_trackers,omitempty"`
	// TextMode doesn't load images, fonts and media.
	TextMode bool `yaml:"text_mode,omitempty" json:"text_mode"`
	// RegularBrowser makes the browser look like an ordinary one on a Mac,
	// Windows or Linux PC (a new profile per page, scripts that hide
	// automation). Off, it says what it is: Chrome on this machine.
	RegularBrowser bool `yaml:"regular_browser,omitempty" json:"regular_browser"`
	// UserAgent replaces the browser's User-Agent.
	UserAgent string `yaml:"user_agent,omitempty" json:"user_agent"`
	// ChromeVersion is the version profiles claim when the real one isn't
	// known (0: DefaultChromeVersion).
	ChromeVersion string `yaml:"chrome_version,omitempty" json:"chrome_version"`
	// GoogleReferer says pages were opened from Google's search page.
	GoogleReferer bool `yaml:"google_referer,omitempty" json:"google_referer"`
	// SoftRetry tries a page a bot check stopped once more, as a new visitor.
	SoftRetry bool `yaml:"soft_retry,omitempty" json:"soft_retry"`
	// HideCanvas adds noise to canvas images, which sites use to recognise
	// a browser.
	HideCanvas bool `yaml:"hide_canvas,omitempty" json:"hide_canvas"`
	// IgnoreTLSErrors loads pages whose certificate doesn't check out.
	IgnoreTLSErrors bool `yaml:"ignore_tls_errors,omitempty" json:"ignore_tls_errors"`
	// NoSandbox runs Chrome without its own sandbox (needed only where
	// Chrome can't start one, such as some containers).
	NoSandbox bool `yaml:"no_sandbox,omitempty" json:"no_sandbox"`
	// MaxHTMLBytes cuts a page's HTML there, in the browser (0: 5MB).
	MaxHTMLBytes ByteSize `yaml:"max_html_bytes,omitempty" json:"max_html_bytes"`
}

// CrawlSitesConf is crawler.sites: sites that refuse browsers answered from
// their public APIs.
type CrawlSitesConf struct {
	// Enabled answers scholarly articles (DOI links, ScienceDirect,
	// ResearchGate) from Crossref, OpenAlex and Semantic Scholar, and Stack
	// Exchange questions from its API. Their keys are secrets:
	// OPENALEX_KEY, SEMANTIC_SCHOLAR_KEY, STACKEXCHANGE_KEY.
	Enabled bool `yaml:"enabled,omitempty" json:"enabled"`
	// YouTube answers video links with the title, description and
	// transcript, from YouTube's own (unofficial) player API.
	YouTube bool `yaml:"youtube,omitempty" json:"youtube"`
	// ContactEmail is given to Crossref and OpenAlex, which then serve
	// faster ("polite pool"). Never filled in by itself.
	ContactEmail string `yaml:"contact_email,omitempty" json:"contact_email"`
}

// CrawlAPIConf is crawler.api: the crawl API at /v1/crawl/, for apps,
// with /v1's API keys.
type CrawlAPIConf struct {
	Enabled bool `yaml:"enabled,omitempty" json:"enabled"`
	// AllowJS lets requests run their own JavaScript in the page.
	AllowJS bool `yaml:"allow_js,omitempty" json:"allow_js"`
	// Sessions lets requests keep a page open between calls, each holding
	// a browser, at most MaxSessions at once (0: the pool less one, at
	// least one).
	Sessions    bool `yaml:"sessions,omitempty" json:"sessions"`
	MaxSessions int  `yaml:"max_sessions,omitempty" json:"max_sessions"`
	// DefaultTimeout is a request's timeout when it sends none (0: 30s);
	// MaxTimeout is the most a request may ask for (0: 120s).
	DefaultTimeout Duration `yaml:"default_timeout,omitempty" json:"default_timeout"`
	MaxTimeout     Duration `yaml:"max_timeout,omitempty" json:"max_timeout"`
}

// Browser modes.
const (
	CrawlModeAuto   = "auto"
	CrawlModeAlways = "always"
)

// DefaultChromeVersion is the version rotated profiles claim when the real
// browser's isn't known yet.
const DefaultChromeVersion = "147.0.0.0"

const (
	maxCrawlPool     = 4
	maxCrawlSessions = 8
	maxCrawlBurst    = 20
	maxCrawlInflight = 16
)

var chromeVersionRe = regexp.MustCompile(`^[0-9]{2,4}(\.[0-9]{1,6}){3}$`)

func checkDur(name string, d Duration, lo, hi time.Duration, dflt string) error {
	if v := d.Duration; v != 0 && (v < lo || v > hi) {
		return fmt.Errorf("crawler.%s must be from %s to %s (default %s)", name, fmtDur(lo), fmtDur(hi), dflt)
	}
	return nil
}

func fmtDur(d time.Duration) string {
	s := d.String()
	s = strings.TrimSuffix(s, "0s")
	if strings.HasSuffix(s, "m") || strings.HasSuffix(s, "h") {
		return s
	}
	return d.String()
}

func checkSize(name string, b ByteSize, lo, hi int64, dflt string) error {
	if n := int64(b); n != 0 && (n < lo || n > hi) {
		return fmt.Errorf("crawler.%s must be from %s to %s (default %s)", name, ByteSize(lo), ByteSize(hi), dflt)
	}
	return nil
}

// Check reports the first setting out of range, by its name.
func (c CrawlerConf) Check() error {
	b, a := c.Browser, c.API
	switch b.Mode {
	case "", CrawlModeAuto, CrawlModeAlways:
	default:
		return fmt.Errorf("crawler.browser.mode must be auto or always")
	}
	if b.PoolSize < 0 || b.PoolSize > maxCrawlPool {
		return fmt.Errorf("crawler.browser.pool_size must be from 1 to %d (0 means 1)", maxCrawlPool)
	}
	for _, e := range []error{
		checkDur("browser.idle_stop", b.IdleStop, 30*time.Second, 24*time.Hour, "5m"),
		checkDur("browser.timeout", b.Timeout, 5*time.Second, 2*time.Minute, "30s"),
		checkDur("browser.stable_wait_max", b.StableWaitMax, 500*time.Millisecond, 30*time.Second, "4s"),
		checkDur("browser.scroll_budget", b.ScrollBudget, 100*time.Millisecond, 30*time.Second, "2s"),
		checkSize("browser.max_html_bytes", b.MaxHTMLBytes, 64<<10, 64<<20, "5MB"),
		checkDur("cache_ttl", c.CacheTTL, time.Minute, 7*24*time.Hour, "30m"),
		checkSize("max_extract_bytes", c.MaxExtractBytes, 64<<10, 64<<20, "2MB"),
		checkSize("max_content_bytes", c.MaxContentBytes, 16<<10, 64<<20, "2MB"),
		checkDur("api.default_timeout", a.DefaultTimeout, 5*time.Second, 10*time.Minute, "30s"),
		checkDur("api.max_timeout", a.MaxTimeout, 5*time.Second, 10*time.Minute, "120s"),
	} {
		if e != nil {
			return e
		}
	}
	if b.ChromeVersion != "" && !chromeVersionRe.MatchString(b.ChromeVersion) {
		return fmt.Errorf("crawler.browser.chrome_version must look like %s", DefaultChromeVersion)
	}
	if strings.ContainsAny(b.UserAgent, "\r\n") || len(b.UserAgent) > 512 {
		return fmt.Errorf("crawler.browser.user_agent must be one line of at most 512 characters")
	}
	if e := c.Sites.ContactEmail; e != "" {
		if a, err := mail.ParseAddress(e); err != nil || a.Address != e {
			return fmt.Errorf("crawler.sites.contact_email must be a plain email address")
		}
	}
	if c.Sites.YouTube && !c.Sites.Enabled {
		return fmt.Errorf("crawler.sites.youtube needs crawler.sites.enabled")
	}
	if c.HostRPS < 0 || c.HostRPS > 100 {
		return fmt.Errorf("crawler.host_rps must be from 0.01 to 100 (0 means 1)")
	}
	if c.HostBurst < 0 || c.HostBurst > maxCrawlBurst {
		return fmt.Errorf("crawler.host_burst must be from 1 to %d (0 means 1)", maxCrawlBurst)
	}
	if c.HostInflight < 0 || c.HostInflight > maxCrawlInflight {
		return fmt.Errorf("crawler.host_inflight must be from 1 to %d (0 means 2)", maxCrawlInflight)
	}
	if c.ProxyURL != "" {
		u, err := url.Parse(c.ProxyURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.Path != "" && u.Path != "/" {
			return fmt.Errorf("crawler.proxy_url must be an http(s) proxy address, like http://proxy.lan:3128")
		}
		if u.User != nil {
			return fmt.Errorf("crawler.proxy_url can't hold a user name or password")
		}
	}
	if a.Enabled && !b.Enabled {
		return fmt.Errorf("crawler.api needs crawler.browser.enabled: the API renders pages in the browser")
	}
	if a.MaxSessions < 0 || a.MaxSessions > maxCrawlSessions {
		return fmt.Errorf("crawler.api.max_sessions must be from 1 to %d (0 means the pool less one)", maxCrawlSessions)
	}
	if a.DefaultTimeoutOrDefault() > a.MaxTimeoutOrDefault() {
		return fmt.Errorf("crawler.api.default_timeout can't be longer than crawler.api.max_timeout")
	}
	return nil
}

func orDur(d Duration, dflt time.Duration) time.Duration {
	if d.Duration == 0 {
		return dflt
	}
	return d.Duration
}

func orSize(b ByteSize, dflt int64) int64 {
	if b == 0 {
		return dflt
	}
	return int64(b)
}

func on(b *bool) bool { return b == nil || *b }

func (b CrawlBrowserConf) ModeOrDefault() string {
	if b.Mode == "" {
		return CrawlModeAuto
	}
	return b.Mode
}

func (b CrawlBrowserConf) PoolSizeOrDefault() int {
	if b.PoolSize == 0 {
		return 1
	}
	return b.PoolSize
}

func (b CrawlBrowserConf) IdleStopOrDefault() time.Duration { return orDur(b.IdleStop, 5*time.Minute) }
func (b CrawlBrowserConf) TimeoutOrDefault() time.Duration  { return orDur(b.Timeout, 30*time.Second) }
func (b CrawlBrowserConf) StableWaitMaxOrDefault() time.Duration {
	return orDur(b.StableWaitMax, 4*time.Second)
}
func (b CrawlBrowserConf) ScrollBudgetOrDefault() time.Duration {
	return orDur(b.ScrollBudget, 2*time.Second)
}
func (b CrawlBrowserConf) ScrollOn() bool               { return on(b.Scroll) }
func (b CrawlBrowserConf) RemoveOverlaysOn() bool       { return on(b.RemoveOverlays) }
func (b CrawlBrowserConf) BlockTrackersOn() bool        { return on(b.BlockTrackers) }
func (b CrawlBrowserConf) MaxHTMLBytesOrDefault() int64 { return orSize(b.MaxHTMLBytes, 5<<20) }
func (b CrawlBrowserConf) ChromeVersionOrDefault() string {
	if b.ChromeVersion == "" {
		return DefaultChromeVersion
	}
	return b.ChromeVersion
}

func (c CrawlerConf) HostRPSOrDefault() float64 {
	if c.HostRPS == 0 {
		return 1
	}
	return c.HostRPS
}

func (c CrawlerConf) HostBurstOrDefault() int {
	if c.HostBurst == 0 {
		return 1
	}
	return c.HostBurst
}

func (c CrawlerConf) HostInflightOrDefault() int {
	if c.HostInflight == 0 {
		return 2
	}
	return c.HostInflight
}

func (c CrawlerConf) CacheTTLOrDefault() time.Duration { return orDur(c.CacheTTL, 30*time.Minute) }
func (c CrawlerConf) URLRewritesOn() bool              { return on(c.URLRewrites) }
func (c CrawlerConf) MaxExtractBytesOrDefault() int64  { return orSize(c.MaxExtractBytes, 2<<20) }
func (c CrawlerConf) MaxContentBytesOrDefault() int64  { return orSize(c.MaxContentBytes, 2<<20) }

func (a CrawlAPIConf) DefaultTimeoutOrDefault() time.Duration {
	return orDur(a.DefaultTimeout, 30*time.Second)
}
func (a CrawlAPIConf) MaxTimeoutOrDefault() time.Duration {
	return orDur(a.MaxTimeout, 120*time.Second)
}

// MaxSessionsFor is how many sessions may be open with a pool of pool
// browsers: the setting, at most the pool less one, so a crawl without a
// session always finds a browser when the pool has two or more (one
// session at least).
func (a CrawlAPIConf) MaxSessionsFor(pool int) int {
	most := max(1, pool-1)
	if a.MaxSessions > 0 {
		return min(a.MaxSessions, most)
	}
	return most
}

// crawlerChange says why a change of the crawler section needs the admin's
// password: it starts a program, makes the browser deceive sites or weakens
// its checks, sends pages or names to someone else, or opens an API. Turning
// things off never asks.
func crawlerChange(old, c CrawlerConf) string {
	ob, b := old.Browser, c.Browser
	switch {
	case b.Enabled && !ob.Enabled:
		return "it starts a web browser (Chrome) on this machine for the pages people read"
	case b.ChromePath != ob.ChromePath && b.ChromePath != "":
		return "it changes the browser program AI Hub starts"
	case b.RegularBrowser && !ob.RegularBrowser, b.GoogleReferer && !ob.GoogleReferer,
		b.UserAgent != ob.UserAgent && b.UserAgent != "":
		return "it makes the browser pretend to be something it isn't"
	case b.IgnoreTLSErrors && !ob.IgnoreTLSErrors:
		return "it loads pages whose certificate doesn't check out"
	case b.NoSandbox && !ob.NoSandbox:
		return "it runs the browser without its sandbox"
	case c.Sites.Enabled && !old.Sites.Enabled:
		return "it sends the addresses of the pages people read to Crossref, OpenAlex, Semantic Scholar and Stack Exchange"
	case c.Sites.YouTube && !old.Sites.YouTube:
		return "it sends the YouTube links people read to YouTube's player API"
	case c.ProxyURL != old.ProxyURL && c.ProxyURL != "":
		return "it sends the browser's traffic through another machine"
	case c.DNSOverHTTPS && !old.DNSOverHTTPS:
		return "it sends the names of the pages people read to Cloudflare's DNS"
	case c.API.Enabled && !old.API.Enabled:
		return "it opens the crawl API to apps with an API key"
	case c.API.AllowJS && !old.API.AllowJS:
		return "it lets apps run their own JavaScript in the browser"
	case c.API.Sessions && !old.API.Sessions:
		return "it lets apps keep browser pages open between calls"
	}
	return ""
}

// checkCrawlerPrograms checks a changed Chrome path like every other program.
func checkCrawlerPrograms(old, c CrawlerConf) error {
	if c.Browser.ChromePath == old.Browser.ChromePath || c.Browser.ChromePath == "" {
		return nil
	}
	return checkProgram("crawler.browser.chrome_path", c.Browser.ChromePath)
}
