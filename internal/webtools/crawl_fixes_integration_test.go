package webtools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func fixesPool(t *testing.T, mutate func(*crawlCfg)) *BrowserPool {
	t.Helper()
	skipIfNoChrome(t)
	cfg := crawlCfg{
		BrowserPoolSize: 1,
		DefaultTimeout:  30 * time.Second,
		MaxTimeout:      60 * time.Second,
		ChromeVersion:   "144.0.0.0",
		StableWaitMax:   4 * time.Second,
		ScrollBudget:    2 * time.Second,
	}
	if mutate != nil {
		mutate(&cfg)
	}
	pool := newTestBrowserPool(t, cfg)
	t.Cleanup(func() { pool.Close() })
	return pool
}

const article = `<article><h1>Battery recycling</h1>
<p>Hydrometallurgical recycling recovers lithium, cobalt and nickel from spent cells with high yields.</p>
<p>Pyrometallurgy smelts the cells and loses lithium to the slag unless it is recovered afterwards.</p>
<p>Direct recycling keeps the cathode structure and needs the least energy of the three routes.</p></article>`

func fixesSite(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	page := func(body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprintf(w, "<!DOCTYPE html><html><head><title>T</title></head><body>%s</body></html>", body)
		}
	}
	mux.HandleFunc("/simple", page(article))
	mux.HandleFunc("/tall", page(article+`<div style="height:300000px"></div><p>end</p>`))
	mux.HandleFunc("/alert-on-scroll", page(article+`<div style="height:100000px"></div>
<script>window.addEventListener('scroll', () => alert('scrolled'), {once: true});</script>`))
	mux.HandleFunc("/busy", page(article+`<div style="height:100000px"></div>
<script>setTimeout(() => { const end = Date.now() + 60000; while (Date.now() < end) {} }, 300);</script>`))
	mux.HandleFunc("/ticking", page(article+`<div id="clock"></div><img src="/hang">
<script>setInterval(() => { document.getElementById('clock').textContent = Date.now(); }, 100);</script>`))
	mux.HandleFunc("/hang", func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	mux.HandleFunc("/never-loads", page(article+`<script src="/hang"></script>`))
	mux.HandleFunc("/challenge", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<html><head><title>Just a moment...</title></head><body>Checking your browser</body></html>`)
	})
	mux.HandleFunc("/identity", page(`<pre id="id"></pre><script>
(async () => {
  const d = navigator.userAgentData;
  const he = d ? await d.getHighEntropyValues(["fullVersionList"]) : {};
  document.getElementById('id').textContent = JSON.stringify({
    ua: navigator.userAgent, platform: navigator.platform,
    brands: d ? d.brands.map(b => b.brand + "/" + b.version) : [],
    full: (he.fullVersionList || []).map(b => b.brand + "/" + b.version),
    plugins: Object.prototype.toString.call(navigator.plugins),
    framed: window.outerHeight > window.innerHeight,
    webdriver: navigator.webdriver,
  });
})();</script>`))
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func renderWithin(t *testing.T, limit time.Duration, fn func() (*RenderResult, error)) (*RenderResult, error, time.Duration) {
	t.Helper()
	type out struct {
		r   *RenderResult
		err error
	}
	ch := make(chan out, 1)
	start := time.Now()
	go func() {
		r, err := fn()
		ch <- out{r, err}
	}()
	select {
	case o := <-ch:
		return o.r, o.err, time.Since(start)
	case <-time.After(limit):
		t.Fatalf("render still running after %v", limit)
		return nil, nil, limit
	}
}

func TestFixScrollStaysWithinBudget(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	r, err, took := renderWithin(t, 40*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/tall", PageOptions{Wait: "load", Scroll: true}, 20*time.Second, nil)
	})
	if err != nil {
		t.Fatal(err)
	}
	if took > 8*time.Second {
		t.Fatalf("a 300,000 px page took %v with a 2 s scroll budget", took)
	}
	if !strings.Contains(r.HTML, "Hydrometallurgical") {
		t.Fatal("content missing")
	}
}

func TestFixDialogDuringScrollDoesNotWedge(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()

	r, err, took := renderWithin(t, 30*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/alert-on-scroll", PageOptions{Wait: "load", Scroll: true}, 8*time.Second, nil)
	})
	if err != nil || !strings.Contains(r.HTML, "Hydrometallurgical") {
		t.Fatalf("a page whose scroll opens an alert: err %v", err)
	}
	if took > 6*time.Second {
		t.Fatalf("the alert held the crawl %v (deadline 8 s): dialogs must be dismissed at once", took)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel2()
	if _, err, _ := renderWithin(t, 30*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx2, site.URL+"/simple", PageOptions{Wait: "load"}, 10*time.Second, nil)
	}); err != nil {
		t.Fatalf("the browser was not given back after an alert during the scroll: %v", err)
	}
}

func TestFixBusyPageGivesTheBrowserBack(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Second)
	defer cancel()

	_, _, took := renderWithin(t, 30*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/busy", PageOptions{Wait: "load", Scroll: true}, 6*time.Second, nil)
	})
	if took > 12*time.Second {
		t.Fatalf("a page that blocks its renderer held the crawl %v past a 6 s deadline", took)
	}

	ctx2, cancel2 := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel2()
	if _, err, _ := renderWithin(t, 30*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx2, site.URL+"/simple", PageOptions{Wait: "load"}, 15*time.Second, nil)
	}); err != nil {
		t.Fatalf("the browser was not usable after a busy page: %v", err)
	}
}

func TestFixStableWaitIsBounded(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	r, err, took := renderWithin(t, 40*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/ticking", PageOptions{Wait: "stable"}, 15*time.Second, nil)
	})
	if err != nil {
		t.Fatalf("a page with a ticking clock and a hanging image: %v", err)
	}
	if took > 8*time.Second || !strings.Contains(r.HTML, "Hydrometallurgical") {
		t.Fatalf("took %v, content present %v; want the page within the 4 s stable budget", took, strings.Contains(r.HTML, "Hydrometallurgical"))
	}
}

func TestFixDeadlineStillReturnsThePage(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, func(c *crawlCfg) { c.StableWaitMax = 30 * time.Second })
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	r, err, took := renderWithin(t, 30*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/ticking", PageOptions{Wait: "stable"}, 3*time.Second, nil)
	})
	if err != nil {
		t.Fatalf("a page that never settles gave an error at the deadline instead of what rendered: %v", err)
	}
	if !strings.Contains(r.HTML, "Hydrometallurgical") || took > 8*time.Second {
		t.Fatalf("took %v, content present %v", took, strings.Contains(r.HTML, "Hydrometallurgical"))
	}
}

func TestFixNoHeadersInjectedIntoSubrequests(t *testing.T) {
	skipIfNoChrome(t)
	var preflights, gets atomic.Int32
	var accept, apiReferer atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		if r.Method == http.MethodOptions {
			preflights.Add(1)
			w.Header().Set("Access-Control-Allow-Headers", "*")
			return
		}
		gets.Add(1)
		accept.Store(r.Header.Get("Accept"))
		apiReferer.Store(r.Header.Get("Referer"))
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"v":"api-data-42"}`)
	}))
	defer api.Close()
	var pageReferer atomic.Value
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		pageReferer.Store(r.Header.Get("Referer"))
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><body><p id="out">waiting</p><script>
fetch(%q + "/data", {headers: {"Accept": "application/json"}}).then(r => r.json()).then(j => { document.getElementById("out").textContent = j.v; });
</script></body></html>`, api.URL)
	}))
	defer origin.Close()

	pool := fixesPool(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, origin.URL+"/", PageOptions{Wait: "js:() => document.getElementById('out').textContent !== 'waiting'"}, 15*time.Second,
		map[string]string{"Referer": "http://ref.example/search?q=x"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.HTML, "api-data-42") {
		t.Fatalf("the page's own API call failed (preflights %d, gets %d)", preflights.Load(), gets.Load())
	}
	if preflights.Load() != 0 {
		t.Fatalf("a simple fetch was preflighted %d times: headers were added to it", preflights.Load())
	}
	if a, _ := accept.Load().(string); a != "application/json" {
		t.Fatalf("the fetch's Accept arrived as %q", a)
	}
	// The Referer is the navigation's, under Chrome's default policy
	// (strict-origin-when-cross-origin): another site gets the origin only,
	// as after a click on a search result.
	if ref, _ := pageReferer.Load().(string); ref != "http://ref.example/" {
		t.Fatalf("navigation Referer %q, want the origin http://ref.example/", ref)
	}
	if ref, _ := apiReferer.Load().(string); strings.Contains(ref, "ref.example") {
		t.Fatalf("the caller's Referer leaked into a subrequest: %q", ref)
	}
}

func TestFixLoopbackGoesThroughTheProxy(t *testing.T) {
	skipIfNoChrome(t)
	var direct atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		direct.Add(1)
		w.Write([]byte("pixel"))
	}))
	defer target.Close()

	var mu sync.Mutex
	var proxied []string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Host == "page.test" {
			http.Redirect(w, r, target.URL+"/landing", http.StatusFound)
			return
		}
		mu.Lock()
		proxied = append(proxied, r.Method+" "+r.URL.Host)
		mu.Unlock()
		http.Error(w, "refused by the egress proxy", http.StatusForbidden)
	}))
	defer proxy.Close()

	pool := fixesPool(t, func(c *crawlCfg) { c.ProxyURL = proxy.URL })
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	_, _ = pool.Render(ctx, "http://page.test/", PageOptions{Wait: "load"}, 15*time.Second, nil)
	time.Sleep(300 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if direct.Load() != 0 {
		t.Fatalf("a redirect to a loopback address was followed directly, past the proxy (%d requests)", direct.Load())
	}
	sawLoopback := false
	for _, p := range proxied {
		if strings.Contains(p, "127.0.0.1") {
			sawLoopback = true
		}
	}
	if !sawLoopback {
		t.Fatalf("the loopback request never reached the proxy; proxied: %v", proxied)
	}
}

func TestFixSoftRetryDoesNotPinTheBrowser(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, func(c *crawlCfg) { c.SoftRetry = true })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, err := pool.RenderWithRetry(ctx, site.URL+"/challenge", PageOptions{Wait: "load"}, 20*time.Second, nil)
	var chErr *ChallengeError
	if !errors.As(err, &chErr) {
		t.Fatalf("expected a challenge, got %v", err)
	}

	// Another host name for the same server: the per-host penalty after the
	// 403 does not apply to it, so only a pinned browser can make this wait.
	other := strings.Replace(site.URL, "127.0.0.1", "localhost", 1)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel2()
	if _, err := pool.Render(ctx2, other+"/simple", PageOptions{Wait: "load"}, 8*time.Second, nil); err != nil {
		t.Fatalf("the only browser stayed pinned by the soft retry: %v", err)
	}
	pool.mu.Lock()
	n := len(pool.sessions)
	pool.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d sessions left behind", n)
	}
}

func TestFixSessionCap(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, func(c *crawlCfg) { c.BrowserPoolSize = 2; c.MaxSessions = 1 })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if _, err := pool.Render(ctx, site.URL+"/simple", PageOptions{Wait: "load", SessionID: "a"}, 20*time.Second, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Render(ctx, site.URL+"/simple", PageOptions{Wait: "load", SessionID: "b"}, 20*time.Second, nil); !errors.Is(err, ErrTooManySessions) {
		t.Fatalf("a second session over a cap of 1: %v", err)
	}
	if _, err := pool.Render(ctx, site.URL+"/simple", PageOptions{Wait: "load"}, 20*time.Second, nil); err != nil {
		t.Fatalf("a normal crawl next to a session: %v", err)
	}
}

func extractPre(html string) string {
	i := strings.Index(html, `<pre id="id">`)
	if i < 0 {
		return html
	}
	j := strings.Index(html[i:], "</pre>")
	if j < 0 {
		return html[i:]
	}
	return html[i : i+j]
}

// TestFixDeadBrowserIsReplaced (AI Hub's version: browsers start on demand,
// so one is started first).
func TestFixDeadBrowserIsReplaced(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if _, err := pool.Render(ctx, site.URL+"/simple", PageOptions{Wait: "load"}, 30*time.Second, nil); err != nil {
		t.Fatal(err)
	}
	pids := pool.browserPIDs()
	if len(pids) != 1 {
		t.Fatalf("pids %v", pids)
	}
	if err := syscall.Kill(pids[0], syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	time.Sleep(500 * time.Millisecond)
	if _, err, _ := renderWithin(t, 60*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/simple", PageOptions{Wait: "load"}, 30*time.Second, nil)
	}); err != nil {
		t.Fatalf("a crawl after the browser died: %v", err)
	}
	if pool.Alive() != 1 {
		t.Fatalf("alive %d after the replacement, want 1", pool.Alive())
	}
}

// TestPlainBrowserSaysWhatItIs: without the "regular browser" setting nothing pretends: the User-Agent
// says HeadlessChrome and navigator.webdriver is true.
func TestPlainBrowserSaysWhatItIs(t *testing.T) {
	site := fixesSite(t)
	var acceptLanguage atomic.Value
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		acceptLanguage.Store(r.Header.Get("Accept-Language"))
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, "<html><body>ok</body></html>")
	}))
	defer echo.Close()
	pool := fixesPool(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, site.URL+"/identity", PageOptions{Wait: "js:() => document.getElementById('id').textContent.length > 0"}, 15*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Render(ctx, echo.URL+"/", PageOptions{Wait: "load"}, 15*time.Second, nil); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"HeadlessChrome", `"webdriver":true`} {
		if !strings.Contains(r.HTML, want) {
			t.Errorf("identity page lacks %q:\n%s", want, extractPre(r.HTML))
		}
	}
	if al, _ := acceptLanguage.Load().(string); !strings.HasPrefix(al, "en-US") {
		t.Errorf("Accept-Language %q, want en-US first", al)
	}
}

// TestRegularBrowserHidesAutomation: with the setting on, the browser
// hides automation: no HeadlessChrome, navigator.webdriver false.
func TestRegularBrowserHidesAutomation(t *testing.T) {
	site := fixesSite(t)
	pool := fixesPool(t, func(c *crawlCfg) { c.Stealth, c.RotateFingerprint = true, true })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, site.URL+"/identity", PageOptions{Wait: "js:() => document.getElementById('id').textContent.length > 0"}, 15*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(r.HTML, "HeadlessChrome") || !strings.Contains(r.HTML, `"webdriver":false`) {
		t.Errorf("the regular browser shows automation:\n%s", extractPre(r.HTML))
	}
}
