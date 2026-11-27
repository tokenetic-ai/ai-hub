package webtools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-rod/rod/lib/proto"
)

// --- challenge detection -------------------------------------------------

// --- BM25 filter ----------------------------------------------------------

func crawlLongArticle() string {
	var b strings.Builder
	b.WriteString("<article><h1>Battery recycling routes</h1>")
	for i := 0; i < 80; i++ {
		if i == 40 {
			b.WriteString("<h2>Company history</h2>")
		}
		fmt.Fprintf(&b, "<p>Unrelated history paragraph %d about the founding of the company and its offices in many cities around the world.</p>", i)
	}
	b.WriteString("<h2>Costs</h2><p>Hydrometallurgical recycling, according to the study, costs less per tonne.</p>")
	b.WriteString("<table><tr><th>Route</th><th>Cost per tonne</th></tr><tr><td>Pyrometallurgy</td><td>$1,200</td></tr><tr><td>Hydrometallurgy</td><td>$900</td></tr></table>")
	b.WriteString("<p>Context after the table: the numbers come from 2024 plant data.</p>")
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&b, "<p>More unrelated text %d on marketing, offices, staff and logistics in many places around the globe.</p>", i)
	}
	b.WriteString("<ul><li>Direct recycled cathodes keep their structure</li><li>Second item</li></ul></article>")
	return b.String()
}

func TestPruningKeepsTheMainContentWrapper(t *testing.T) {
	text := strings.Repeat("The article text about lithium recovery rates in hydrometallurgy plants. ", 40)
	page := `<html><body><div class="content-sidebar-wrap"><div class="entry-content"><p>` + text + `</p></div>
<div class="sidebar"><p>Popular posts and links</p></div></div></body></html>`
	out := PruningFilter(page)
	if !strings.Contains(out, "lithium recovery rates") {
		t.Fatal("pruning removed the article inside a 'sidebar' wrapper")
	}
	if strings.Contains(out, "Popular posts") {
		t.Fatal("pruning kept the real sidebar")
	}
}

// --- waits ------------------------------------------------------------------

func TestWaitAliases(t *testing.T) {
	for in, want := range map[string]string{"domcontentloaded": "load", "networkidle0": "networkidle", "networkidle2": "networkidle",
		"": "stable", "stable": "stable", "css:#main": "css:#main", "#main": "#main"} {
		if got := waitAlias(in); got != want {
			t.Errorf("waitAlias(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestFailedWaitTakesThePage(t *testing.T) {
	alive := context.Background()
	if err := settled(alive, fmt.Errorf("{-32000 Object reference chain is too long}"), "stable"); err != nil {
		t.Fatalf("a wait that failed for a reason of its own failed the crawl: %v", err)
	}
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if err := settled(gone, context.Canceled, "stable"); err == nil {
		t.Fatal("a wait cut by the request's own end was taken as settled")
	}
}

// --- host penalties -----------------------------------------------------------

// --- documents and metadata at the HTTP level --------------------------------------

func TestDocumentAnswersWith415(t *testing.T) {
	fr := &fakeRenderer{renderErr: &DocumentError{URL: "https://arxiv.org/pdf/1706.03762v7", ContentType: "application/pdf", StatusCode: 200}}
	rec := postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": "https://arxiv.org/pdf/1706.03762"})
	if rec.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("status %d, want 415", rec.Code)
	}
	var body map[string]interface{}
	json.Unmarshal(rec.Body.Bytes(), &body)
	if body["error"] != "document" || body["url"] != "https://arxiv.org/pdf/1706.03762v7" || body["content_type"] != "application/pdf" {
		t.Fatalf("body %v", body)
	}
}

func TestMetadataOnlyIsMarked(t *testing.T) {
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<h1>A title</h1><p>Authors. Journal. 2026.</p>", StatusCode: 200, ContentKind: "metadata"}}
	rec := postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": "https://example.com/"})
	if rec.Header().Get("X-Crawl-Content") != "metadata" {
		t.Fatalf("no X-Crawl-Content: metadata header")
	}
	fr = &fakeRenderer{renderResult: &RenderResult{HTML: "<p>text</p>", StatusCode: 200}}
	rec = postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": "https://example.com/"})
	if rec.Header().Get("X-Crawl-Content") != "" {
		t.Fatalf("an ordinary page is marked %q", rec.Header().Get("X-Crawl-Content"))
	}
}

func TestBM25RunsOnTheExtractedContent(t *testing.T) {
	page := "<html><head><title>Routes</title></head><body><nav>" + strings.Repeat("<a href='/x'>menu item recycling</a> ", 50) +
		"</nav>" + crawlLongArticle() + "<footer>footer recycling links</footer></body></html>"
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: page, StatusCode: 200}}
	rec := postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": "https://example.com/a", "format": "markdown", "content_filter": "bm25:cost of battery recycling routes"})
	var resp ScrapeResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if !strings.Contains(resp.Content, "$900") || !strings.Contains(resp.Content, "Costs") {
		t.Fatalf("filtered markdown lost the table or the heading:\n%s", resp.Content)
	}
	if strings.Contains(resp.Content, "menu item") {
		t.Fatalf("the menu came through the filter (extraction must run first)")
	}
	if strings.Contains(resp.Content, "Unrelated history paragraph 10 ") {
		t.Fatalf("the filter did not run on the extracted content")
	}
}

