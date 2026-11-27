package webtools

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math/rand"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/proto"
	"github.com/go-rod/stealth"
)

// PageOptions centralises per-request page behaviour so we don't balloon
// the Render / Screenshot signatures every time we add a feature.
type PageOptions struct {
	Wait           string
	Scroll         bool
	RemoveOverlays bool
	JSCode         []string
	TextMode       bool
	VirtualScroll  *VirtualScrollConfig
	SessionID      string
	JSOnly         bool
	// FingerprintSeed picks the fingerprint when there is no session (the
	// soft retry's fresh identity); empty means SessionID.
	FingerprintSeed string
}

// VirtualScrollConfig controls the virtual-scroll behaviour for recycling
// containers (e.g. Twitter feeds).
type VirtualScrollConfig struct {
	Container       string  `json:"container"`
	ScrollCount     int     `json:"scroll_count"`
	WaitAfterScroll float64 `json:"wait_after_scroll"`
}

// chromeFingerprint derives consistent UA string and Client Hints brands
// from a single Chrome version string like "131.0.6778.86".
type chromeFingerprint struct {
	version    string // full version e.g. "131.0.6778.86"
	major      string // major version e.g. "131"
	userAgent  string
	brands     []*proto.EmulationUserAgentBrandVersion
	fullBrands []*proto.EmulationUserAgentBrandVersion
}

func newChromeFingerprint(version string) *chromeFingerprint {
	major := version
	if i := strings.IndexByte(version, '.'); i > 0 {
		major = version[:i]
	}

	fp := &chromeFingerprint{
		version: version,
		major:   major,
		userAgent: fmt.Sprintf(
			"Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/%s Safari/537.36",
			version,
		),
		brands: []*proto.EmulationUserAgentBrandVersion{
			{Brand: "Chromium", Version: major},
			{Brand: "Google Chrome", Version: major},
			{Brand: "Not_A Brand", Version: "24"},
		},
		fullBrands: []*proto.EmulationUserAgentBrandVersion{
			{Brand: "Chromium", Version: version},
			{Brand: "Google Chrome", Version: version},
			{Brand: "Not_A Brand", Version: "24.0.0.0"},
		},
	}
	return fp
}

// BrowserPool manages a tiered pool of Rod browsers for concurrent use.
// It maintains a permanent (always-on) pool for the default config and
// hot/cold pools for browsers with distinct configurations.
type BrowserPool struct {
	// clearance carries bot-protection pass cookies from one crawl's
	// browser context to the next (clearance.go).
	clearance clearanceJar

	pool     chan *rod.Browser // permanent pool for default-config browsers
	cfg      crawlCfg
	mu       sync.Mutex
	fp       *chromeFingerprint
	sessions map[string]*session
	limiter  *fetchPacer

	// procs is each browser's Chrome process, so a dead browser's process
	// can be killed and its profile folder removed.
	procs map[*rod.Browser]*chromeProc
	// proxy is the guarded proxy every browser request goes through.
	proxy *browserProxy
	// bin is the Chrome program.
	bin string
	// launched counts browsers running or being started; the pool starts
	// them on demand, up to its size, and stops them after IdleStop.
	launched int
	inUse    int
	lastUsed time.Time
	lastErr  string
	// replacing counts pool browsers found dead and being relaunched.
	replacing atomic.Int32
	closed    atomic.Bool
	// real is the browser that actually runs (version from the first launch).
	real *realBrowser
	// sessionsPending counts sessions being created (for the MaxSessions cap).
	sessionsPending int
}

type realBrowser struct {
	version string
	goarch  string
}

// ErrCrawler marks a failure of the crawler itself (a dead browser, a page that
// cannot be created), not of the target site.
var ErrCrawler = errors.New("crawler failure")

// ErrTooManySessions is returned when MaxSessions sessions already exist.
var ErrTooManySessions = errors.New("too many sessions")

const (
	defaultStableWaitMax = 4 * time.Second
	defaultScrollBudget  = 2 * time.Second
	// renderGrace is how long past its deadline a render may run before the
	// watchdog closes its tab.
	renderGrace = 10 * time.Second
	// captureGrace bounds reading the page after the deadline has passed.
	captureGrace = 3 * time.Second
	// healthCheckTimeout bounds the liveness check of a pooled browser.
	healthCheckTimeout = 2 * time.Second
)

type session struct {
	page     *rod.Page
	browser  *rod.Browser
	lastUsed time.Time
	fp       Fingerprint
	// dispose ends the session's own private context (its cookies and
	// storage), so the next session on this browser starts clean.
	dispose func()
}

// end closes a session's page and context and gives its browser back.
func (bp *BrowserPool) end(s *session) {
	s.page.Close()
	if s.dispose != nil {
		s.dispose()
	}
	bp.Release(s.browser)
}

// NewBrowserPool makes a pool of headless browsers. None runs yet: the
// first page that needs one starts it.
func NewBrowserPool(cfg crawlCfg, proxy *browserProxy, limiter *fetchPacer) *BrowserPool {
	bp := &BrowserPool{
		pool:     make(chan *rod.Browser, cfg.BrowserPoolSize),
		cfg:      cfg,
		fp:       newChromeFingerprint(cfg.ChromeVersion),
		sessions: make(map[string]*session),
		limiter:  limiter,
		procs:    make(map[*rod.Browser]*chromeProc),
		proxy:    proxy,
		bin:      findChrome(cfg.ChromePath),
	}
	if cfg.ProfileDir != "" {
		// Profiles left by a crash.
		os.RemoveAll(cfg.ProfileDir)
	}
	go bp.janitor()
	return bp
}

// launchBrowser starts one Chrome and connects to it.
func (bp *BrowserPool) launchBrowser() (*rod.Browser, error) {
	ctx, cancel := context.WithTimeout(context.Background(), chromeStartTimeout)
	defer cancel()
	proc, conn, err := startChrome(ctx, bp.bin, bp.cfg, bp.proxy.Addr())
	if err != nil {
		bp.setErr(err)
		return nil, err
	}
	// No rod default device: it would give every page an old Chrome's
	// User-Agent (a disguise); pages say what they are unless the "regular
	// browser" setting sets an identity (configurePage).
	b := rod.New().Client(cdp.New().Start(conn)).NoDefaultDevice()
	connected := make(chan error, 1)
	go func() { connected <- b.Connect() }()
	select {
	case err = <-connected:
	case <-ctx.Done():
		err = fmt.Errorf("Chrome didn't answer in %s", chromeStartTimeout)
	}
	if err != nil {
		proc.Kill()
		proc.Cleanup()
		err = fmt.Errorf("%s didn't start: %v (%s)", filepath.Base(bp.bin), err, proc.tail.String())
		bp.setErr(err)
		return nil, err
	}
	// Downloads are refused: a crawl reads pages, it never saves files.
	_ = proto.BrowserSetDownloadBehavior{Behavior: proto.BrowserSetDownloadBehaviorBehaviorDeny}.Call(b)
	bp.mu.Lock()
	bp.procs[b] = proc
	needVersion := bp.real == nil
	bp.lastErr = ""
	bp.mu.Unlock()
	if needVersion {
		if v, err := (proto.BrowserGetVersion{}).Call(b); err == nil {
			bp.mu.Lock()
			bp.setRealVersion(productVersion(v.Product), runtime.GOARCH)
			bp.mu.Unlock()
			log.Printf("browser: %s", v.Product)
		}
	}
	return b, nil
}

