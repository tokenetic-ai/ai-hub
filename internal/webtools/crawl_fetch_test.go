package webtools

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

// stubRenderer is a browser for fetch_url's tests: it answers every page
// with html (or err) and counts the pages it was asked for.
type stubRenderer struct {
	html  string
	err   error
	asked atomic.Int32
	last  atomic.Value
}

func (s *stubRenderer) RenderWithRetry(ctx context.Context, target string, opts PageOptions, timeout time.Duration, headers map[string]string) (*RenderResult, error) {
	s.asked.Add(1)
	s.last.Store(target)
	if s.err != nil {
		return nil, s.err
	}
	return &RenderResult{HTML: s.html, StatusCode: 200, Title: "Rendered", FinalURL: target}, nil
}

// withBrowser gives r's fetcher a stub browser in mode.
func withBrowser(r *fetchRig, mode string, stub *stubRenderer) {
	r.f.crawler = &crawler{conf: config.CrawlerConf{Browser: config.CrawlBrowserConf{Enabled: true, Mode: mode, Timeout: config.Duration{Duration: 5 * time.Second}}}, render: stub}
}

const jsOnlyPage = `<!doctype html><html><head><title>App</title></head><body><div id="root"></div><script src="/app.js"></script></body></html>`

var renderedArticle = `<html><head><title>Rendered</title></head><body><article><h1>Rendered by the browser</h1>` + articleBody + `</article></body></html>`

func readOK(t *testing.T, r *fetchRig, u string) *fetchedPage {
	t.Helper()
	p, _, _, err := r.f.read(context.Background(), u, "")
	if err != nil {
		t.Fatalf("%s: %v", u, err)
	}
	return p
}

// TestFetchUsesNoBrowserByDefault: without the crawler a page that needs
// JavaScript fails as before; the browser is never asked.
func TestFetchUsesNoBrowserByDefault(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	srv, _ := r.serve(t, true, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, jsOnlyPage)
	})
	if r.f.browserOn() {
		t.Fatal("a browser without the crawler")
	}
	if _, _, _, err := r.f.read(context.Background(), srv.URL+"/", ""); err == nil || !strings.Contains(err.Error(), "JavaScript") {
		t.Fatalf("a JavaScript page without a browser: %v", err)
	}
	f := NewCrawlEngine(config.WebFetchConf{Enabled: true}, config.CrawlerConf{}, nil, nil)
	if f.crawler != nil || f.browserOn() {
		t.Fatal("an empty crawler section turned something on")
	}
}

// TestFetchEscalatesToTheBrowser: in auto mode a page that shows no text
// without JavaScript is read with the browser; an ordinary page isn't.
func TestFetchEscalatesToTheBrowser(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	stub := &stubRenderer{html: renderedArticle}
	withBrowser(r, "", stub)
	app, _ := r.serve(t, true, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, jsOnlyPage)
	})
	plain, _ := r.serve(t, true, htmlPage("Plain", articleBody))

	p := readOK(t, r, app.URL+"/")
	if p.Via != "browser" || !strings.Contains(p.text, "Rendered by the browser") || stub.asked.Load() != 1 {
		t.Fatalf("via %q, asked %d, text %.80q", p.Via, stub.asked.Load(), p.text)
	}
	p = readOK(t, r, plain.URL+"/")
	if p.Via != "html" || stub.asked.Load() != 1 {
		t.Fatalf("an ordinary page went to the browser (via %q, asked %d)", p.Via, stub.asked.Load())
	}
	// The model is told how the page was read.
	res := r.f.run(context.Background(), json.RawMessage(`{"url":"`+app.URL+`/x"}`), 16<<10)
	if res.Err != "" || !strings.Contains(res.Text, "Read with a web browser") {
		t.Fatalf("tool result: %q %q", res.Err, res.Text[:min(200, len(res.Text))])
	}
}