// --- site APIs: Semantic Scholar, PII cache, OpenAlex key --------------------------

func noAbstractAPIs(t *testing.T, s2Abstract string) (*fakeAPIs, *httptest.Server, *atomic.Int32) {
	t.Helper()
	apis := newFakeAPIs(t)
	work := map[string]interface{}{"title": "Sustainable recovery: life cycle assessment", "doi": "https://doi.org/10.1016/j.jenvman.2025.127720", "publication_year": 2025}
	crossrefCalls := &atomic.Int32{}
	oa := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/works/doi:"):
			if r.URL.Query().Get("api_key") != "oa-key" {
				t.Errorf("OpenAlex call without the key: %s", r.URL.RawQuery)
			}
			json.NewEncoder(w).Encode(work)
		case r.URL.Path == "/works" && r.URL.Query().Get("filter") != "":
			crossrefCalls.Add(1)
			fmt.Fprint(w, `{"message":{"items":[{"DOI":"10.1016/j.jenvman.2025.127720"}]}}`)
		case r.URL.Path == "/graph/v1/paper/DOI:10.1016/j.jenvman.2025.127720":
			json.NewEncoder(w).Encode(map[string]interface{}{"abstract": s2Abstract})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(oa.Close)
	return apis, oa, crossrefCalls
}

func TestSemanticScholarFillsAMissingAbstract(t *testing.T) {
	apis, oa, crossref := noAbstractAPIs(t, "Incorporating industrial by-products within concrete has limited effect on emissions.")
	srv, _ := siteServer(t, apis)
	srv.sites.crossrefBase, srv.sites.openalexBase, srv.sites.s2Base, srv.sites.openalexKey = oa.URL, oa.URL, oa.URL, "oa-key"
	pii := "https://www.sciencedirect.com/science/article/pii/S0301479725038551"

	rec := postJSON(srv.Handler(), "/scrape", map[string]string{"url": pii, "format": "markdown"})
	var resp ScrapeResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if !strings.Contains(resp.Content, "limited effect on emissions") || rec.Header().Get("X-Crawl-Content") != "" {
		t.Fatalf("abstract missing or marked metadata (%q):\n%s", rec.Header().Get("X-Crawl-Content"), resp.Content)
	}
	postJSON(srv.Handler(), "/scrape", map[string]string{"url": pii, "format": "markdown"})
	if n := crossref.Load(); n != 1 {
		t.Fatalf("Crossref asked %d times for one PII, want 1 (the DOI is remembered)", n)
	}
}

func TestWorkWithoutAbstractIsMetadataOnly(t *testing.T) {
	apis, oa, _ := noAbstractAPIs(t, "")
	srv, _ := siteServer(t, apis)
	srv.sites.crossrefBase, srv.sites.openalexBase, srv.sites.s2Base, srv.sites.openalexKey = oa.URL, oa.URL, oa.URL, "oa-key"
	rec := postJSON(srv.Handler(), "/scrape", map[string]string{"url": "https://www.sciencedirect.com/science/article/pii/S0304386X26000617", "format": "markdown"})
	if rec.Code != 200 || rec.Header().Get("X-Crawl-Content") != "metadata" {
		t.Fatalf("status %d, X-Crawl-Content %q, want metadata", rec.Code, rec.Header().Get("X-Crawl-Content"))
	}
}

