package webtools

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

func qualitySite(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/with-missing-iframe", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Main page</title></head><body>`+article+`<iframe src="/missing"></iframe></body></html>`)
	})
	mux.HandleFunc("/missing", http.NotFound)
	mux.HandleFunc("/paper", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		w.Write([]byte("%PDF-1.4\n%fake\n1 0 obj<<>>endobj\ntrailer<<>>\n%%EOF\n"))
	})
	mux.HandleFunc("/blank", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprintf(w, `<html><head><title>%s</title></head><body><iframe src="about:blank" style="width:400px;height:300px"></iframe></body></html>`, r.Host)
	})
	mux.HandleFunc("/turnstile-article", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Battery recycling</title></head><body>`+strings.Repeat(article, 6)+
			`<form class="comments"><div class="cf-turnstile"></div><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script></form></body></html>`)
	})
	mux.HandleFunc("/deep", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Deep</title></head><body>`+article+`<div id="d"></div><script>
let n = document.getElementById("d");
for (let i = 0; i < 1000; i++) { const c = document.createElement("div"); n.appendChild(c); n = c; }
n.textContent = "bottom";
</script></body></html>`)
	})
	mux.HandleFunc("/tracked", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Tracked</title><script src="https://www.google-analytics.com/analytics.js"></script></head><body>`+article+`</body></html>`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

func TestFixIframeStatusIsNotThePagesStatus(t *testing.T) {
	pool := fixesPool(t, nil)
	site := qualitySite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, site.URL+"/with-missing-iframe", PageOptions{Wait: "load"}, 15*time.Second, nil)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if r.StatusCode != 200 {
		t.Fatalf("status %d from an iframe, want the page's 200", r.StatusCode)
	}
}

func TestFixPDFWithoutExtensionIsADocument(t *testing.T) {
	pool := fixesPool(t, nil)
	site := qualitySite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err, took := renderWithin(t, 20*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/paper", PageOptions{Wait: "stable"}, 15*time.Second, nil)
	})
	var doc *DocumentError
	if !errors.As(err, &doc) || doc.ContentType != "application/pdf" || !strings.HasSuffix(doc.URL, "/paper") {
		t.Fatalf("got %v, want a DocumentError for the PDF", err)
	}
	if took > 8*time.Second {
		t.Fatalf("a PDF took %v to be recognised", took)
	}
}

func TestFixBlankBlockPageIsDetected(t *testing.T) {
	pool := fixesPool(t, nil)
	site := qualitySite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := pool.Render(ctx, site.URL+"/blank", PageOptions{Wait: "load"}, 15*time.Second, nil)
	var ch *ChallengeError
	if !errors.As(err, &ch) || ch.Kind != ChallengeBlocked {
		t.Fatalf("got %v, want a blocked challenge for a page titled with its host and no text", err)
	}
}

func TestFixArticleWithTurnstileFormIsContent(t *testing.T) {
	pool := fixesPool(t, nil)
	site := qualitySite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, site.URL+"/turnstile-article", PageOptions{Wait: "load"}, 15*time.Second, nil)
	if err != nil || !strings.Contains(r.HTML, "Hydrometallurgical") {
		t.Fatalf("an article with a Turnstile comment form was refused: %v", err)
	}
}

func TestFixDeepPageStillReturns(t *testing.T) {
	pool := fixesPool(t, nil)
	site := qualitySite(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err, took := renderWithin(t, 25*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/deep", PageOptions{Wait: "stable"}, 20*time.Second, nil)
	})
	if err != nil || !strings.Contains(r.HTML, "Hydrometallurgical") {
		t.Fatalf("a very deep page failed after %v: %v", took, err)
	}
	if took > 12*time.Second {
		t.Fatalf("a very deep page took %v", took)
	}
}

func TestFixTrackersAreBlocked(t *testing.T) {
	pool := fixesPool(t, nil)
	site := qualitySite(t)
	b, err := pool.Acquire(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Release(b)
	page, err := b.Page(proto.TargetCreateTarget{})
	if err != nil {
		t.Fatal(err)
	}
	defer page.Close()
	blocked := make(chan string, 4)
	go page.EachEvent(func(e *proto.NetworkLoadingFailed) {
		if e.BlockedReason != "" {
			blocked <- string(e.BlockedReason)
		}
	})()
	blockTrackers(page)
	if err := page.Navigate(site.URL + "/tracked"); err != nil {
		t.Fatal(err)
	}
	select {
	case reason := <-blocked:
		if reason != string(proto.NetworkBlockedReasonInspector) {
			t.Fatalf("tracker blocked for %q, want by the inspector (our list)", reason)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the analytics script was not blocked")
	}
}

func TestFixOverlayRemovalKeepsTheArticle(t *testing.T) {
	pool := fixesPool(t, nil)
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Right to be forgotten</title></head><body>
<div class="gdpr-site-content" style="position:absolute;z-index:1000;top:0;left:0;width:100%;height:100%">`+strings.Repeat(article, 8)+`</div>
<div class="cookie-banner" style="position:fixed;bottom:0;z-index:99999;width:100%;height:80%;background:rgba(0,0,0,0.5)">We use cookies. <button class="accept">Accept</button></div>
</body></html>`)
	})
	site := httptest.NewServer(mux)
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, site.URL+"/", PageOptions{Wait: "load", RemoveOverlays: true}, 15*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.HTML, "Hydrometallurgical") {
		t.Fatal("overlay removal deleted the article")
	}
	if strings.Contains(r.HTML, "We use cookies") {
		t.Fatal("the cookie banner was left")
	}
}

