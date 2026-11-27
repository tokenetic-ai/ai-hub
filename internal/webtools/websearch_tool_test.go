package webtools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

// searxngWith is web search asking a fake SearXNG that answers body (JSON)
// to every request, keeping the last query; hits counts the requests.
func searxngWith(t *testing.T, status int, body string) (*WebTools, *url.Values, *atomic.Int32) {
	t.Helper()
	var last url.Values
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		last = r.URL.Query()
		if r.URL.Path != "/search" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return NewWebTools(config.WebToolsConf{Search: config.WebSearchConf{Enabled: true, URL: srv.URL + "/"}}, nil), &last, &hits
}

func TestWebSearchResultText(t *testing.T) {
	long := strings.Repeat("word ", 100)
	body, _ := json.Marshal(map[string]any{
		"query": "lithium",
		"results": []map[string]any{
			{"url": "https://a.example/", "title": "Alpha  page", "content": long, "engine": "duckduckgo", "publishedDate": nil},
			{"url": "https://b.example/", "title": "Beta", "content": "beta snippet", "engine": "brave", "publishedDate": "2026-02-28T00:00:00"},
			{"url": "https://a.example/", "title": "Alpha again", "content": "a duplicate", "engine": "bing"},
			{"url": "javascript:alert(1)", "title": "Not a page"},
		},
		"answers":              []any{map[string]any{"answer": "Lithium is element 3.", "url": "https://answer.example/"}},
		"infoboxes":            []any{map[string]any{"infobox": "Lithium", "content": "A soft metal.", "urls": []any{map[string]any{"title": "Wikipedia", "url": "https://en.wikipedia.org/wiki/Lithium"}}}},
		"unresponsive_engines": []any{},
	})
	wt, last, hits := searxngWith(t, http.StatusOK, string(body))
	ctx := context.WithValue(context.Background(), tools.ToolReplyKey{}, &tools.ToolReplyState{Numbers: 2})
	res := wt.run(ctx, json.RawMessage(`{"query":"lithium","time_range":"week","language":"de_de"}`))
	snippet := textx.CutRunes(strings.TrimSpace(long), WebSearchSnippetChars)
	want := "Answer: Lithium is element 3. (https://answer.example/)\n" +
		"Wikipedia: Lithium — A soft metal. (https://en.wikipedia.org/wiki/Lithium)\n\n" +
		"[3] Alpha page — https://a.example/\n" + snippet + "\n\n" +
		"[4] Beta — https://b.example/ (2026-02-28)\nbeta snippet"
	if res.Err != "" || res.Text != want || res.Summary != "2 results" {
		t.Errorf("text:\n%s\nwant:\n%s\n(%+v)", res.Text, want, res)
	}
	var d struct {
		Results []WebSearchHit `json:"results"`
	}
	json.Unmarshal(res.Display, &d)
	if len(d.Results) != 2 || d.Results[0].N != 3 || d.Results[1].Date != "2026-02-28" || d.Results[1].URL != "https://b.example/" {
		t.Errorf("display %s", res.Display)
	}
	q := *last
	if q.Get("q") != "lithium" || q.Get("format") != "json" || q.Get("safesearch") != "1" || q.Get("time_range") != "week" ||
		q.Get("language") != "de-DE" || q.Get("categories") != "general" {
		t.Errorf("asked SearXNG %v", q)
	}

	// The same search again comes from the cache; outside a reply the
	// numbers start at 1, and count limits the list.
	n := hits.Load()
	res = wt.run(context.Background(), json.RawMessage(`{"query":"lithium","count":1,"time_range":"week","language":"de-DE"}`))
	if !strings.Contains(res.Text, "\n\n[1] Alpha page") || strings.Contains(res.Text, "[2]") || res.Summary != "1 result" {
		t.Errorf("count 1:\n%s", res.Text)
	}
	if hits.Load() != n {
		t.Error("the same search asked SearXNG again")
	}
	if res := wt.run(context.Background(), json.RawMessage(`{"count":3}`)); !strings.Contains(res.Err, "query is missing") {
		t.Errorf("no query: %+v", res)
	}
	if st := wt.Status(); st.Requests != 1 || st.Failures != 0 || st.LastOK == 0 || st.Cached != 1 {
		t.Errorf("status %+v", st)
	}
}

func TestWebSearchNoResults(t *testing.T) {
	wt, _, _ := searxngWith(t, http.StatusOK, `{"results":[],"answers":["just text"],"infoboxes":[],"unresponsive_engines":[]}`)
	res := wt.run(context.Background(), json.RawMessage(`{"query":"x"}`))
	if res.Err != "" || res.Text != "Answer: just text" || res.Summary != "an answer" {
		t.Errorf("a plain-string answer: %+v", res)
	}
	empty, _, _ := searxngWith(t, http.StatusOK, `{"results":[],"answers":[],"infoboxes":[],"unresponsive_engines":[["brave","timeout"],["bing","CAPTCHA"]]}`)
	res = empty.run(context.Background(), json.RawMessage(`{"query":"nothing here"}`))
	if res.Err != "" || res.Text != `No results for "nothing here". Engines that didn't answer: brave (timeout), bing (CAPTCHA).` ||
		res.Summary != "no results" || string(res.Display) != `{"results":[]}` {
		t.Errorf("no results: %+v", res)
	}
}