func (bp *BrowserPool) setErr(err error) {
	bp.mu.Lock()
	bp.lastErr = err.Error()
	bp.mu.Unlock()
}

// newPage opens a tab in a crawl's context: with the stealth script for
// the "regular browser" setting, a plain one otherwise.
func (bp *BrowserPool) newPage(b *rod.Browser) (*rod.Page, error) {
	if bp.cfg.Stealth {
		return stealth.Page(b)
	}
	return b.Page(proto.TargetCreateTarget{})
}

// penaltyStatus is a status after which a host waits (403, 429, 503).
func penaltyStatus(status int) bool { return status == 403 || status == 429 || status == 503 }

// productVersion returns "155.0.7340.10" from "Chrome/155.0.7340.10" or
// "HeadlessChrome/155.0.7340.10".
func productVersion(product string) string {
	if i := strings.IndexByte(product, '/'); i >= 0 {
		return product[i+1:]
	}
	return product
}

func (bp *BrowserPool) setRealVersion(version, goarch string) {
	if version == "" {
		return
	}
	bp.real = &realBrowser{version: version, goarch: goarch}
}

func (bp *BrowserPool) realVersion() string {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if bp.real == nil {
		return ""
	}
	return bp.real.version
}

func (bp *BrowserPool) realBrowserInfo() *realBrowser {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	return bp.real
}

// versionForUA is the version fingerprints claim: the real browser's when
// known, else CHROME_VERSION.
func (bp *BrowserPool) versionForUA() string {
	if v := bp.realVersion(); v != "" {
		return v
	}
	return bp.cfg.ChromeVersion
}

func (bp *BrowserPool) buildFingerprint(seed string) Fingerprint {
	real := bp.realBrowserInfo()
	if !bp.cfg.RotateFingerprint && real != nil {
		fp := honestFingerprint(real.version, real.goarch)
		fp.Seed = fingerprintSeed(seed)
		return fp.WithUserAgent(bp.cfg.UserAgent)
	}
	if !bp.cfg.RotateFingerprint {
		fp := Fingerprint{
			UserAgent:       bp.fp.userAgent,
			Platform:        "MacIntel",
			PlatformOS:      "macOS",
			PlatformVersion: "15.2.0",
			Architecture:    "x86",
			Bitness:         "64",
			Viewport:        Size{1920, 1080},
			AcceptLanguage:  "en-US,en",
			Seed:            fingerprintSeed(seed),
			Brands:          bp.fp.brands,
			FullBrands:      bp.fp.fullBrands,
		}
		return fp.WithUserAgent(bp.cfg.UserAgent)
	}
	fp := NewSessionFingerprint(seed, bp.versionForUA())
	return fp.WithUserAgent(bp.cfg.UserAgent)
}

// configurePage sets up anti-detection measures on a fresh page:
// UA + Client Hints, viewport, and JS overrides.
func (bp *BrowserPool) configurePage(page *rod.Page, fp Fingerprint) error {
	if !bp.cfg.Stealth {
		return bp.configurePlainPage(page)
	}
	// Disable the automation flag at the CDP level — prevents navigator.webdriver = true.
	if err := (proto.EmulationSetAutomationOverride{Enabled: false}).Call(page); err != nil {
		log.Printf("configurePage: setAutomationOverride: %v (non-fatal)", err)
	}

	if err := page.SetUserAgent(&proto.NetworkSetUserAgentOverride{
		UserAgent:      fp.UserAgent,
		AcceptLanguage: fp.AcceptLanguage,
		Platform:       fp.Platform,
		UserAgentMetadata: &proto.EmulationUserAgentMetadata{
			Brands:          fp.Brands,
			FullVersionList: fp.FullBrands,
			Platform:        fp.PlatformOS,
			PlatformVersion: fp.PlatformVersion,
			Architecture:    fp.Architecture,
			Model:           "",
			Mobile:          false,
			Bitness:         fp.Bitness,
		},
	}); err != nil {
		return fmt.Errorf("set user agent: %w", err)
	}

	w := fp.Viewport.W
	h := fp.Viewport.H
	if w <= 0 {
		w = 1920
	}
	if h <= 0 {
		h = 1080
	}
	scale := 1.0
	if fp.PlatformOS == "macOS" {
		scale = 2.0
	}
	// fp.Viewport is the screen; a maximised window leaves a taskbar below it
	// and browser chrome above the page, so the page (inner) height is less
	// than the window (outer) height, which is less than the screen's.
	innerH := h - windowChromeHeight - taskbarHeight
	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width:             w,
		Height:            innerH,
		DeviceScaleFactor: scale,
		Mobile:            false,
		ScreenWidth:       &w,
		ScreenHeight:      &h,
	}); err != nil {
		return fmt.Errorf("set viewport: %w", err)
	}

	if err := (proto.EmulationSetEmulatedMedia{
		Features: []*proto.EmulationMediaFeature{
			{Name: "prefers-color-scheme", Value: "dark"},
		},
	}).Call(page); err != nil {
		log.Printf("configurePage: setEmulatedMedia: %v (non-fatal)", err)
	}

	// Certificate errors fail the navigation (a target error) unless
	// IGNORE_TLS_ERRORS is set: a page behind a bad certificate may not be
	// the site it claims to be.
	if bp.cfg.IgnoreTLSErrors {
		if err := (proto.SecuritySetIgnoreCertificateErrors{Ignore: true}).Call(page); err != nil {
			log.Printf("configurePage: ignore cert errors: %v (non-fatal)", err)
		}
	}

	// JS injection with RunImmediately: runs at the earliest possible point in
	// the page lifecycle, before Chrome's automation code sets navigator.webdriver.
	if _, err := (proto.PageAddScriptToEvaluateOnNewDocument{
		Source:         stealthJSFor(fp),
		RunImmediately: true,
	}).Call(page); err != nil {
		return fmt.Errorf("eval on new document: %w", err)
	}

	return nil
}

// configurePlainPage sets up a page without the "regular browser" setting:
// a desktop window's size, the admin's User-Agent if one is set, and the
// certificate setting. Nothing pretends: navigator.webdriver stays true and
// the User-Agent says HeadlessChrome.
func (bp *BrowserPool) configurePlainPage(page *rod.Page) error {
	w, h := 1920, 1080
	innerH := h - windowChromeHeight - taskbarHeight
	if err := page.SetViewport(&proto.EmulationSetDeviceMetricsOverride{
		Width: w, Height: innerH, DeviceScaleFactor: 1, ScreenWidth: &w, ScreenHeight: &h,
	}); err != nil {
		return fmt.Errorf("set viewport: %w", err)
	}
	if bp.cfg.UserAgent != "" {
		if err := page.SetUserAgent(&proto.NetworkSetUserAgentOverride{UserAgent: bp.cfg.UserAgent, AcceptLanguage: "en-US,en"}); err != nil {
			return fmt.Errorf("set user agent: %w", err)
		}
	}
	if bp.cfg.IgnoreTLSErrors {
		if err := (proto.SecuritySetIgnoreCertificateErrors{Ignore: true}).Call(page); err != nil {
			log.Printf("configurePage: ignore cert errors: %v (non-fatal)", err)
		}
	}
	return nil
}

