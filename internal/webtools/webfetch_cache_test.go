package webtools

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

func TestPageCache(t *testing.T) {
	c := newPageCache(3, 1<<20, time.Hour)
	page := func(n int) *fetchedPage { return &fetchedPage{text: strings.Repeat("x", n)} }
	c.put("a", page(10))
	c.put("b", page(10))
	c.put("c", page(10))
	c.get("a") // a is now the most recent
	c.put("d", page(10))
	if c.get("b") != nil || c.get("a") == nil || c.get("c") == nil || c.get("d") == nil {
		t.Fatal("the least recently used page wasn't the one dropped")
	}
	// The byte budget.
	c = newPageCache(10, 3000, time.Hour)
	c.put("a", page(1000))
	c.put("b", page(1000))
	c.put("c", page(1000))
	if c.get("a") != nil || c.get("c") == nil || c.bytes > 3000 {
		t.Fatalf("over the byte budget: %d bytes", c.bytes)
	}
	c.put("huge", page(5000))
	if c.get("huge") != nil {
		t.Fatal("a page larger than the whole budget was kept")
	}
	// Expiry.
	c = newPageCache(10, 1<<20, 30*time.Millisecond)
	c.put("a", page(10))
	time.Sleep(50 * time.Millisecond)
	if c.get("a") != nil || c.len() != 0 || c.bytes != 0 {
		t.Fatal("an expired page was served")
	}
}

