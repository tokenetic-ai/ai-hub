package webtools

// The crawler: a headless Chrome for pages that need one, site APIs and an
// API for apps. Its files:
//
//	crawl_browser.go      the Chrome pool and the render pipeline
//	crawl_chrome.go       finding and starting Chrome
//	crawl_fingerprint.go  identities for the "regular browser" setting
//	crawl_clearance.go    bot-protection pass cookies
//	crawl_pagewatch.go    the main response, trackers, challenges that pass
//	crawl_limits.go       a fresh context per crawl, size caps, header checks
//	crawl_sites.go        site APIs (Crossref, OpenAlex, Semantic Scholar,
//	                      Stack Exchange) and crawl_youtube.go
//	crawl_proxy.go        the guarded proxy every browser request goes through
//	crawl_api.go          the crawl API for apps, at /v1/crawl/
//
// It shares fetch_url's challenge check, extraction, focus filter (BM25),
// Reddit, address guard and pacer (rate limits and penalties). This file is
// the glue: the crawler's names for those, and its settings read from AI
// Hub's.

import (
	"context"
	"fmt"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// ChallengeKind and the kinds are the challenge check's (webfetch_extract.go).
type ChallengeKind = string

const (
	ChallengeNone       = challengeNone
	ChallengeCloudflare = challengeCloudflare
	ChallengeDataDome   = challengeDataDome
	ChallengePerimeterX = challengePerimeterX
	ChallengeAkamai     = challengeAkamai
	ChallengeGeneric    = challengeGeneric
	ChallengeBlocked    = challengeBlocked
)

// ChallengeError is a page a bot check stopped.
type ChallengeError struct {
	Kind       ChallengeKind
	URL        string
	StatusCode int
}

func (e *ChallengeError) Error() string {
	return fmt.Sprintf("blocked by bot protection (%s)", e.Kind)
}

// PageSignals is what a rendered page tells about itself.
type PageSignals = pageSignals

// DetectChallengeIn is the challenge check.
func DetectChallengeIn(p PageSignals) ChallengeKind { return detectChallengeIn(p) }

// crawlCfg is the crawler's own view of its settings, filled from AI Hub's
// crawler section (newCrawlCfg).
type crawlCfg struct {
	BrowserPoolSize    int
	DefaultTimeout     time.Duration
	MaxTimeout         time.Duration
	ProxyURL           string
	UserAgent          string
	ScrollToBottom     bool
	ChromeVersion      string
	ChromePath         string
	RemoveOverlays     bool
	TextMode           bool
	RotateFingerprint  bool // the "regular browser" setting
	Stealth            bool // the same setting: stealth scripts and flags
	HostRPS            float64
	HostBurst          int
	HostInflightMax    int
	RewritesEnabled    bool
	CacheTTL           time.Duration
	SoftRetry          bool
	DNSOverHTTPS       bool
	HideCanvas         bool
	GoogleReferer      bool
	SessionsDisabled   bool
	MaxSessions        int
	StableWaitMax      time.Duration
	ScrollBudget       time.Duration
	SiteAPIs           bool
	ContactEmail       string
	StackExchangeKey   string
	CallerJSDisabled   bool
	IgnoreTLSErrors    bool
	MaxHTMLBytes       int
	MaxExtractBytes    int
	MaxContentBytes    int
	TrackersAllowed    bool
	OpenAlexKey        string
	SemanticScholarKey string
	YouTubeTranscripts bool
	ChromeSandbox      bool
	IdleStop           time.Duration
	// ProfileDir holds the browsers' profile folders (under AI Hub's data
	// folder, not /tmp: Ubuntu's snap Chromium has a /tmp of its own).
	ProfileDir string
}

// Secret names the site APIs read their keys from (secrets.json, or AI
// Hub's environment).
const (
	SecretOpenAlex        = "OPENALEX_KEY"
	SecretSemanticScholar = "SEMANTIC_SCHOLAR_KEY"
	SecretStackExchange   = "STACKEXCHANGE_KEY"
)

func lookupSecret(name string) string {
	v, _ := config.LookupSecret(name)
	return v
}

// newCrawlCfg reads AI Hub's crawler settings into a crawlCfg.
func newCrawlCfg(c config.CrawlerConf, secret func(string) string) crawlCfg {
	if secret == nil {
		secret = lookupSecret
	}
	b, a := c.Browser, c.API
	pool := b.PoolSizeOrDefault()
	return crawlCfg{
		BrowserPoolSize:    pool,
		DefaultTimeout:     a.DefaultTimeoutOrDefault(),
		MaxTimeout:         a.MaxTimeoutOrDefault(),
		ProxyURL:           c.ProxyURL,
		UserAgent:          b.UserAgent,
		ScrollToBottom:     b.ScrollOn(),
		ChromeVersion:      b.ChromeVersionOrDefault(),
		ChromePath:         b.ChromePath,
		RemoveOverlays:     b.RemoveOverlaysOn(),
		TextMode:           b.TextMode,
		RotateFingerprint:  b.RegularBrowser,
		Stealth:            b.RegularBrowser,
		HostRPS:            c.HostRPSOrDefault(),
		HostBurst:          c.HostBurstOrDefault(),
		HostInflightMax:    c.HostInflightOrDefault(),
		RewritesEnabled:    c.URLRewritesOn(),
		CacheTTL:           c.CacheTTLOrDefault(),
		SoftRetry:          b.SoftRetry,
		DNSOverHTTPS:       c.DNSOverHTTPS,
		HideCanvas:         b.HideCanvas,
		GoogleReferer:      b.GoogleReferer,
		SessionsDisabled:   !a.Sessions,
		MaxSessions:        a.MaxSessionsFor(pool),
		StableWaitMax:      b.StableWaitMaxOrDefault(),
		ScrollBudget:       b.ScrollBudgetOrDefault(),
		SiteAPIs:           c.Sites.Enabled,
		ContactEmail:       c.Sites.ContactEmail,
		StackExchangeKey:   secret(SecretStackExchange),
		CallerJSDisabled:   !a.AllowJS,
		IgnoreTLSErrors:    b.IgnoreTLSErrors,
		MaxHTMLBytes:       int(b.MaxHTMLBytesOrDefault()),
		MaxExtractBytes:    int(c.MaxExtractBytesOrDefault()),
		MaxContentBytes:    int(c.MaxContentBytesOrDefault()),
		TrackersAllowed:    !b.BlockTrackersOn(),
		OpenAlexKey:        secret(SecretOpenAlex),
		SemanticScholarKey: secret(SecretSemanticScholar),
		YouTubeTranscripts: c.Sites.YouTube,
		ChromeSandbox:      !b.NoSandbox,
		IdleStop:           b.IdleStopOrDefault(),
	}
}

// Acquire and Backoff are the crawler's calls on fetch_url's pacer.
func (p *fetchPacer) Acquire(ctx context.Context, host string) (func(), error) {
	if host == "" {
		return func() {}, nil
	}
	rel, err := p.wait(ctx, host)
	if err != nil {
		return func() {}, err
	}
	return rel, nil
}

func (p *fetchPacer) Backoff(host string, status, attempt int) time.Duration {
	return p.backoff(host, status, attempt)
}
