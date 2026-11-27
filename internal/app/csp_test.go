package app

import (
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
)

// TestPageSendsCSP: the page runs scripts only from AI Hub's own files, so
// HTML that a reply might smuggle in can't run; it has no inline script or
// handler for that policy to break.
func TestPageSendsCSP(t *testing.T) {
	ws, _ := newTestServer(t)
	get := func(host string) (*http.Response, string) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Host = host
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, req)
		body, _ := io.ReadAll(rr.Result().Body)
		return rr.Result(), string(body)
	}
	resp, page := get("127.0.0.1:8080")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("page: %d", resp.StatusCode)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	dirs := map[string]string{}
	for _, d := range strings.Split(csp, ";") {
		name, val, _ := strings.Cut(strings.TrimSpace(d), " ")
		dirs[name] = val
	}
	for name, want := range map[string]string{
		"default-src": "'self'", "script-src": "'self'", "object-src": "'none'", "base-uri": "'none'",
		"frame-ancestors": "'none'", "form-action": "'self'",
	} {
		if dirs[name] != want {
			t.Errorf("%s = %q, want %q (%s)", name, dirs[name], want, csp)
		}
	}
	// After a port change the page waits for AI Hub on the new port.
	if c := dirs["connect-src"]; c != "'self' http://127.0.0.1:* https://127.0.0.1:*" {
		t.Errorf("connect-src = %q", c)
	}
	if !strings.Contains(dirs["style-src"], "'self'") || strings.Contains(dirs["img-src"], "*") || strings.Contains(dirs["img-src"], "http") {
		t.Errorf("style-src %q, img-src %q", dirs["style-src"], dirs["img-src"])
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("no nosniff")
	}

	if m := regexp.MustCompile(`<script(?:\s[^>]*)?>`).FindAllString(page, -1); len(m) == 0 {
		t.Error("no scripts at all?")
	} else {
		for _, tag := range m {
			if !strings.Contains(tag, ` src="/static/`) {
				t.Errorf("an inline script the policy would block: %s", tag)
			}
		}
	}
	if m := regexp.MustCompile(`<[^>]+\son[a-z]+\s*=`).FindString(page); m != "" {
		t.Errorf("an inline handler the policy would block: %s", m)
	}

	// A name that isn't a plain host name or IPv4 address stays out of the
	// header.
	for host, want := range map[string]string{
		"ai.home:8080":         "'self' http://ai.home:* https://ai.home:*",
		"ai.home":              "'self' http://ai.home:* https://ai.home:*",
		"[::1]:8080":           "'self'",
		"evil;script-src:8080": "'self'",
		"a b:1":                "'self'",
		"":                     "'self'",
	} {
		c := pageCSP(host)
		if strings.Count(c, "script-src") != 1 || !strings.Contains(c, "; connect-src "+want+";") {
			t.Errorf("%q: %s", host, c)
		}
	}
}