func TestSiteAPIRetriesTwice(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer api.Close()
	f := &siteFetcher{client: api.Client()}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	var out map[string]bool
	if _, err := f.getJSON(ctx, api.URL, &out); err != nil || !out["ok"] {
		t.Fatalf("two 429s then 200: %v %v", err, out)
	}
}

// --- YouTube ------------------------------------------------------------------

func TestYouTubeVideoIDs(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.youtube.com/watch?v=aircAruvnKk&t=30s": "aircAruvnKk",
		"https://youtu.be/dQw4w9WgXcQ":                      "dQw4w9WgXcQ",
		"https://m.youtube.com/watch?v=aircAruvnKk":         "aircAruvnKk",
		"https://www.youtube.com/shorts/aircAruvnKk":        "aircAruvnKk",
		"https://www.youtube.com/embed/aircAruvnKk":         "aircAruvnKk",
		"https://www.youtube.com/@history":                  "",
		"https://www.youtube.com/c/reddit":                  "",
		"https://www.youtube.com/watch?v=short":             "",
		"https://example.com/watch?v=aircAruvnKk":           "",
	} {
		u, _ := url.Parse(in)
		if got := youTubeVideoID(u); got != want {
			t.Errorf("youTubeVideoID(%s) = %q, want %q", in, got, want)
		}
	}
}