// TestFetchEscalatesOnABotCheck: a check that a browser may pass goes to the
// browser; when the browser is stopped too, the model reads both reasons.
func TestFetchEscalatesOnABotCheck(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	stub := &stubRenderer{err: &ChallengeError{Kind: ChallengeDataDome}}
	withBrowser(r, config.CrawlModeAuto, stub)
	srv, _ := r.serve(t, true, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `<html><head><title>Just a moment...</title></head><body><script src="https://challenges.cloudflare.com/x.js"></script></body></html>`)
	})
	_, _, _, err := r.f.read(context.Background(), srv.URL+"/", "")
	if err == nil || !strings.Contains(err.Error(), "also in a browser") || stub.asked.Load() != 1 {
		t.Fatalf("err %v, asked %d", err, stub.asked.Load())
	}
	// The 403 made the host wait before its next request (the penalty).
	r.f.pacer.mu.Lock()
	h := r.f.pacer.hosts["127.0.0.1"]
	penalized := h != nil && h.penalty.After(time.Now())
	r.f.pacer.mu.Unlock()
	if !penalized {
		t.Error("no penalty after a 403")
	}
}

// TestFetchWithoutChromeSaysSo: the browser is on but there is no Chrome.
func TestFetchWithoutChromeSaysSo(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	withBrowser(r, "", &stubRenderer{err: fmt.Errorf("acquire browser: %w: %w", ErrCrawler, ErrNoChrome)})
	srv, _ := r.serve(t, true, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, jsOnlyPage)
	})
	if _, _, _, err := r.f.read(context.Background(), srv.URL+"/", ""); err == nil || !strings.Contains(err.Error(), "install Google Chrome") {
		t.Fatalf("err %v", err)
	}
}

// TestFetchAlwaysModeUsesTheBrowserFirst: mode always renders every page;
// documents still go through plain HTTP (to Tika), and a missing browser
// falls back to plain HTTP.
func TestFetchAlwaysModeUsesTheBrowserFirst(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	stub := &stubRenderer{html: renderedArticle}
	withBrowser(r, config.CrawlModeAlways, stub)
	plain, hits := r.serve(t, true, htmlPage("Plain", articleBody))
	if p := readOK(t, r, plain.URL+"/a"); p.Via != "browser" || hits.Load() != 0 {
		t.Fatalf("via %q, plain hits %d", p.Via, hits.Load())
	}
	stub.err = &DocumentError{URL: plain.URL + "/b", ContentType: "application/pdf"}
	if p := readOK(t, r, plain.URL+"/b"); p.Via != "html" || hits.Load() != 1 {
		t.Fatalf("a document: via %q, plain hits %d", p.Via, hits.Load())
	}
	stub.err = fmt.Errorf("acquire browser: %w: %w", ErrCrawler, ErrNoChrome)
	if p := readOK(t, r, plain.URL+"/c"); p.Via != "html" {
		t.Fatalf("no browser: via %q", p.Via)
	}
}

// TestFetchRewritesCanBeTurnedOff: crawler.url_rewrites off reads Reddit's
// page itself.
func TestFetchRewritesCanBeTurnedOff(t *testing.T) {
	f := NewCrawlEngine(config.WebFetchConf{Enabled: true}, config.CrawlerConf{URLRewrites: new(bool)}, nil, nil)
	if !f.noRewrites {
		t.Fatal("url_rewrites: false wasn't kept")
	}
	if f := NewCrawlEngine(config.WebFetchConf{Enabled: true}, config.CrawlerConf{}, nil, nil); f.noRewrites {
		t.Fatal("rewrites are off by default")
	}
}

// TestCrawlEngineSettings: the shared settings reach the fetcher.
func TestCrawlEngineSettings(t *testing.T) {
	cr := config.CrawlerConf{HostRPS: 2, HostBurst: 3, HostInflight: 4, CacheTTL: config.Duration{Duration: time.Hour},
		MaxExtractBytes: 1 << 20, MaxContentBytes: 512 << 10}
	f := NewCrawlEngine(config.WebFetchConf{Enabled: true}, cr, nil, nil)
	if f.pacer.interval != 500*time.Millisecond || f.pacer.burst != 3 || f.pacer.inFlight != 4 || f.cache.ttl != time.Hour ||
		f.maxExtract != 1<<20 || f.maxContent != 512<<10 {
		t.Fatalf("%v %d %d %v %d %d", f.pacer.interval, f.pacer.burst, f.pacer.inFlight, f.cache.ttl, f.maxExtract, f.maxContent)
	}
	if f.toolOff {
		t.Fatal("the tool is off with page reading on")
	}
	f = NewCrawlEngine(config.WebFetchConf{}, config.CrawlerConf{Browser: config.CrawlBrowserConf{Enabled: true, ChromePath: "/nonexistent"}, API: config.CrawlAPIConf{Enabled: true}}, nil, nil)
	defer f.Close()
	if !f.toolOff || !f.browserOn() {
		t.Fatalf("API only: toolOff %v, browser %v", f.toolOff, f.browserOn())
	}
	if (WebFetchSource{F: f}).Tools(tools.ToolCtx{Admin: true, Prefs: map[string]any{"fetch": true}}) != nil {
		t.Fatal("fetch_url offered with page reading off")
	}
	if NewCrawlEngine(config.WebFetchConf{}, config.CrawlerConf{}, nil, nil) != nil {
		t.Fatal("an engine with nothing on")
	}
}