// Window geometry around the page: browser chrome (tabs, address bar) above
// it and a taskbar below the window.
const (
	windowChromeHeight = 85
	taskbarHeight      = 40
)

// splitReferer separates the caller's Referer from its other headers. Chrome
// sends its own navigation headers; extra headers set with SetExtraHeaders go
// on every request of the page (subresources, fetch, XHR), so only the
// caller's own headers are set there, and the Referer is given to the
// navigation itself.
func splitReferer(headers map[string]string) (string, map[string]string) {
	referer := ""
	rest := make(map[string]string, len(headers))
	for k, v := range headers {
		name := strings.TrimSpace(k)
		if strings.EqualFold(name, "Referer") {
			referer = v
			continue
		}
		rest[name] = v
	}
	return referer, rest
}

// navigate is rod's Page.Navigate with a referrer.
func navigate(page *rod.Page, target, referrer string) error {
	_ = page.StopLoading()
	res, err := proto.PageNavigate{URL: target, Referrer: referrer}.Call(page)
	if err != nil {
		return err
	}
	if res.ErrorText != "" {
		return &rod.NavigationError{Reason: res.ErrorText}
	}
	return nil
}

// setRequestHeaders applies the caller's headers (not the Referer) to every
// request of the page and returns the referrer for the navigation.
func (bp *BrowserPool) setRequestHeaders(page *rod.Page, headers map[string]string) (string, error) {
	referrer, extra := splitReferer(headers)
	if referrer == "" && bp.cfg.GoogleReferer {
		referrer = "https://www.google.com/"
	}
	if len(extra) > 0 {
		if _, err := page.SetExtraHeaders(headerKVs(extra)); err != nil {
			return "", fmt.Errorf("set headers: %w: %v", ErrCrawler, err)
		}
	}
	return referrer, nil
}

func headerKVs(headers map[string]string) []string {
	if len(headers) == 0 {
		return nil
	}
	kvs := make([]string, 0, len(headers)*2)
	for k, v := range headers {
		kvs = append(kvs, k, v)
	}
	return kvs
}

func extractHost(rawURL string) string {
	if rawURL == "" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Host)
}

func stealthJSFor(fp Fingerprint) string {
	w := fp.Viewport.W
	h := fp.Viewport.H
	if w <= 0 {
		w = 1920
	}
	if h <= 0 {
		h = 1080
	}
	vendor, renderer := webglIdentityFor(fp.PlatformOS)
	// The page is inside a maximised window: the window (outer) is the
	// screen less the taskbar, taller than the page by the browser chrome.
	// navigator.webdriver and navigator.plugins are Chrome's own (the
	// AutomationControlled feature is off); replacing them is detectable.
	return fmt.Sprintf(`
Object.defineProperty(window, 'outerWidth', { get: () => %d });
Object.defineProperty(window, 'outerHeight', { get: () => %d });

(function() {
  if (!window.chrome) {
    window.chrome = {};
  }
  if (!window.chrome.runtime) {
    window.chrome.runtime = {
      OnInstalledReason: { CHROME_UPDATE: 'chrome_update', INSTALL: 'install', UPDATE: 'update' },
      OnRestartRequiredReason: { APP_UPDATE: 'app_update', OS_UPDATE: 'os_update', PERIODIC: 'periodic' },
      PlatformOs: { LINUX: 'linux', MAC: 'mac', OPENBSD: 'openbsd', WIN: 'win' },
    };
  }
})();

(function() {
  try {
    Object.defineProperty(Notification, 'permission', { get: () => 'default', configurable: true });
  } catch(e) {}
})();

(function() {
  try {
    const proto = WebGLRenderingContext.prototype;
    const orig = proto.getParameter;
    proto.getParameter = function(p) {
      if (p === 37445) return %q;
      if (p === 37446) return %q;
      return orig.call(this, p);
    };
    if (typeof WebGL2RenderingContext !== 'undefined') {
      const proto2 = WebGL2RenderingContext.prototype;
      const orig2 = proto2.getParameter;
      proto2.getParameter = function(p) {
        if (p === 37445) return %q;
        if (p === 37446) return %q;
        return orig2.call(this, p);
      };
    }
  } catch(e) {}
})();

(function() {
  try {
    let counter = (%d) >>> 0;
    function rng() { counter = (counter * 1664525 + 1013904223) >>> 0; return counter / 0x100000000; }
    function noise(v) { return v + (rng() - 0.5) * 1e-7; }

    if (typeof AudioBuffer !== 'undefined') {
      const proto = AudioBuffer.prototype;
      const origGetChannelData = proto.getChannelData;
      proto.getChannelData = function(channel) {
        const data = origGetChannelData.call(this, channel);
        for (let i = 0; i < data.length; i += 100) data[i] = noise(data[i]);
        return data;
      };
    }
    if (typeof AnalyserNode !== 'undefined') {
      const ap = AnalyserNode.prototype;
      const origFloat = ap.getFloatFrequencyData;
      ap.getFloatFrequencyData = function(arr) {
        origFloat.call(this, arr);
        for (let i = 0; i < arr.length; i++) arr[i] = noise(arr[i]);
      };
      const origByte = ap.getByteFrequencyData;
      ap.getByteFrequencyData = function(arr) {
        origByte.call(this, arr);
        for (let i = 0; i < arr.length; i += 100) {
          const n = arr[i] + Math.floor((rng() - 0.5) * 2);
          arr[i] = n < 0 ? 0 : (n > 255 ? 255 : n);
        }
      };
    }
  } catch(e) {}
})();

(function() {
  try {
    if (typeof RTCPeerConnection === 'undefined') return;
    const orig = RTCPeerConnection.prototype.createOffer;
    RTCPeerConnection.prototype.createOffer = function() {
      const args = arguments;
      return orig.apply(this, args).then(function(offer) {
        if (offer && offer.sdp) {
          offer.sdp = offer.sdp.replace(/^a=candidate:.+\r?\n/gm, '');
        }
        return offer;
      });
    };
  } catch(e) {}
})();
`, w, h-taskbarHeight, vendor, renderer, vendor, renderer, fp.Seed)
}

func webglIdentityFor(platformOS string) (vendor, renderer string) {
	switch platformOS {
	case "macOS":
		return "Apple Inc.", "ANGLE (Apple, Apple M2, OpenGL 4.1)"
	case "Windows":
		return "Google Inc. (NVIDIA)", "ANGLE (NVIDIA, NVIDIA GeForce RTX 3060 Direct3D11 vs_5_0 ps_5_0, D3D11)"
	default:
		return "Mesa", "Mesa Intel(R) UHD Graphics (TGL GT1)"
	}
}

