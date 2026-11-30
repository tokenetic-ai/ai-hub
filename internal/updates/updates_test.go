package updates

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestIsRelease(t *testing.T) {
	for v, want := range map[string]bool{
		"v0.1.0":                             true,
		"v1.20.3":                            true,
		"v0.1.0+dirty":                       true,
		"dev":                                false,
		"":                                   false,
		"0.1.0":                              false,
		"v0.1":                               false,
		"v0.1.0-rc1":                         false,
		"v0.0.0-20261125120000-0123456789ab": false,
		"v0.1.1-0.20261125120000-0123456789ab+dirty": false,
		"v1.x.0": false,
		"v1..0":  false,
	} {
		if got := IsRelease(v); got != want {
			t.Errorf("IsRelease(%q) = %v, want %v", v, got, want)
		}
	}
}

func TestNewer(t *testing.T) {
	for _, c := range []struct {
		cur, latest string
		want        bool
	}{
		{"v0.1.0", "v0.2.0", true},
		{"v0.1.9", "v0.1.10", true}, // numbers, not text
		{"v0.9.0", "v1.0.0", true},
		{"v0.2.0", "v0.2.0", false},
		{"v0.3.0", "v0.2.0", false},
		{"v0.1.0+dirty", "v0.1.1", true},
		{"dev", "v9.0.0", false},
		{"v0.0.0-20261125120000-0123456789ab", "v0.1.0", false},
		{"v0.1.0", "nightly", false},
	} {
		if got := Newer(c.cur, c.latest); got != c.want {
			t.Errorf("Newer(%q, %q) = %v, want %v", c.cur, c.latest, got, c.want)
		}
	}
}

// github fakes the releases/latest record.
func github(t *testing.T, status int, body string, seen *http.Header) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if seen != nil {
			*seen = r.Header.Clone()
		}
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(s.Close)
	return s
}

func rec(tag, name, url string) string {
	return `{"tag_name":"` + tag + `","name":"` + name + `","html_url":"` + url + `","published_at":"2026-11-28T10:00:00Z","body":"notes"}`
}

const page = "https://github.com/tokenetic-ai/ai-hub/releases/tag/"

func TestCheck(t *testing.T) {
	ctx := context.Background()
	c := &http.Client{Timeout: 5 * time.Second}

	t.Run("newer", func(t *testing.T) {
		var h http.Header
		s := github(t, 200, rec("v0.3.0", "v0.3.0", page+"v0.3.0"), &h)
		r, newer, err := Check(ctx, c, s.URL, "v0.2.0")
		if err != nil || !newer {
			t.Fatalf("got %+v %v %v", r, newer, err)
		}
		if r.Version != "v0.3.0" || r.URL != page+"v0.3.0" || r.Security || r.Published.IsZero() {
			t.Errorf("release = %+v", r)
		}
		if h.Get("User-Agent") != "ai-hub/v0.2.0" {
			t.Errorf("User-Agent = %q: only the version may go out", h.Get("User-Agent"))
		}
		if h.Get("Cookie") != "" || h.Get("Authorization") != "" {
			t.Error("the check must send nothing about this AI Hub")
		}
	})
	t.Run("same and older", func(t *testing.T) {
		s := github(t, 200, rec("v0.2.0", "v0.2.0", page+"v0.2.0"), nil)
		for _, cur := range []string{"v0.2.0", "v0.3.0"} {
			if _, newer, err := Check(ctx, c, s.URL, cur); err != nil || newer {
				t.Errorf("%s: newer=%v err=%v", cur, newer, err)
			}
		}
	})
	t.Run("no release yet", func(t *testing.T) {
		s := github(t, 404, `{"message":"Not Found"}`, nil)
		r, newer, err := Check(ctx, c, s.URL, "v0.2.0")
		if err != nil || newer || r.Version != "" {
			t.Errorf("got %+v %v %v; a repo with no release yet is not an error", r, newer, err)
		}
	})
	t.Run("server error", func(t *testing.T) {
		s := github(t, 503, "busy", nil)
		if _, _, err := Check(ctx, c, s.URL, "v0.2.0"); err == nil || !strings.Contains(err.Error(), "503") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("security fix", func(t *testing.T) {
		s := github(t, 200, rec("v0.3.1", "v0.3.1 (Security fix)", page+"v0.3.1"), nil)
		r, newer, err := Check(ctx, c, s.URL, "v0.3.0")
		if err != nil || !newer || !r.Security {
			t.Errorf("got %+v %v %v", r, newer, err)
		}
	})
	t.Run("link elsewhere is dropped", func(t *testing.T) {
		for _, bad := range []string{"https://evil.example/releases/v0.3.0", "javascript:alert(1)", page + "v0.3.0\\\"><script>"} {
			s := github(t, 200, rec("v0.3.0", "v0.3.0", bad), nil)
			r, newer, err := Check(ctx, c, s.URL, "v0.2.0")
			if err != nil || !newer || r.URL != "" {
				t.Errorf("%q: got %+v %v %v", bad, r, newer, err)
			}
		}
	})
	t.Run("tag that isn't a release", func(t *testing.T) {
		s := github(t, 200, rec("nightly", "nightly", page+"nightly"), nil)
		if r, newer, err := Check(ctx, c, s.URL, "v0.2.0"); err != nil || newer || r.Version != "" {
			t.Errorf("got %+v %v %v", r, newer, err)
		}
	})
	t.Run("answer too large", func(t *testing.T) {
		s := github(t, 200, `{"tag_name":"v9.0.0","body":"`+strings.Repeat("x", maxBody)+`"}`, nil)
		if _, _, err := Check(ctx, c, s.URL, "v0.2.0"); err == nil {
			t.Error("a body over 1 MB must be refused")
		}
	})
	t.Run("bad JSON", func(t *testing.T) {
		s := github(t, 200, "<html>", nil)
		if _, _, err := Check(ctx, c, s.URL, "v0.2.0"); err == nil {
			t.Error("want an error")
		}
	})
	t.Run("slow server", func(t *testing.T) {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}))
		defer s.Close()
		fast := &http.Client{Timeout: 200 * time.Millisecond}
		start := time.Now()
		if _, _, err := Check(ctx, fast, s.URL, "v0.2.0"); err == nil {
			t.Error("want a timeout")
		}
		if time.Since(start) > 2*time.Second {
			t.Error("the timeout didn't stop the request")
		}
	})
}
