package webtools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

func isolationSite(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/set", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		http.SetCookie(w, &http.Cookie{Name: "server", Value: "server-cookie-1", Path: "/", MaxAge: 3600})
		fmt.Fprint(w, `<html><body><p id="out">set</p><script>
document.cookie = "secret=leaked-token-123; max-age=3600; path=/";
localStorage.setItem("ls", "priv-data-456");
window.open("/popup");
</script></body></html>`)
	})
	mux.HandleFunc("/popup", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body>popup</body></html>`)
	})
	mux.HandleFunc("/read", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><body><pre id="id">server saw: %s</pre><script>
document.getElementById("id").textContent += " | cookie=" + document.cookie + " | ls=" + localStorage.getItem("ls");
</script></body></html>`, r.Header.Get("Cookie"))
	})
	mux.HandleFunc("/huge", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body><div id="h"></div><script>
const p = "<p>" + "x".repeat(990) + "</p>";
document.getElementById("h").innerHTML = p.repeat(12000);
</script><p>TAILMARKER</p></body></html>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// Two crawls on the same pooled browser share nothing: cookies, storage and
// popups of the first are gone for the second.
func TestFixCrawlsDoNotShareState(t *testing.T) {
	pool := fixesPool(t, nil)
	site := isolationSite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := pool.Render(ctx, site.URL+"/set", PageOptions{Wait: "load"}, 15*time.Second, nil); err != nil {
		t.Fatalf("first crawl: %v", err)
	}
	r, err := pool.Render(ctx, site.URL+"/read", PageOptions{Wait: "load"}, 15*time.Second, nil)
	if err != nil {
		t.Fatalf("second crawl: %v", err)
	}
	got := extractPre(r.HTML)
	for _, leak := range []string{"leaked-token-123", "priv-data-456", "server-cookie-1"} {
		if strings.Contains(got, leak) {
			t.Fatalf("the second crawl saw the first one's state: %s", got)
		}
	}
	if !strings.Contains(got, "ls=null") {
		t.Fatalf("unexpected page: %s", got)
	}

	// No tab is left behind: not the crawls' own, not the popup.
	b, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Release(b)
	targets, err := proto.TargetGetTargets{}.Call(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, ti := range targets.TargetInfos {
		if ti.Type == proto.TargetTargetInfoTypePage && strings.HasPrefix(ti.URL, site.URL) {
			t.Fatalf("a tab of a finished crawl is still open: %s", ti.URL)
		}
	}
}

// A certificate that does not verify fails the crawl, unless
// IGNORE_TLS_ERRORS is set.
func TestFixBadCertificateIsATargetError(t *testing.T) {
	site := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><body><p>behind a self-signed certificate</p></body></html>`)
	}))
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	pool := fixesPool(t, nil)
	r, err := pool.Render(ctx, site.URL+"/", PageOptions{Wait: "load"}, 10*time.Second, nil)
	if err == nil && strings.Contains(r.HTML, "self-signed") {
		t.Fatal("a page behind an unverified certificate was returned")
	}

	lax := fixesPool(t, func(c *crawlCfg) { c.IgnoreTLSErrors = true })
	r, err = lax.Render(ctx, site.URL+"/", PageOptions{Wait: "load"}, 10*time.Second, nil)
	if err != nil || !strings.Contains(r.HTML, "self-signed") {
		t.Fatalf("IGNORE_TLS_ERRORS=true: %v", err)
	}
}

// The page's HTML is cut in the browser at MAX_HTML_BYTES.
func TestFixHugeDOMIsCut(t *testing.T) {
	pool := fixesPool(t, func(c *crawlCfg) { c.MaxHTMLBytes = 1 << 20 })
	site := isolationSite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	r, err := pool.Render(ctx, site.URL+"/huge", PageOptions{Wait: "load"}, 15*time.Second, nil)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if len(r.HTML) > 1<<20 || !r.Truncated {
		t.Fatalf("HTML %d bytes (truncated %v), want at most %d and marked", len(r.HTML), r.Truncated, 1<<20)
	}
	if strings.Contains(r.HTML, "TAILMARKER") {
		t.Fatal("HTML past the cap was read")
	}
}