// overlayRemovalJS returns JavaScript that removes cookie banners, modals,
// newsletter popups, and other overlays. Ported from crawl4ai's
// remove_overlay_elements.js approach.
func overlayRemovalJS() string {
	return `function() {
  // An element holding much of the page's text is content, never an overlay
  // (gdpr.eu's own content has "gdpr" in its classes; some sites put the
  // article in a fixed, high z-index wrapper).
  const total = ((document.body && document.body.textContent) || "").length;
  const holdsContent = el => {
    const n = (el.textContent || "").length;
    return n > 2000 && n > 0.3 * total;
  };

  // No button is clicked: an "Allow all" often reloads the page (the read
  // then finds it half loaded, as on northvolt.com), and a click gives
  // consent on our behalf. Overlays are only removed; the content is in the
  // page under them.

  // Step 2: Remove elements with high z-index that are fixed/absolute and large
  const allEls = document.querySelectorAll('*');
  const vw = window.innerWidth;
  const vh = window.innerHeight;
  for (const el of allEls) {
    try {
      const style = window.getComputedStyle(el);
      const pos = style.position;
      if (pos !== 'fixed' && pos !== 'absolute') continue;
      const z = parseInt(style.zIndex, 10);
      if (isNaN(z) || z < 999) continue;
      const rect = el.getBoundingClientRect();
      const coversLargeArea = (rect.width > vw * 0.5 && rect.height > vh * 0.5);
      const bgColor = style.backgroundColor;
      const isOverlayBg = bgColor.includes('rgba') && !bgColor.includes('rgba(0, 0, 0, 0)');
      const lowOpacity = parseFloat(style.opacity) < 0.9 && parseFloat(style.opacity) > 0;
      if ((coversLargeArea || isOverlayBg || lowOpacity) && !holdsContent(el)) {
        el.remove();
      }
    } catch(e) {}
  }

  // Step 3: Remove elements by common overlay selectors
  const overlaySelectors = [
    '[class*="cookie-banner" i]',
    '[class*="cookie-consent" i]',
    '[class*="cookie-notice" i]',
    '[class*="cookie-popup" i]',
    '[id*="cookie-banner" i]',
    '[id*="cookie-consent" i]',
    '[class*="consent-banner" i]',
    '[class*="consent-modal" i]',
    '[class*="gdpr" i]',
    '[class*="modal-overlay" i]',
    '[class*="modal-backdrop" i]',
    '[class*="overlay" i][class*="cookie" i]',
    '[class*="newsletter-popup" i]',
    '[class*="newsletter-modal" i]',
    '[class*="popup-overlay" i]',
    '[class*="interstitial" i]',
    '[role="dialog"]',
    '[aria-modal="true"]',
    '[id*="onetrust" i]',
    '[id*="cookiebot" i]',
    '[id*="didomi" i]',
    '[id*="usercentrics" i]',
    '[class*="cc-window" i]',
    '[class*="cookie-consent" i]',
    '[class*="consent-banner" i]'
  ];
  for (const sel of overlaySelectors) {
    try {
      const els = document.querySelectorAll(sel);
      for (const el of els) { if (!holdsContent(el)) el.remove(); }
    } catch(e) {}
  }

  // Step 4: Reset body scroll locking
  document.body.style.overflow = 'auto';
  document.body.style.marginRight = '';
  document.body.style.paddingRight = '';
  const html = document.documentElement;
  html.style.overflow = 'auto';
  html.style.marginRight = '';
  html.style.paddingRight = '';
}`
}

// executeJSCode runs a list of JS snippets on the page, waiting briefly between each.
func executeJSCode(page *rod.Page, scripts []string) error {
	for i, script := range scripts {
		wrapped := fmt.Sprintf(`async () => { try { %s } catch(e) { return {error: e.toString()} } }`, script)
		res, err := page.Eval(wrapped)
		if err != nil {
			log.Printf("executeJSCode[%d]: eval error: %v", i, err)
			continue // non-fatal
		}
		if res != nil {
			if errStr, ok := res.Value.Get("error").Val().(string); ok && errStr != "" {
				log.Printf("executeJSCode[%d]: JS error: %s", i, errStr)
			}
		}
		if i < len(scripts)-1 {
			time.Sleep(100 * time.Millisecond)
		}
	}
	return nil
}

// enableTextMode sets up request interception to block images, fonts, and media.
func enableTextMode(page *rod.Page) func() {
	router := page.HijackRequests()
	router.MustAdd("*", func(ctx *rod.Hijack) {
		rt := ctx.Request.Type()
		switch rt {
		case proto.NetworkResourceTypeImage,
			proto.NetworkResourceTypeFont,
			proto.NetworkResourceTypeMedia:
			ctx.Response.Fail(proto.NetworkErrorReasonBlockedByClient)
		default:
			ctx.ContinueRequest(&proto.FetchContinueRequest{})
		}
	})
	go router.Run()
	return func() { _ = router.Stop() }
}

// scrollToBottom scrolls the page to the bottom in human-like increments
// to trigger lazy-loaded content. Failures are logged but not fatal.
func scrollToBottom(page *rod.Page) {
	scrollPage(page, defaultScrollBudget)
}

// scrollPage scrolls down a viewport at a time to trigger lazy content, for at
// most budget and 15 steps, inside one Eval on the (deadline-bound) page, so a
// long page, a dialog or a busy renderer cannot hold the crawl past its
// deadline.
func scrollPage(page *rod.Page, budget time.Duration) {
	if budget <= 0 {
		budget = defaultScrollBudget
	}
	if _, err := page.Eval(`async (budgetMs, maxSteps) => {
  const start = Date.now();
  for (let i = 0; i < maxSteps && Date.now() - start < budgetMs; i++) {
    const before = window.scrollY;
    window.scrollBy(0, Math.max(200, Math.floor(window.innerHeight * 0.9)));
    await new Promise(r => setTimeout(r, 120));
    if (window.scrollY === before) break;
  }
}`, budget.Milliseconds(), 15); err != nil {
		log.Printf("scroll: %v (non-fatal)", err)
	}
}

// virtualScroll handles recycling containers that replace content on scroll.
func virtualScroll(page *rod.Page, cfg *VirtualScrollConfig) error {
	if cfg.ScrollCount <= 0 {
		cfg.ScrollCount = 10
	}
	if cfg.WaitAfterScroll <= 0 {
		cfg.WaitAfterScroll = 0.5
	}

	js := fmt.Sprintf(`async () => {
  const container = document.querySelector(%q);
  if (!container) return {error: 'container not found'};

  const scrollCount = %d;
  const waitMs = %d;
  const seen = new Set();
  const chunks = [];

  function captureUnique() {
    for (const child of container.children) {
      const key = child.textContent.trim().substring(0, 200);
      if (key && !seen.has(key)) {
        seen.add(key);
        chunks.push(child.outerHTML);
      }
    }
  }

  captureUnique();

  for (let i = 0; i < scrollCount; i++) {
    container.scrollTop += container.clientHeight;
    await new Promise(r => setTimeout(r, waitMs));
    captureUnique();
  }

  container.innerHTML = chunks.join('');
  return {captured: chunks.length};
}`, cfg.Container, cfg.ScrollCount, int(cfg.WaitAfterScroll*1000))

	res, err := page.Eval(js)
	if err != nil {
		return fmt.Errorf("virtualScroll eval: %w", err)
	}
	if res != nil {
		if errStr, ok := res.Value.Get("error").Val().(string); ok && errStr != "" {
			return fmt.Errorf("virtualScroll: %s", errStr)
		}
		log.Printf("virtualScroll: captured %d unique elements", res.Value.Get("captured").Int())
	}
	return nil
}