func TestFetchCachesAndPaces(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	r.f.pacer = newFetchPacer(150*time.Millisecond, 2)
	var mu sync.Mutex
	var starts []time.Time
	srv, hits := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		time.Sleep(20 * time.Millisecond)
		htmlPage("Page "+req.URL.Path, articleBody)(w, req)
	})
	ctx := context.Background()
	if _, _, cached, err := r.f.read(ctx, srv.URL+"/a#top", ""); err != nil || cached {
		t.Fatal(cached, err)
	}
	if _, _, cached, err := r.f.read(ctx, srv.URL+"/a", ""); err != nil || !cached || hits.Load() != 1 {
		t.Fatalf("the same page again (the fragment doesn't count): cached %v, %d hits, %v", cached, hits.Load(), err)
	}
	// Parallel calls for one page fetch it once.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, _, _, err := r.f.read(ctx, srv.URL+"/b", ""); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if hits.Load() != 2 {
		t.Fatalf("four calls at once for /b: %d hits, want 1 more", hits.Load())
	}
	// Different pages of one host are spaced by the pacer.
	for _, p := range []string{"/c", "/d"} {
		if _, _, _, err := r.f.read(ctx, srv.URL+p, ""); err != nil {
			t.Fatal(err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(starts); i++ {
		if d := starts[i].Sub(starts[i-1]); d < 120*time.Millisecond {
			t.Errorf("requests %d and %d to one host %v apart, want about 150ms", i-1, i, d)
		}
	}
	if r.f.Status().Cached != 4 || r.f.Status().Fetches != 4 {
		t.Errorf("status %+v", r.f.Status())
	}
}

// A long page is read in parts: each answer says where the next one starts,
// and the next call reads it from the cache.
func TestFetchOffsetPaging(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	var b strings.Builder
	for i := 0; i < 400; i++ {
		fmt.Fprintf(&b, "<p>Абзац %03d: the MI50 holds 32 GB of HBM2 and runs llama.cpp through ROCm on gfx906.</p>", i)
	}
	srv, hits := r.serve(t, true, htmlPage("Long page", b.String()))
	ctx := context.Background()
	call := func(args string, budget int) tools.ToolResult {
		t.Helper()
		return r.f.run(ctx, json.RawMessage(args), budget)
	}
	noteRe := regexp.MustCompile(`\[truncated: chars (\d+)–(\d+) of (\d+); call fetch_url with offset=(\d+) to read on\]$`)
	res := call(`{"url":"`+srv.URL+`/long","max_chars":2000}`, MaxToolResultBytes)
	if res.Err != "" || !strings.HasPrefix(res.Text, "URL: "+srv.URL+"/long\nTitle: Long page\n") {
		t.Fatalf("first part: %+v", res)
	}
	m := noteRe.FindStringSubmatch(res.Text)
	if m == nil || m[1] != "0" || m[2] != m[4] {
		t.Fatalf("first part's note:\n%s", res.Text[max(0, len(res.Text)-300):])
	}
	var total, next int
	fmt.Sscan(m[3], &total)
	fmt.Sscan(m[4], &next)
	if next > 2000 || next < 1600 {
		t.Errorf("first part ends at %d, want close to 2000 characters", next)
	}
	var page struct {
		Page WebFetchPage `json:"page"`
	}
	json.Unmarshal(res.Display, &page)
	if page.Page.From != 0 || page.Page.To != next || page.Page.Chars != total || page.Page.Title != "Long page" || page.Page.Preview == "" || !strings.Contains(res.Summary, " KB · ") {
		t.Errorf("display %+v, summary %q", page.Page, res.Summary)
	}
	// The next part starts where the first ended, from the cache.
	res2 := call(fmt.Sprintf(`{"url":"%s/long","max_chars":2000,"offset":%d}`, srv.URL, next), MaxToolResultBytes)
	m2 := noteRe.FindStringSubmatch(res2.Text)
	if m2 == nil || m2[1] != fmt.Sprint(next) || hits.Load() != 1 || !strings.Contains(res2.Summary, "cached") {
		t.Fatalf("second part (%d hits):\n%s", hits.Load(), res2.Text[max(0, len(res2.Text)-300):])
	}
	// The two parts join up exactly.
	text := r.f.cache.get(srv.URL + "/long").text
	body := func(s string) string {
		s = s[strings.Index(s, "\n\n")+2:]
		return s[:strings.LastIndex(s, "\n\n[")]
	}
	if body(res.Text)+body(res2.Text) != text[:runeOffset(text, page.Page.To+utf8.RuneCountInString(body(res2.Text)))] {
		t.Error("the parts don't join up")
	}
	// The last part says it is the end; past the end is an error.
	end := call(fmt.Sprintf(`{"url":"%s/long","offset":%d}`, srv.URL, total-100), MaxToolResultBytes)
	if !strings.HasSuffix(end.Text, fmt.Sprintf("[the end of the page: chars %d–%d of %d]", total-100, total, total)) {
		t.Errorf("end:\n%s", end.Text[max(0, len(end.Text)-200):])
	}
	if past := call(fmt.Sprintf(`{"url":"%s/long","offset":%d}`, srv.URL, total+5), MaxToolResultBytes); !strings.Contains(past.Err, "past the end") {
		t.Errorf("past the end: %+v", past)
	}
	// A small context gets a smaller part, and the note still fits.
	small := call(`{"url":"`+srv.URL+`/long","max_chars":40000}`, 3000)
	if len(small.Text) > 3000 || noteRe.FindStringSubmatch(small.Text) == nil {
		t.Errorf("small budget: %d bytes:\n%s", len(small.Text), small.Text[max(0, len(small.Text)-200):])
	}
	if got := tools.TruncateResult(small.Text, 3000); got != small.Text {
		t.Error("the chat loop would cut the part")
	}
	// With a focus the note asks for the same focus.
	focused := call(`{"url":"`+srv.URL+`/long","focus":"Абзац 200","max_chars":1000}`, MaxToolResultBytes)
	if !strings.Contains(focused.Text, "with the same url and focus and offset=") && !strings.Contains(focused.Text, "Focus: only the parts") {
		t.Errorf("focused:\n%.600s", focused.Text)
	}
}

func TestRedditRewrite(t *testing.T) {
	for in, want := range map[string]string{
		"https://www.reddit.com/r/ollama/comments/1gdux20/ollama_gpu_compatibility_calculator/": "https://www.reddit.com/r/ollama/comments/1gdux20/ollama_gpu_compatibility_calculator/.json?raw_json=1",
		"https://www.reddit.com/r/ollama/comments/1gdux20/ollama_gpu_compatibility_calculator":  "https://www.reddit.com/r/ollama/comments/1gdux20/ollama_gpu_compatibility_calculator/.json?raw_json=1",
		"https://reddit.com/r/golang/comments/abc123/title/":                                    "https://reddit.com/r/golang/comments/abc123/title/.json?raw_json=1",
		"https://old.reddit.com/r/golang/comments/abc123/title":                                 "https://old.reddit.com/r/golang/comments/abc123/title/.json?raw_json=1",
		"https://www.reddit.com/r/ollama/":                                                      "https://www.reddit.com/r/ollama/.json?raw_json=1",
		"https://www.reddit.com/r/ollama/comments/abc/title?context=3":                          "https://www.reddit.com/r/ollama/comments/abc/title/.json?context=3&raw_json=1",
	} {
		u, _ := url.Parse(in)
		got, ok := rewriteFetchURL(u)
		if !ok || got.String() != want {
			t.Errorf("%s:\n got %s (%v)\nwant %s", in, got, ok, want)
		}
		if u.String() != in {
			t.Errorf("the rewrite changed its input %s", in)
		}
	}
	for _, in := range []string{"https://www.reddit.com/r/ollama/comments/abc/title/.json", "https://example.com/foo/bar", "https://github.com/user/repo",
		"https://www.reddit.com/", "https://www.reddit.com/user/foo", "https://www.reddit.com/r/golang/about", "https://notreddit.com/r/x/"} {
		u, _ := url.Parse(in)
		if got, ok := rewriteFetchURL(u); ok || got.String() != in {
			t.Errorf("%s rewritten to %s", in, got)
		}
	}
}

// The rewriter list is set once; run many rewrites at once under -race.
func TestRedditRewriteConcurrently(t *testing.T) {
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			u, _ := url.Parse(fmt.Sprintf("https://www.reddit.com/r/golang/comments/a%d/t/", i))
			if got, ok := rewriteFetchURL(u); !ok || !strings.HasSuffix(got.Path, "/.json") {
				t.Errorf("%s: %s", u, got)
			}
		}(i)
	}
	wg.Wait()
}