// TestFetchFromASiteAPI: a DOI link is answered from OpenAlex when the site
// APIs are on, without opening the publisher's page.
func TestFetchFromASiteAPI(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"title":"Battery recycling at scale","doi":"https://doi.org/10.1234/abc","publication_year":2024,
			"authorships":[{"author":{"display_name":"A. Author"}}],"primary_location":{"source":{"display_name":"Journal of Tests"}},
			"abstract_inverted_index":{"Recycling":[0],"recovers":[1],"lithium":[2],"from":[3],"spent":[4],"cells.":[5]}}`)
	}))
	t.Cleanup(api.Close)
	sites := newSiteFetcher(crawlCfg{SiteAPIs: true}, nil)
	sites.openalexBase, sites.crossrefBase, sites.s2Base = api.URL, api.URL, api.URL
	r.f.crawler = &crawler{sites: sites}
	p := readOK(t, r, "https://doi.org/10.1234/abc")
	if p.Via != "site-api" || !strings.Contains(p.text, "Battery recycling") || !strings.Contains(p.text, "lithium") {
		t.Fatalf("via %q text %q", p.Via, p.text)
	}
}

// TestDoHLookup resolves through a DNS-over-HTTPS server's JSON answers.
func TestDoHLookup(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept") != "application/dns-json" {
			http.Error(w, "accept", 400)
			return
		}
		name, typ := r.URL.Query().Get("name"), r.URL.Query().Get("type")
		switch {
		case name == "nx.example":
			fmt.Fprint(w, `{"Status":3}`)
		case typ == "A":
			fmt.Fprint(w, `{"Status":0,"Answer":[{"type":5,"data":"cdn.example."},{"type":1,"data":"93.184.216.34"}]}`)
		default:
			fmt.Fprint(w, `{"Status":0,"Answer":[{"type":28,"data":"2606:2800:220:1:248:1893:25c8:1946"}]}`)
		}
	}))
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Transport.(*http.Transport).TLSClientConfig = &tls.Config{RootCAs: client.Transport.(*http.Transport).TLSClientConfig.RootCAs}
	look := newDoHLookupWith(srv.URL, client)
	addrs, err := look(context.Background(), "www.example.")
	if err != nil || len(addrs) != 2 {
		t.Fatalf("%v %v", addrs, err)
	}
	if _, err := look(context.Background(), "nx.example"); err == nil {
		t.Fatal("NXDOMAIN resolved")
	} else if dns := (*net.DNSError)(nil); !errors.As(err, &dns) || !dns.IsNotFound {
		t.Fatalf("NXDOMAIN: %v", err)
	}
}

// TestFetchURLReadsAJavaScriptPageInChrome, end to end with a real browser:
// a page whose text a script writes is read; the same page's requests to a
// private server never get there; closing leaves no Chrome and no profile.
func TestFetchURLReadsAJavaScriptPageInChrome(t *testing.T) {
	bin := needChrome(t)
	var privateHits atomic.Int32
	private := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		privateHits.Add(1)
		w.Write([]byte("secret"))
	}))
	t.Cleanup(private.Close)
	page := `<!doctype html><html><head><title>Script page</title></head><body><div id="app"></div>