// cspCompliantWait polls a JS predicate until it returns truthy or timeout.
func cspCompliantWait(page *rod.Page, jsFn string, timeout time.Duration) error {
	timeoutMs := int(timeout.Milliseconds())
	if timeoutMs <= 0 {
		timeoutMs = 30000
	}
	js := fmt.Sprintf(`async () => {
  const fn = %s;
  const deadline = Date.now() + %d;
  while (Date.now() < deadline) {
    try { if (await fn()) return true; } catch(e) {}
    await new Promise(r => setTimeout(r, 100));
  }
  return false;
}`, jsFn, timeoutMs)

	res, err := page.Eval(js)
	if err != nil {
		return fmt.Errorf("cspCompliantWait eval: %w", err)
	}
	if res != nil && !res.Value.Bool() {
		return fmt.Errorf("cspCompliantWait: JS predicate timed out after %s", timeout)
	}
	return nil
}

// Acquire gets a browser from the permanent pool, blocking until one is available.
// A browser that does not answer (crashed, killed by the OOM killer) is
// replaced in the background and the wait goes on for a working one.
func (bp *BrowserPool) Acquire(ctx context.Context) (*rod.Browser, error) {
	for {
		// An idle browser, else start one if the pool isn't full, else wait.
		select {
		case b, ok := <-bp.pool:
			if !ok {
				return nil, errors.New("browser pool closed")
			}
			if bp.alive(b) {
				bp.markInUse()
				return b, nil
			}
			log.Printf("browser pool: a browser stopped answering, replacing it")
			bp.replace(b)
			continue
		default:
		}
		if bp.reserveLaunch() {
			b, err := bp.launchBrowser()
			if err != nil {
				bp.mu.Lock()
				bp.launched--
				bp.mu.Unlock()
				return nil, err
			}
			bp.markInUse()
			return b, nil
		}
		select {
		case b, ok := <-bp.pool:
			if !ok {
				return nil, errors.New("browser pool closed")
			}
			if bp.alive(b) {
				bp.markInUse()
				return b, nil
			}
			log.Printf("browser pool: a browser stopped answering, replacing it")
			bp.replace(b)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// reserveLaunch takes a place for a new browser when the pool has room.
func (bp *BrowserPool) reserveLaunch() bool {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	if bp.closed.Load() || bp.launched >= bp.cfg.BrowserPoolSize {
		return false
	}
	bp.launched++
	return true
}

func (bp *BrowserPool) markInUse() {
	bp.mu.Lock()
	bp.inUse++
	bp.lastUsed = time.Now()
	bp.mu.Unlock()
}

// alive reports whether a browser answers a CDP call within a short time.
func (bp *BrowserPool) alive(b *rod.Browser) bool {
	ctx, cancel := context.WithTimeout(context.Background(), healthCheckTimeout)
	defer cancel()
	_, err := proto.BrowserGetVersion{}.Call(b.Context(ctx))
	return err == nil
}

// replace kills a dead pool browser (its process and profile directory) and
// launches a new one into the pool, retrying with backoff until it works or
// the pool closes.
func (bp *BrowserPool) replace(b *rod.Browser) {
	bp.replacing.Add(1)
	bp.mu.Lock()
	l := bp.procs[b]
	delete(bp.procs, b)
	bp.mu.Unlock()
	go func() {
		defer bp.replacing.Add(-1)
		_ = b.Close()
		if l != nil {
			l.Kill()
			l.Cleanup()
		}
		delay := time.Second
		for !bp.closed.Load() {
			nb, err := bp.launchBrowser()
			if err == nil {
				bp.Release(nb)
				return
			}
			log.Printf("browser pool: relaunch failed: %v (retrying in %s)", err, delay)
			time.Sleep(delay)
			if delay < 30*time.Second {
				delay *= 2
			}
		}
	}()
}

// forgetLauncherLocked kills the process of a browser that is being closed and
// removes its profile; bp.mu must be held.
func (bp *BrowserPool) forgetLauncherLocked(b *rod.Browser) {
	if l := bp.procs[b]; l != nil {
		delete(bp.procs, b)
		go func() {
			l.Kill()
			l.Cleanup()
		}()
	}
}

// closeBrowser closes a browser and removes its process and profile.
func (bp *BrowserPool) closeBrowser(b *rod.Browser) {
	bp.mu.Lock()
	l := bp.procs[b]
	delete(bp.procs, b)
	bp.mu.Unlock()
	_ = b.Close()
	if l != nil {
		l.Kill()
		l.Cleanup()
	}
}

// Degraded reports a pool that can't serve: a browser being replaced, or
// the last start failed (no Chrome, Chrome refusing to start). An idle pool
// with no browser running is fine: they start on demand.
func (bp *BrowserPool) Degraded() bool {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	return bp.replacing.Load() > 0 || bp.lastErr != "" || bp.bin == ""
}

// Alive returns the running browsers less those being replaced.
func (bp *BrowserPool) Alive() int {
	bp.mu.Lock()
	n := bp.launched
	bp.mu.Unlock()
	return n - int(bp.replacing.Load())
}

// browserPIDs returns the process ids of the browsers this pool launched.
func (bp *BrowserPool) browserPIDs() []int {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	pids := make([]int, 0, len(bp.procs))
	for _, l := range bp.procs {
		pids = append(pids, l.PID())
	}
	return pids
}

// checkIdleBrowsers takes each idle pool browser out once, checks that it
// answers, and replaces the ones that do not, so a dead browser is found
// before a crawl gets it.
func (bp *BrowserPool) checkIdleBrowsers() {
	for i := 0; i < cap(bp.pool); i++ {
		select {
		case b, ok := <-bp.pool:
			if !ok {
				return
			}
			if bp.alive(b) {
				bp.Release(b)
			} else {
				log.Printf("browser pool: an idle browser stopped answering, replacing it")
				bp.replace(b)
			}
		default:
			return
		}
	}
}

// dismissDialogs answers every JavaScript dialog of the page at once
// (alert, confirm and prompt dismissed, beforeunload accepted), so a dialog
// never blocks the page's script or its closing.
func dismissDialogs(page *rod.Page) {
	go page.EachEvent(func(e *proto.PageJavascriptDialogOpening) {
		accept := e.Type == proto.PageDialogTypeBeforeunload
		go func() {
			_ = proto.PageHandleJavaScriptDialog{Accept: accept}.Call(page)
		}()
	})()
}

// watchRender closes the page's tab from the browser if the render is still
// running after limit, which ends any CDP call blocked on that page. The
// returned function stops the watch.
func watchRender(browser *rod.Browser, page *rod.Page, limit time.Duration, target string) func() {
	done := make(chan struct{})
	go func() {
		select {
		case <-done:
		case <-time.After(limit):
			log.Printf("watchdog: closing the tab of a render past its deadline (%s)", extractHost(target))
			_, _ = proto.TargetCloseTarget{TargetID: page.TargetID}.Call(browser)
		}
	}()
	return func() { close(done) }
}

func fingerprintSeedFor(opts PageOptions) string {
	if opts.FingerprintSeed != "" {
		return opts.FingerprintSeed
	}
	return opts.SessionID
}

// Release returns a browser to the permanent pool; after Close it closes the
// browser instead.
func (bp *BrowserPool) Release(b *rod.Browser) {
	bp.mu.Lock()
	defer bp.mu.Unlock()
	bp.inUse = max(0, bp.inUse-1)
	bp.lastUsed = time.Now()
	if bp.closed.Load() {
		go bp.closeBrowser(b)
		return
	}
	bp.pool <- b
}

// Size returns the configured pool size.
func (bp *BrowserPool) Size() int {
	return bp.cfg.BrowserPoolSize
}

// Close shuts down all browsers in the pool.
func (bp *BrowserPool) Close() {
	bp.mu.Lock()
	for _, s := range bp.sessions {
		s.page.Close()
	}
	bp.sessions = make(map[string]*session)

	if bp.closed.Swap(true) {
		bp.mu.Unlock()
		return
	}
	close(bp.pool)
	bp.mu.Unlock()

	for b := range bp.pool {
		bp.closeBrowser(b)
	}
}

// RenderResult holds the output from rendering a page.
type RenderResult struct {
	HTML       string
	StatusCode int
	Title      string
	// Partial is true when the deadline passed before the page settled and
	// the page was read as it was.
	Partial bool
	// Truncated is true when the page's HTML was longer than MAX_HTML_BYTES
	// and was cut there.
	Truncated bool
	// FinalURL is the page's address after redirects ("" when unknown).
	FinalURL string
	// ContentKind is "metadata" for a site-API answer with only a work's
	// title, authors and venue (no abstract or text): a citation, not
	// something read. Empty otherwise.
	ContentKind string
}

// RenderWithRetry calls Render, and on ChallengeError retries once with a
// freshly-rotated fingerprint and a small jittered sleep — when soft retry
// is enabled and the session is single-shot.
func (bp *BrowserPool) RenderWithRetry(ctx context.Context, target string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error) {
	first, err := bp.Render(ctx, target, opts, timeout, headers)
	if err == nil {
		return first, nil
	}
	if !bp.cfg.SoftRetry || opts.SessionID != "" {
		return first, err
	}
	var chErr *ChallengeError
	if !asChallengeError(err, &chErr) {
		return first, err
	}
	jitter := time.Duration(1500+rand.Intn(2000)) * time.Millisecond
	select {
	case <-time.After(jitter):
	case <-ctx.Done():
		return first, err
	}
	retryOpts := opts
	retryOpts.FingerprintSeed = "retry-" + randomToken()
	second, retryErr := bp.Render(ctx, target, retryOpts, timeout, headers)
	if retryErr == nil {
		return second, nil
	}
	return first, err
}

func asChallengeError(err error, out **ChallengeError) bool {
	for cur := err; cur != nil; {
		if ch, ok := cur.(*ChallengeError); ok {
			*out = ch
			return true
		}
		type unwrapper interface{ Unwrap() error }
		uw, ok := cur.(unwrapper)
		if !ok {
			return false
		}
		cur = uw.Unwrap()
	}
	return false
}

func randomToken() string {
	const charset = "abcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 8)
	for i := range b {
		b[i] = charset[rand.Intn(len(charset))]
	}
	return string(b)
}

// Render navigates to a URL, waits for content, and returns the rendered HTML.
func (bp *BrowserPool) Render(ctx context.Context, target string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error) {
	if bp.cfg.RewritesEnabled {
		if u, err := url.Parse(target); err == nil {
			if rewritten, ok := rewriteFetchURL(u); ok {
				target = rewritten.String()
			}
		}
	}
	host := extractHost(target)
	releaseHost := func() {}
	if host != "" {
		release, err := bp.limiter.Acquire(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("rate limit acquire: %w", err)
		}
		releaseHost = release
	}
	defer releaseHost()

	if opts.SessionID != "" {
		return bp.renderWithSession(ctx, target, opts, timeout, headers)
	}

	browser, err := bp.Acquire(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, fmt.Errorf("acquire browser: %w", err)
		}
		return nil, fmt.Errorf("acquire browser: %w: %w", ErrCrawler, err)
	}
	defer bp.Release(browser)

	crawl, dispose, err := crawlContext(browser)
	if err != nil {
		return nil, fmt.Errorf("browser context: %w: %v", ErrCrawler, err)
	}
	defer dispose()
	bp.clearance.giveClearance(browser, crawl, host)
	defer bp.clearance.keepClearance(browser, crawl)

	base, err := bp.newPage(crawl)
	if err != nil {
		return nil, fmt.Errorf("stealth page: %w: %v", ErrCrawler, err)
	}
	defer base.Close()
	dismissDialogs(base)
	defer watchRender(browser, base, timeout+renderGrace, target)()

	page := base.Context(ctx)

	fp := bp.buildFingerprint(fingerprintSeedFor(opts))
	if err := bp.configurePage(page, fp); err != nil {
		return nil, fmt.Errorf("configure page: %w: %v", ErrCrawler, err)
	}

	if opts.TextMode {
		stop := enableTextMode(page)
		defer stop()
	}

	referrer, err := bp.setRequestHeaders(page, headers)
	if err != nil {
		return nil, err
	}

	main := watchMainResponse(page)
	if !bp.cfg.TrackersAllowed {
		blockTrackers(page)
	}

	err = navigate(page, target, referrer)
	if transientNetError(err) && enoughLeft(ctx, retryNavigationLeft) {
		// A connection the proxy or the network dropped (often a DNS or
		// connect failure of a moment): one more try.
		log.Printf("navigate: %v (retrying once)", err)
		time.Sleep(500 * time.Millisecond)
		err = navigate(page, target, referrer)
	}
	if err != nil {
		// A document (a PDF without ".pdf" in its URL) ends the navigation
		// as a download; its response says what it was.
		main.await(500 * time.Millisecond)
		if docErr := documentResponse(main, target); docErr != nil {
			return nil, docErr
		}
		return nil, fmt.Errorf("navigate: %w", err)
	}
	main.await(500 * time.Millisecond)
	if docErr := documentResponse(main, target); docErr != nil {
		return nil, docErr
	}
	if docErr := documentShown(page, target); docErr != nil {
		return nil, docErr
	}

	if err := applyWaitBounded(page, opts.Wait, timeout, bp.cfg.StableWaitMax); err != nil && ctx.Err() == nil {
		return nil, fmt.Errorf("wait: %w", err)
	}

	if ctx.Err() == nil {
		if opts.RemoveOverlays {
			if _, err := page.Eval(overlayRemovalJS()); err != nil {
				log.Printf("overlay removal: %v (non-fatal)", err)
			}
		}

		if len(opts.JSCode) > 0 {
			executeJSCode(page, opts.JSCode)
		}

		if opts.VirtualScroll != nil {
			if err := virtualScroll(page, opts.VirtualScroll); err != nil {
				log.Printf("virtualScroll: %v (non-fatal)", err)
			}
		} else if opts.Scroll {
			scrollPage(page, bp.cfg.ScrollBudget)
		}
	}

	// Past the deadline the page is still read, briefly, so what rendered is
	// returned instead of nothing; a caller that went away gets nothing.
	capture := page
	partial := false
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		cctx, ccancel := context.WithTimeout(context.Background(), captureGrace)
		defer ccancel()
		capture = base.Context(cctx)
		partial = true
	} else if ctx.Err() != nil {
		return nil, fmt.Errorf("render: %w", ctx.Err())
	}

	html, truncated, err := pageHTML(capture, bp.cfg.MaxHTMLBytes)
	if err != nil {
		// A page whose renderer never answers until the deadline (its own
		// scripts hold the main thread) timed out; only an error before the
		// deadline is the crawler's own failure.
		if partial || ctx.Err() != nil {
			return nil, fmt.Errorf("get html: %w", context.DeadlineExceeded)
		}
		return nil, fmt.Errorf("get html: %w: %v", ErrCrawler, err)
	}

	text := readPageText(capture)
	statusCode, _, finalURL := main.get()

	result := &RenderResult{
		HTML:       html,
		StatusCode: statusCode,
		Title:      text.Title,
		Partial:    partial,
		Truncated:  truncated,
		FinalURL:   finalURL,
	}

	signals := PageSignals{Status: statusCode, Title: text.Title, HTML: html, Text: text.Text, TextLen: text.TextLen,
		Host: firstNonEmpty(extractHost(finalURL), host)}
	kind := DetectChallengeIn(signals)
	// A JavaScript challenge (Cloudflare's "Just a moment", Akamai's 202
	// page) passes by itself in a few seconds and replaces the page; the
	// pass cookie it earns is kept for later crawls (clearance.go).
	if kind != ChallengeNone && !partial && selfSolving(kind) && enoughLeft(ctx, challengeWaitLeft) &&
		awaitChallenge(ctx, page, main, signals.Host) {
		if html2, truncated2, err := pageHTML(page, bp.cfg.MaxHTMLBytes); err == nil {
			text = readPageText(page)
			statusCode, _, finalURL = main.get()
			result = &RenderResult{HTML: html2, StatusCode: statusCode, Title: text.Title, Truncated: truncated2, FinalURL: finalURL}
			signals = PageSignals{Status: statusCode, Title: text.Title, HTML: html2, Text: text.Text, TextLen: text.TextLen,
				Host: firstNonEmpty(extractHost(finalURL), host)}
			kind = DetectChallengeIn(signals)
		}
	}
	if kind != ChallengeNone {
		if host != "" {
			bp.limiter.Backoff(host, statusCode, 0)
		}
		return result, &ChallengeError{Kind: kind, URL: target, StatusCode: statusCode}
	}
	if host != "" && penaltyStatus(statusCode) {
		bp.limiter.Backoff(host, statusCode, 0)
	}

	return result, nil
}

// renderWithSession handles session-based rendering with page reuse.
func (bp *BrowserPool) renderWithSession(ctx context.Context, target string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error) {
	bp.mu.Lock()
	sess, exists := bp.sessions[opts.SessionID]
	bp.mu.Unlock()

	var page *rod.Page
	var fp Fingerprint
	if exists {
		bp.mu.Lock()
		sess.lastUsed = time.Now()
		bp.mu.Unlock()
		page = sess.page.Context(ctx)
		fp = sess.fp
	} else {
		bp.mu.Lock()
		if bp.cfg.MaxSessions > 0 && len(bp.sessions)+bp.sessionsPending >= bp.cfg.MaxSessions {
			bp.mu.Unlock()
			return nil, ErrTooManySessions
		}
		bp.sessionsPending++
		bp.mu.Unlock()
		created := false
		defer func() {
			bp.mu.Lock()
			bp.sessionsPending--
			bp.mu.Unlock()
		}()

		browser, err := bp.Acquire(ctx)
		if err != nil {
			return nil, fmt.Errorf("acquire browser: %w", err)
		}
		defer func() {
			if !created {
				bp.Release(browser)
			}
		}()

		// A session has a private context of its own, like a crawl: no
		// cookies or storage from an earlier session on this browser.
		inc, dispose, err := crawlContext(browser)
		if err != nil {
			return nil, fmt.Errorf("browser context: %w: %v", ErrCrawler, err)
		}
		p, err := bp.newPage(inc)
		if err != nil {
			dispose()
			return nil, fmt.Errorf("stealth page: %w: %v", ErrCrawler, err)
		}
		dismissDialogs(p)

		fp = bp.buildFingerprint(opts.SessionID)
		if err := bp.configurePage(p.Context(ctx), fp); err != nil {
			p.Close()
			dispose()
			return nil, fmt.Errorf("configure page: %w: %v", ErrCrawler, err)
		}

		bp.mu.Lock()
		if other, raced := bp.sessions[opts.SessionID]; raced {
			// Another request made this session meanwhile: use it, and give
			// this page and browser back.
			other.lastUsed = time.Now()
			bp.mu.Unlock()
			p.Close()
			dispose()
			page, fp = other.page.Context(ctx), other.fp
		} else {
			bp.sessions[opts.SessionID] = &session{
				page:     p,
				browser:  browser,
				lastUsed: time.Now(),
				fp:       fp,
				dispose:  dispose,
			}
			bp.mu.Unlock()
			created = true
			page = p.Context(ctx)
		}
	}

	if opts.TextMode {
		stop := enableTextMode(page)
		defer stop()
	}

	_ = fp
	referrer, err := bp.setRequestHeaders(page, headers)
	if err != nil {
		return nil, err
	}

	host := extractHost(target)
	var main *mainResponse
	if !opts.JSOnly {
		main = watchMainResponse(page)

		if err := navigate(page, target, referrer); err != nil {
			return nil, fmt.Errorf("navigate: %w", err)
		}

		if err := applyWaitBounded(page, opts.Wait, timeout, bp.cfg.StableWaitMax); err != nil {
			return nil, fmt.Errorf("wait: %w", err)
		}
	}

	if opts.RemoveOverlays {
		if _, err := page.Eval(overlayRemovalJS()); err != nil {
			log.Printf("overlay removal: %v (non-fatal)", err)
		}
	}

	if len(opts.JSCode) > 0 {
		executeJSCode(page, opts.JSCode)
	}

	if !opts.JSOnly {
		if opts.VirtualScroll != nil {
			if err := virtualScroll(page, opts.VirtualScroll); err != nil {
				log.Printf("virtualScroll: %v (non-fatal)", err)
			}
		} else if opts.Scroll {
			scrollPage(page, bp.cfg.ScrollBudget)
		}
	}

	html, truncated, err := pageHTML(page, bp.cfg.MaxHTMLBytes)
	if err != nil {
		return nil, fmt.Errorf("get html: %w", err)
	}

	text := readPageText(page)
	statusCode, finalURL := 0, ""
	if main != nil {
		statusCode, _, finalURL = main.get()
	}

	result := &RenderResult{
		HTML:       html,
		StatusCode: statusCode,
		Title:      text.Title,
		Truncated:  truncated,
		FinalURL:   finalURL,
	}

	if !opts.JSOnly {
		signals := PageSignals{Status: statusCode, Title: text.Title, HTML: html, Text: text.Text, TextLen: text.TextLen, Host: host}
		if kind := DetectChallengeIn(signals); kind != ChallengeNone {
			if host != "" {
				bp.limiter.Backoff(host, statusCode, 0)
			}
			return result, &ChallengeError{Kind: kind, URL: target, StatusCode: statusCode}
		}
		if host != "" && penaltyStatus(statusCode) {
			bp.limiter.Backoff(host, statusCode, 0)
		}
	}

	return result, nil
}

// Screenshot navigates to a URL and takes a screenshot.
func (bp *BrowserPool) Screenshot(ctx context.Context, target string, fullPage bool, opts PageOptions, timeout time.Duration, headers map[string]string) ([]byte, error) {
	if bp.cfg.RewritesEnabled {
		if u, err := url.Parse(target); err == nil {
			if rewritten, ok := rewriteFetchURL(u); ok {
				target = rewritten.String()
			}
		}
	}
	host := extractHost(target)
	if host != "" {
		release, err := bp.limiter.Acquire(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("rate limit acquire: %w", err)
		}
		defer release()
	}

	browser, err := bp.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("acquire browser: %w", err)
	}
	defer bp.Release(browser)

	crawl, dispose, err := crawlContext(browser)
	if err != nil {
		return nil, fmt.Errorf("browser context: %w: %v", ErrCrawler, err)
	}
	defer dispose()

	base, err := bp.newPage(crawl)
	if err != nil {
		return nil, fmt.Errorf("stealth page: %w: %v", ErrCrawler, err)
	}
	defer base.Close()
	dismissDialogs(base)
	defer watchRender(browser, base, timeout+renderGrace, target)()

	page := base.Context(ctx)

	fp := bp.buildFingerprint(opts.SessionID)
	if err := bp.configurePage(page, fp); err != nil {
		return nil, fmt.Errorf("configure page: %w: %v", ErrCrawler, err)
	}

	referrer, err := bp.setRequestHeaders(page, headers)
	if err != nil {
		return nil, err
	}

	if err := navigate(page, target, referrer); err != nil {
		return nil, fmt.Errorf("navigate: %w", err)
	}

	if err := applyWaitBounded(page, opts.Wait, timeout, bp.cfg.StableWaitMax); err != nil {
		return nil, fmt.Errorf("wait: %w", err)
	}

	if opts.RemoveOverlays {
		if _, err := page.Eval(overlayRemovalJS()); err != nil {
			log.Printf("screenshot overlay removal: %v (non-fatal)", err)
		}
	}

	if len(opts.JSCode) > 0 {
		executeJSCode(page, opts.JSCode)
	}

	if fullPage && opts.Scroll {
		scrollPage(page, bp.cfg.ScrollBudget)
	}

	if fullPage {
		data, err := page.Screenshot(true, &proto.PageCaptureScreenshot{
			Format:                proto.PageCaptureScreenshotFormatPng,
			CaptureBeyondViewport: true,
		})
		if err != nil {
			return nil, fmt.Errorf("screenshot: %w", err)
		}
		return data, nil
	}

	data, err := page.Screenshot(false, nil)
	if err != nil {
		return nil, fmt.Errorf("screenshot: %w", err)
	}
	return data, nil
}