const redditThread = `[{"kind":"Listing","data":{"children":[{"kind":"t3","data":{"title":"Why is the sky blue?","author":"op","subreddit":"explainlikeimfive","score":120,"num_comments":2,"selftext":"I never understood it.","url":"https://www.reddit.com/r/explainlikeimfive/comments/abc/why/"}}]}},
{"kind":"Listing","data":{"children":[{"kind":"t1","data":{"author":"physicist","score":50,"body":"Rayleigh scattering: shorter wavelengths scatter more.","replies":{"kind":"Listing","data":{"children":[{"kind":"t1","data":{"author":"op","score":3,"body":"Thanks!"}}]}}}}]}}]`

func TestFetchReddit(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	srv, _ := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path != "/r/explainlikeimfive/comments/abc/why/.json" || req.URL.Query().Get("raw_json") != "1" {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=UTF-8")
		fmt.Fprint(w, redditThread)
	})
	r.resolve("www.reddit.com", "127.0.0.1")
	asked := "http://www.reddit.com:" + srvPort(srv) + "/r/explainlikeimfive/comments/abc/why/"
	p, text, _, err := r.f.read(context.Background(), asked, "")
	if err != nil || p.Via != "reddit" || p.Title != "Why is the sky blue?" || p.FinalURL != asked {
		t.Fatalf("thread: %v %+v", err, p)
	}
	for _, want := range []string{"# Why is the sky blue?", "I never understood it.", "Rayleigh scattering", "Thanks!", "u/physicist (50 points)"} {
		if !strings.Contains(text, want) {
			t.Errorf("thread lacks %q:\n%s", want, text)
		}
	}
	if strings.Contains(text, `"kind"`) {
		t.Errorf("raw JSON in the page:\n%s", text)
	}
	if _, _, ok := redditPage(`{"kind":"t3"}`); ok {
		t.Error("not a listing taken")
	}
	if page, title, ok := redditPage(`{"kind":"Listing","data":{"children":[{"kind":"t3","data":{"title":"A post","author":"x","subreddit":"golang","selftext":"<b>body</b>"}}]}}`); !ok || title != "r/golang" || !strings.Contains(page, "&lt;b&gt;body") {
		t.Errorf("subreddit: %v %q %s", ok, title, page)
	}
}