<img src="` + private.URL + `/pixel.png">
<script>
fetch("` + private.URL + `/api").catch(() => {});
document.getElementById("app").innerHTML = "<article><h1>Written by a script</h1>` + strings.ReplaceAll(articleBody, `"`, `\"`) + `</article>";
</script></body></html>`
	public := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, page)
	}))
	t.Cleanup(public.Close)

	f := NewCrawlEngine(config.WebFetchConf{Enabled: true, Timeout: config.Duration{Duration: 10 * time.Second}},
		config.CrawlerConf{Browser: config.CrawlBrowserConf{Enabled: true, ChromePath: bin, Timeout: config.Duration{Duration: 30 * time.Second}}}, nil, nil)
	f.crawler.pool.cfg.ProfileDir = t.TempDir()
	f.crawler.pool.cfg.ChromeSandbox = os.Getenv("AIHUB_CHROME_NO_SANDBOX") != "1"
	publicPort := netip.MustParseAddrPort(public.Listener.Addr().String())
	f.Guard.TestPublic = func(ap netip.AddrPort) bool { return ap == publicPort }

	p, _, _, err := f.read(context.Background(), public.URL+"/", "")
	if err != nil {
		f.Close()
		t.Fatal(err)
	}
	if p.Via != "browser" || !strings.Contains(p.text, "Written by a script") {
		t.Errorf("via %q, text %.120q", p.Via, p.text)
	}
	pids := f.crawler.pool.browserPIDs()
	profiles, _ := os.ReadDir(f.crawler.pool.cfg.ProfileDir)
	if len(pids) != 1 || len(profiles) != 1 {
		t.Errorf("pids %v, profiles %d", pids, len(profiles))
	}
	// No DevTools port: Chrome is driven over its pipes only.
	if lsof, err := exec.LookPath("lsof"); err == nil {
		for _, pid := range pids {
			out, _ := exec.Command(lsof, "-nP", "-a", "-p", strconv.Itoa(pid), "-iTCP", "-sTCP:LISTEN").Output()
			if strings.Contains(string(out), "LISTEN") {
				t.Errorf("Chrome %d listens on a TCP port:\n%s", pid, out)
			}
		}
	}
	time.Sleep(300 * time.Millisecond)
	if n := privateHits.Load(); n != 0 {
		t.Errorf("the page reached the private server %d times", n)
	}
	f.Close()
	time.Sleep(500 * time.Millisecond)
	for _, pid := range pids {
		if syscall.Kill(pid, 0) == nil {
			t.Errorf("Chrome %d still runs after Close", pid)
		}
	}
	if profiles, _ := os.ReadDir(f.crawler.pool.cfg.ProfileDir); len(profiles) != 0 {
		t.Errorf("%d profile folders left", len(profiles))
	}
}

// TestSiteAPIsGoOnlyToTheirHosts: an API answer that redirects elsewhere (or
// a caption link to another host) isn't followed.
func TestSiteAPIsGoOnlyToTheirHosts(t *testing.T) {
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere.Add(1) }))
	t.Cleanup(other.Close)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, strings.Replace(other.URL, "127.0.0.1", "localhost", 1)+"/x", http.StatusFound)
	}))
	t.Cleanup(api.Close)
	sites := newSiteFetcher(crawlCfg{SiteAPIs: true}, nil)
	sites.openalexBase, sites.crossrefBase, sites.s2Base = api.URL, api.URL, api.URL
	var out map[string]any
	if _, err := sites.getJSON(context.Background(), api.URL+"/works/x", &out); err == nil {
		t.Fatal("a redirect to another host was followed")
	}
	if elsewhere.Load() != 0 {
		t.Fatalf("the other host was reached %d times", elsewhere.Load())
	}
}

// TestSiteAPIErrorsHideTheKeys: a failed call's error (which is logged)
// doesn't carry the API key from its query.
func TestSiteAPIErrorsHideTheKeys(t *testing.T) {
	sites := newSiteFetcher(crawlCfg{SiteAPIs: true, OpenAlexKey: "secret-key-123"}, nil)
	sites.openalexBase = "http://127.0.0.1:1" // nothing listens there
	var out map[string]any
	_, err := sites.getJSON(context.Background(), sites.openalexBase+"/works/x?api_key=secret-key-123", &out)
	if err == nil || strings.Contains(err.Error(), "secret-key-123") {
		t.Fatalf("error: %v", err)
	}
}