// CloseSession explicitly closes and removes a session.
func (bp *BrowserPool) CloseSession(sessionID string) bool {
	bp.mu.Lock()
	sess, exists := bp.sessions[sessionID]
	if exists {
		delete(bp.sessions, sessionID)
	}
	bp.mu.Unlock()
	if !exists {
		return false
	}
	bp.end(sess)
	return true
}

// janitor periodically cleans expired sessions and evicts idle tiered browsers.
func (bp *BrowserPool) janitor() {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	checks := 0
	for range ticker.C {
		if bp.closed.Load() {
			return
		}
		bp.cleanExpiredSessions()
		bp.stopIdle()
		if checks++; checks%4 == 0 {
			bp.checkIdleBrowsers()
		}
	}
}

// stopIdle stops every browser once none has been used for IdleStop and no
// session holds one: Chrome takes memory, and starts again in a second or
// two when a page needs it.
func (bp *BrowserPool) stopIdle() {
	bp.mu.Lock()
	idle := bp.launched > 0 && bp.inUse == 0 && len(bp.sessions) == 0 && bp.sessionsPending == 0 &&
		bp.cfg.IdleStop > 0 && time.Since(bp.lastUsed) > bp.cfg.IdleStop && bp.replacing.Load() == 0
	bp.mu.Unlock()
	if !idle {
		return
	}
	stopped := 0
	for {
		select {
		case b, ok := <-bp.pool:
			if !ok {
				return
			}
			bp.closeBrowser(b)
			bp.mu.Lock()
			bp.launched--
			bp.mu.Unlock()
			stopped++
			continue
		default:
		}
		break
	}
	if stopped > 0 {
		log.Printf("browser pool: stopped %d idle browser(s)", stopped)
	}
}