// A bot-protection pass cookie from one crawl reaches the next crawl of the
// site; any other cookie does not.
func TestFixPassCookiesCarryOver(t *testing.T) {
	pool := fixesPool(t, nil)
	seen := make(chan string, 4)
	mux := http.NewServeMux()
	mux.HandleFunc("/favicon.ico", http.NotFound)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		seen <- r.Header.Get("Cookie")
		http.SetCookie(w, &http.Cookie{Name: "cf_clearance", Value: "passed", Path: "/", MaxAge: 3600})
		http.SetCookie(w, &http.Cookie{Name: "session", Value: "user-1", Path: "/", MaxAge: 3600})
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Journal</title></head><body>`+article+`</body></html>`)
	})
	site := httptest.NewServer(mux)
	defer site.Close()
	for i := 0; i < 2; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		if _, err := pool.Render(ctx, site.URL+"/", PageOptions{Wait: "load"}, 15*time.Second, nil); err != nil {
			t.Fatal(err)
		}
		cancel()
	}
	first, second := <-seen, <-seen
	if first != "" {
		t.Fatalf("the first crawl sent cookies: %q", first)
	}
	if !strings.Contains(second, "cf_clearance=passed") || strings.Contains(second, "session=") {
		t.Fatalf("the second crawl sent %q, want only the pass cookie", second)
	}
}

// A consent banner whose "Allow all" reloads the page is removed, not
// clicked: the page is read once, whole.
func TestFixConsentBannerIsNotClicked(t *testing.T) {
	pool := fixesPool(t, nil)
	var loads atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		loads.Add(1)
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Annual report</title></head><body><main>`+strings.Repeat(article, 6)+`</main>
<div class="c-cookie-consent" role="dialog"><p>We use cookies.</p><button class="c-cta -accept" onclick="document.body.innerHTML='';location.reload()">Allow all</button></div></body></html>`)
	}))
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, site.URL+"/", PageOptions{Wait: "load", RemoveOverlays: true}, 15*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.HTML, "Hydrometallurgical") || strings.Contains(r.HTML, "We use cookies") {
		t.Fatal("the article is gone or the banner was left")
	}
	if n := loads.Load(); n != 1 {
		t.Fatalf("the page was loaded %d times (a consent button was clicked)", n)
	}
}

func challengeSite(t *testing.T, solves bool) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		if c, err := r.Cookie("cf_clearance"); err == nil && c.Value == "ok" {
			fmt.Fprint(w, `<html><head><title>The article</title></head><body>`+article+`</body></html>`)
			return
		}
		w.WriteHeader(http.StatusForbidden)
		script := ""
		if solves {
			script = `<script>setTimeout(() => { document.cookie = "cf_clearance=ok; path=/"; location.reload(); }, 1500);</script>`
		}
		fmt.Fprint(w, `<html><head><title>Just a moment...</title></head><body>Checking your browser before accessing the site.`+script+`</body></html>`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestFixSelfSolvingChallengeIsWaitedFor(t *testing.T) {
	pool := fixesPool(t, nil)
	site := challengeSite(t, true)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, site.URL+"/", PageOptions{Wait: "load"}, 25*time.Second, nil)
	if err != nil || !strings.Contains(r.HTML, "Hydrometallurgical") {
		t.Fatalf("a challenge that passes by itself was not waited for: %v", err)
	}
	if r.StatusCode != 200 {
		t.Fatalf("status %d, want the real page's 200", r.StatusCode)
	}
}

func TestFixUnsolvedChallengeIsReportedInTime(t *testing.T) {
	pool := fixesPool(t, nil)
	site := challengeSite(t, false)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	_, err, took := renderWithin(t, 22*time.Second, func() (*RenderResult, error) {
		return pool.Render(ctx, site.URL+"/", PageOptions{Wait: "load"}, 25*time.Second, nil)
	})
	var ch *ChallengeError
	if !errors.As(err, &ch) || ch.Kind != ChallengeCloudflare {
		t.Fatalf("got %v, want a Cloudflare challenge", err)
	}
	if took > challengeWait+6*time.Second {
		t.Fatalf("an unsolved challenge took %v", took)
	}
}

// A connection dropped without an answer (a network failure of a moment) is
// retried once.
func TestFixDroppedConnectionIsRetried(t *testing.T) {
	pool := fixesPool(t, nil)
	var calls atomic.Int32
	site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if calls.Add(1) <= 2 { // Chrome retries one drop itself
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, `<html><head><title>Back</title></head><body>`+article+`</body></html>`)
	}))
	defer site.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	r, err := pool.Render(ctx, site.URL+"/", PageOptions{Wait: "load"}, 20*time.Second, nil)
	if err != nil || !strings.Contains(r.HTML, "Hydrometallurgical") {
		t.Fatalf("a dropped first connection was not retried: %v", err)
	}
}