// TestWebSearchWhenSearXNGFails: each way SearXNG can be set up wrong says
// what to fix, and nothing is cached.
func TestWebSearchWhenSearXNGFails(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
		want   string
	}{
		"no json format": {http.StatusForbidden, "Forbidden", "search.formats"},
		"limiter":        {http.StatusTooManyRequests, "Too Many Requests", "limiter"},
		"broken":         {http.StatusInternalServerError, "oops", "500"},
		"not searxng":    {http.StatusOK, "<html>hello</html>", "a SearXNG server"},
	} {
		wt, _, hits := searxngWith(t, c.status, c.body)
		res := wt.run(context.Background(), json.RawMessage(`{"query":"q"}`))
		if !strings.HasPrefix(res.Err, "web search failed: ") || !strings.Contains(res.Err, c.want) {
			t.Errorf("%s: %q", name, res.Err)
		}
		wt.run(context.Background(), json.RawMessage(`{"query":"q"}`))
		if hits.Load() != 2 {
			t.Errorf("%s: a failure was cached", name)
		}
		if st := wt.Status(); st.Failures != 2 || st.LastError == "" {
			t.Errorf("%s: status %+v", name, st)
		}
	}
	srv := httptest.NewServer(http.NotFoundHandler())
	down := srv.URL
	srv.Close()
	wt := NewWebTools(config.WebToolsConf{Search: config.WebSearchConf{Enabled: true, URL: down}}, nil)
	if res := wt.run(context.Background(), json.RawMessage(`{"query":"q"}`)); !strings.Contains(res.Err, "isn't answering") || !strings.Contains(res.Err, "Start with Docker") {
		t.Errorf("SearXNG not running: %q", res.Err)
	}
	redirect := httptest.NewServer(http.RedirectHandler("https://login.example/", http.StatusFound))
	defer redirect.Close()
	wt = NewWebTools(config.WebToolsConf{Search: config.WebSearchConf{Enabled: true, URL: redirect.URL}}, nil)
	if res := wt.run(context.Background(), json.RawMessage(`{"query":"q"}`)); !strings.Contains(res.Err, "redirect to https://login.example/") {
		t.Errorf("a redirect: %q", res.Err)
	}
}

func TestSearchDates(t *testing.T) {
	for in, want := range map[string]string{
		"2026-02-28T00:00:00": "2026-02-28", "2026-02-28T10:11:12.123456": "2026-02-28", "2026-02-28T10:11:12+02:00": "2026-02-28",
		"2026-02-28 10:11:12": "2026-02-28", "2026-02-28": "2026-02-28",
	} {
		if d := parseSearchDate(in); d == nil || d.Format("2006-01-02") != want {
			t.Errorf("%s: %v", in, d)
		}
	}
	for _, in := range []string{"", "None", "yesterday", "0001-01-01T00:00:00"} {
		if d := parseSearchDate(in); d != nil {
			t.Errorf("%q: %v", in, d)
		}
	}
}

func TestParseSearchArgs(t *testing.T) {
	for in, want := range map[string]searchArgs{
		`{"query":"  a   b "}`:                               {Query: "a b", Count: 6, Language: "all"},
		`{"query":"a","count":25}`:                           {Query: "a", Count: 10, Language: "all"},
		`{"query":"a","count":0}`:                            {Query: "a", Count: 1, Language: "all"},
		`{"query":"a","count":"3"}`:                          {Query: "a", Count: 3, Language: "all"},
		`{"query":"a","time_range":" Week "}`:                {Query: "a", Count: 6, Language: "all", TimeRange: "week"},
		`{"query":"a","language":"de_de"}`:                   {Query: "a", Count: 6, Language: "de-DE"},
		`{"query":"a","language":"EN"}`:                      {Query: "a", Count: 6, Language: "en"},
		`{"query":"a","language":"any"}`:                     {Query: "a", Count: 6, Language: "all"},
		`{"query":"a","language":"zh-hans","time_range":""}`: {Query: "a", Count: 6, Language: "zh-hans"},
	} {
		got, err := parseSearchArgs(json.RawMessage(in))
		if err != nil || got != want {
			t.Errorf("%s: %+v %v, want %+v", in, got, err, want)
		}
	}
	for _, in := range []string{`[]`, `{}`, `{"query":"   "}`, `{"query":"` + strings.Repeat("a", 401) + `"}`,
		`{"query":"a","time_range":"decade"}`, `{"query":"a","language":"english please"}`} {
		if _, err := parseSearchArgs(json.RawMessage(in)); err == nil {
			t.Errorf("%.60s: taken", in)
		}
	}
}