func (bp *BrowserPool) cleanExpiredSessions() {
	bp.mu.Lock()
	var expired []*session
	for id, sess := range bp.sessions {
		if time.Since(sess.lastUsed) > 30*time.Minute {
			log.Printf("cleaning expired session: %s", id)
			expired = append(expired, sess)
			delete(bp.sessions, id)
		}
	}
	bp.mu.Unlock()
	for _, sess := range expired {
		bp.end(sess)
	}
}

// applyWait applies the specified wait strategy to the page.
// Supports: stable, load, networkidle, selector:<sel>, css:<sel>, js:<fn>,
// auto-detection of JS functions and CSS selectors.
func applyWait(page *rod.Page, wait string, timeout time.Duration) error {
	return applyWaitBounded(page, wait, timeout, defaultStableWaitMax)
}

// settled ends a "stable" or "load" wait: the page is taken as it is
// whenever the wait fails for any reason but the request's own deadline or
// cancel (its budget spent, or the browser failing to judge it, such as
// Chrome's "Object reference chain is too long" on very deep pages).
func settled(parent context.Context, err error, wait string) error {
	if err == nil || parent.Err() == nil {
		if err != nil {
			log.Printf("wait %s: %v (taking the page as it is)", wait, err)
		}
		return nil
	}
	return err
}