func fakeYouTube(t *testing.T, withCaptions bool) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/watch":
			if !strings.Contains(r.Header.Get("Cookie"), "CONSENT=YES") {
				t.Errorf("watch page fetched without the consent cookie")
			}
			fmt.Fprint(w, `<html><script>ytcfg.set({"INNERTUBE_API_KEY": "KEY123"})</script></html>`)
		case "/youtubei/v1/player":
			if r.URL.Query().Get("key") != "KEY123" || r.Method != http.MethodPost {
				t.Errorf("player called with %s %s", r.Method, r.URL.RawQuery)
			}
			tracks := []map[string]string{}
			if withCaptions {
				tracks = []map[string]string{
					{"baseUrl": srv.URL + "/timedtext?lang=de", "languageCode": "de"},
					{"baseUrl": srv.URL + "/timedtext?lang=en&kind=asr&fmt=srv3", "languageCode": "en", "kind": "asr"},
					{"baseUrl": srv.URL + "/timedtext?lang=en", "languageCode": "en"},
				}
			}
			json.NewEncoder(w).Encode(map[string]interface{}{
				"playabilityStatus": map[string]string{"status": "OK"},
				"videoDetails":      map[string]string{"title": "But what is a neural network?", "author": "3Blue1Brown", "shortDescription": "What are the neurons?\n\nChapters below.", "lengthSeconds": "1120"},
				"captions":          map[string]interface{}{"playerCaptionsTracklistRenderer": map[string]interface{}{"captionTracks": tracks}},
			})
		case "/timedtext":
			if r.URL.Query().Get("lang") != "en" || r.URL.Query().Get("kind") == "asr" {
				t.Errorf("took the track %s, want the manual English one", r.URL.RawQuery)
			}
			fmt.Fprint(w, `<?xml version="1.0"?><transcript><text start="0.5" dur="2">This is a 3.</text><text start="12" dur="3">It&amp;#39;s sloppily written</text><text start="45" dur="2">and rendered at 28 by 28 pixels.</text></transcript>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestYouTubeTranscript(t *testing.T) {
	yt := fakeYouTube(t, true)
	srv, fr := siteServer(t, newFakeAPIs(t))
	srv.sites.youtubeBase = yt.URL
	rec := postJSON(srv.Handler(), "/scrape", map[string]string{"url": "https://www.youtube.com/watch?v=aircAruvnKk", "format": "markdown"})
	var resp ScrapeResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	if rec.Code != 200 || fr.lastRenderURL != "" || rec.Header().Get("X-Crawl-Source") != "site-api" {
		t.Fatalf("status %d, browser %q", rec.Code, fr.lastRenderURL)
	}
	for _, want := range []string{"3Blue1Brown", "18:40", "What are the neurons?", "[0:00] This is a 3. It's sloppily written", "[0:45] and rendered at 28 by 28 pixels."} {
		if !strings.Contains(resp.Content, want) {
			t.Errorf("content lacks %q:\n%s", want, resp.Content)
		}
	}
}

func TestYouTubeWithoutCaptionsKeepsTheDescription(t *testing.T) {
	pr := playerResponse{}
	pr.VideoDetails.Title, pr.VideoDetails.ShortDescription = "A short", "Tiny."
	if res := videoPage(pr, nil); res.ContentKind != "metadata" {
		t.Fatalf("a video with nothing but a title is not marked metadata")
	}
	pr.VideoDetails.ShortDescription = strings.Repeat("A long description of the lecture. ", 20)
	if res := videoPage(pr, nil); res.ContentKind != "" {
		t.Fatalf("a long description is marked metadata")
	}
}

func TestYouTubeSrv3Captions(t *testing.T) {
	lines := parseTranscript([]byte(`<timedtext format="3"><body><p t="1500" d="2000"><s>Hello</s><s> world</s></p><p t="62000" d="1000">again</p></body></timedtext>`))
	if len(lines) != 2 || lines[0].text != "Hello world" || lines[1].start != 62 {
		t.Fatalf("srv3 lines %+v", lines)
	}
}

// --- Reddit JSON -------------------------------------------------------------------

func TestRedditJSONBecomesAPage(t *testing.T) {
	thread := `[{"kind":"Listing","data":{"children":[{"kind":"t3","data":{"title":"Why is the sky blue?","author":"op","subreddit":"explainlikeimfive","score":120,"num_comments":2,"selftext":"I never understood it."}}]}},
{"kind":"Listing","data":{"children":[{"kind":"t1","data":{"author":"physicist","score":50,"body":"Rayleigh scattering: shorter wavelengths scatter more.","replies":{"kind":"Listing","data":{"children":[{"kind":"t1","data":{"author":"op","score":3,"body":"Thanks!"}}]}}}}]}}]`
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<html><body><pre>" + strings.ReplaceAll(thread, "\n", "") + "</pre></body></html>", StatusCode: 200}}
	rec := postJSON(newTestServer(fr).Handler(), "/scrape", map[string]string{"url": "https://www.reddit.com/r/explainlikeimfive/comments/abc/why/", "format": "markdown"})
	var resp ScrapeResponse
	json.Unmarshal(rec.Body.Bytes(), &resp)
	for _, want := range []string{"Why is the sky blue?", "I never understood it.", "Rayleigh scattering", "Thanks!"} {
		if !strings.Contains(resp.Content, want) {
			t.Errorf("content lacks %q:\n%s", want, resp.Content)
		}
	}
	if strings.Contains(resp.Content, `"kind"`) {
		t.Errorf("raw JSON in the content:\n%s", resp.Content)
	}
}

// --- pass cookies ---------------------------------------------------------------

func TestClearanceJarKeepsOnlyPassCookies(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	var j clearanceJar
	j.save([]*proto.NetworkCookie{
		{Name: "cf_clearance", Value: "pass", Domain: ".nejm.org", Path: "/", Expires: proto.TimeSinceEpoch(now.Add(time.Hour).Unix())},
		{Name: "_abck", Value: "akamai", Domain: "ieeexplore.ieee.org", Path: "/", Session: true},
		{Name: "session", Value: "user-1", Domain: ".nejm.org", Path: "/"},
		{Name: "cf_clearance", Value: "old", Domain: ".old.example", Path: "/", Expires: proto.TimeSinceEpoch(now.Add(-time.Minute).Unix())},
	}, now)
	got := j.forHost("www.nejm.org", now)
	if len(got) != 1 || got[0].Name != "cf_clearance" || got[0].Value != "pass" {
		t.Fatalf("for www.nejm.org: %+v, want only the pass cookie", got)
	}
	if got := j.forHost("ieeexplore.ieee.org:443", now); len(got) != 1 || got[0].Name != "_abck" {
		t.Fatalf("for ieeexplore: %+v", got)
	}
	if got := j.forHost("evilnejm.org", now); len(got) != 0 {
		t.Fatalf("a different domain got %+v", got)
	}
	if got := j.forHost("ieeexplore.ieee.org", now.Add(clearanceTTL+time.Minute)); len(got) != 0 {
		t.Fatalf("a session pass cookie outlived its TTL: %+v", got)
	}
}

// --- extraction fallback ---------------------------------------------------------
