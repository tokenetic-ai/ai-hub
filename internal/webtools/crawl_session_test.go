package webtools

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func cookieSite(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if r.URL.Path == "/set" {
			http.SetCookie(w, &http.Cookie{Name: "who", Value: "first-session", Path: "/"})
		}
		c, _ := r.Cookie("who")
		v := "none"
		if c != nil {
			v = c.Value
		}
		fmt.Fprintf(w, "<html><body><p id=c>cookie=%s</p></body></html>", v)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestSessionsDontShareCookies: a session keeps its cookies, and the next
// session on the same browser doesn't get them (each has its own context).
func TestSessionsDontShareCookies(t *testing.T) {
	site := cookieSite(t)
	pool := newTestBrowserPool(t, crawlCfg{BrowserPoolSize: 1, MaxSessions: 1, DefaultTimeout: 30 * time.Second, MaxTimeout: 60 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	render := func(id, path string) string {
		t.Helper()
		r, err := pool.Render(ctx, site.URL+path, PageOptions{SessionID: id, Wait: "load"}, 20*time.Second, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r.HTML
	}
	render("a", "/set")
	if html := render("a", "/read"); !strings.Contains(html, "cookie=first-session") {
		t.Fatalf("a session lost its cookie: %s", html)
	}
	if !pool.CloseSession("a") {
		t.Fatal("no session to close")
	}
	if html := render("b", "/read"); !strings.Contains(html, "cookie=none") {
		t.Fatalf("the next session got the previous one's cookie: %s", html)
	}
	pool.CloseSession("b")
}

// TestRacingSessionCreatesHoldNoBrowser: two requests making the same new
// session at once leave one session, and no browser held once it's closed.
func TestRacingSessionCreatesHoldNoBrowser(t *testing.T) {
	site := cookieSite(t)
	pool := newTestBrowserPool(t, crawlCfg{BrowserPoolSize: 3, MaxSessions: 2, DefaultTimeout: 30 * time.Second, MaxTimeout: 60 * time.Second})
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := pool.Render(ctx, site.URL+"/read", PageOptions{SessionID: "same", Wait: "load"}, 20*time.Second, nil); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	pool.mu.Lock()
	n := len(pool.sessions)
	pool.mu.Unlock()
	if n != 1 {
		t.Fatalf("%d sessions, want 1", n)
	}
	pool.CloseSession("same")
	pool.mu.Lock()
	inUse := pool.inUse
	pool.mu.Unlock()
	if inUse != 0 {
		t.Fatalf("%d browsers still held after the session closed", inUse)
	}
}