// waitAlias maps other tools' names for the waits ("domcontentloaded",
// "networkidle0") to ours, so they are not taken for a CSS selector that
// never matches.
func waitAlias(wait string) string {
	switch strings.ToLower(strings.TrimSpace(wait)) {
	case "domcontentloaded", "dom", "load", "loaded", "commit":
		return "load"
	case "networkidle", "networkidle0", "networkidle2", "idle":
		return "networkidle"
	case "", "stable", "settled":
		return "stable"
	}
	return wait
}

// applyWaitBounded is applyWait with the "stable" wait limited to stableMax:
// a page that keeps loading (a hanging image, a long-poll, beacons) or keeps
// changing (a ticking clock) is taken as it is once the budget is spent.
func applyWaitBounded(page *rod.Page, wait string, timeout, stableMax time.Duration) error {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if stableMax <= 0 {
		stableMax = defaultStableWaitMax
	}
	wait = waitAlias(wait)
	switch {
	case wait == "" || wait == "stable":
		parent := page.GetContext()
		ctx, cancel := context.WithTimeout(parent, stableMax)
		defer cancel()
		err := page.Context(ctx).WaitStable(300 * time.Millisecond)
		return settled(parent, err, "stable")
	case wait == "load":
		return settled(page.GetContext(), page.WaitLoad(), "load")
	case wait == "networkidle":
		waiter := page.WaitRequestIdle(500*time.Millisecond, nil, nil, nil)
		waiter()
		return nil
	case strings.HasPrefix(wait, "css:"):
		selector := strings.TrimPrefix(wait, "css:")
		_, err := page.Element(selector)
		return err
	case strings.HasPrefix(wait, "js:"):
		jsFn := strings.TrimPrefix(wait, "js:")
		return cspCompliantWait(page, jsFn, timeout)
	case strings.HasPrefix(wait, "selector:"):
		selector := strings.TrimPrefix(wait, "selector:")
		_, err := page.Element(selector)
		return err
	case strings.HasPrefix(wait, "()") || strings.HasPrefix(wait, "function"):
		return cspCompliantWait(page, wait, timeout)
	default:
		// Auto-detect: try as CSS selector first
		_, err := page.Element(wait)
		if err == nil {
			return nil
		}
		return fmt.Errorf("unknown wait strategy: %s", wait)
	}
}
