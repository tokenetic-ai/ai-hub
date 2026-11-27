package webtools

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/htmlmd"
)

func TestExtractMain(t *testing.T) {
	page := `<html><head><title>Test Article</title></head><body>
		<article>
			<h1>Test Article</h1>
			<p>This is a well-formed article with enough content to be extracted by trafilatura.
			It needs several paragraphs of meaningful text to trigger proper extraction.</p>
			<p>The extraction library looks for article-like content with sufficient text density.
			Without enough content, it may fall back to raw HTML processing.</p>
			<p>Adding more paragraphs helps ensure the content extraction engine identifies this
			as a proper article rather than boilerplate content.</p>
		</article>
	</body></html>`
	ext := extractMain(page, "https://example.com/article")
	if ext.ContentText == "" || !strings.Contains(ext.ContentHTML, "well-formed article") || ext.Title != "Test Article" {
		t.Fatalf("article: %+v", ext)
	}
	for _, in := range [][2]string{{"", ""}, {`<html><body><div>Just a simple div with text</div></body></html>`, ""},
		{`<html><body><p>Content</p></body></html>`, "://bad-url"}, {"<<<not html>>>", "https://example.com/"}} {
		if ext := extractMain(in[0], in[1]); ext == nil {
			t.Errorf("%q: nil", in[0])
		}
	}
	if got := formatPageDate(time.Date(2024, 3, 15, 0, 0, 0, 0, time.UTC)); got != "2024-03-15" || formatPageDate(time.Time{}) != "" {
		t.Errorf("formatPageDate: %q", got)
	}
	if got := pageBodyText(`<html><body><div><span>Nested <b>text</b></span></div></body></html>`); got != "Nested text" {
		t.Errorf("pageBodyText: %q", got)
	}
}

func TestDetectChallenge(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		title  string
		html   string
		want   string
	}{
		{"clean page", 200, "Example Domain", "<html><body>hello</body></html>", challengeNone},
		{"cf just-a-moment", 200, "Just a moment...", "<html></html>", challengeCloudflare},
		{"cf attention-required", 403, "Attention Required! | Cloudflare", "<html></html>", challengeCloudflare},
		{"cf body marker", 200, "Loading", `<html><body><div id="cf-challenge-running"></div></body></html>`, challengeCloudflare},
		{"cf challenges url", 200, "Loading", `<script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script>`, challengeCloudflare},
		{"datadome marker", 403, "Access Denied", `<html><div class="dd-blocker"></div></html>`, challengeDataDome},
		{"perimeterx marker", 403, "Access Denied", `<html><div class="px-captcha"></div></html>`, challengePerimeterX},
		{"akamai abck", 403, "Access Denied", `<html><script>cookieAbck = "_abck"</script></html>`, challengeAkamai},
		{"verifying you are human", 200, "Verifying you are human", "<html></html>", challengeGeneric},
		{"403 with cloudflare in body", 403, "", "<html>cloudflare error</html>", challengeCloudflare},
		{"503 plain", 503, "Service Unavailable", "<html>down for maintenance</html>", challengeNone},
		{"legit page with verifying word", 200, "How to verify a checksum", "<html><body>guide</body></html>", challengeNone},
	} {
		if got := detectChallenge(tc.status, tc.title, tc.html, "example.com"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestChallengeDetectionReadsTheVisibleText(t *testing.T) {
	long := strings.Repeat("Lithium-ion recycling recovers cobalt and nickel from spent cells. ", 60)
	for _, tc := range []struct {
		name string
		p    pageSignals
		want string
	}{
		{"article with a Turnstile comment form", pageSignals{Status: 200, Title: "Battery recycling explained",
			HTML: `<article>…</article><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script>`, Text: long, TextLen: len(long)}, challengeNone},
		{"book titled Just a Moment", pageSignals{Status: 200, Title: "Just a Moment: A Memoir", Text: long, TextLen: len(long)}, challengeNone},
		{"article about DataDome", pageSignals{Status: 200, Title: "How DataDome detects bots",
			HTML: `<p>datadome</p><script src="https://js.datadome.co/tags.js"></script>`, Text: long, TextLen: len(long)}, challengeNone},
		{"short article with a Turnstile comment form", pageSignals{Status: 200, Title: "Battery note",
			HTML: `<script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script>`, Text: long[:1200], TextLen: 1200}, challengeNone},
		{"PerimeterX snippet on a shop page", pageSignals{Status: 200, Title: "Workwear", HTML: `<script>window._pxAppId="x"; _pxhost</script>`,
			Text: long, TextLen: len(long)}, challengeNone},
		{"Akamai cookie on an ordinary page", pageSignals{Status: 200, Title: "Shop", HTML: `<script>_abck</script>`, Text: "Welcome", TextLen: 7, Host: "shop.example"}, challengeNone},
		{"Cloudflare interstitial", pageSignals{Status: 403, Title: "Just a moment...", Text: "Checking your browser", TextLen: 21}, challengeCloudflare},
		{"Turnstile page with no content", pageSignals{Status: 200, Title: "Loading", HTML: `<script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script>`, TextLen: 0, Host: "x.example"}, challengeCloudflare},
		{"blank block titled with the domain", pageSignals{Status: 200, Title: "researchgate.net", TextLen: 0, Host: "www.researchgate.net"}, challengeBlocked},
		{"blank block titled with the host", pageSignals{Status: 403, Title: "www.reuters.com", TextLen: 0, Host: "www.reuters.com"}, challengeBlocked},
		{"untitled empty page", pageSignals{Status: 200, Title: "", TextLen: 0, Host: "www.saksfifthavenue.com"}, challengeBlocked},
		{"untitled short page", pageSignals{Status: 200, Title: "", Text: "set", TextLen: 3, Host: "127.0.0.1:8080"}, challengeNone},
		{"short real page", pageSignals{Status: 200, Title: "Hacker News", Text: "Hacker News new | past", TextLen: 22, Host: "news.ycombinator.com"}, challengeNone},
		{"403 access denied", pageSignals{Status: 403, Title: "Access Denied", Text: "You don't have permission. Reference #18.1", TextLen: 45, Host: "www.example.com"}, challengeGeneric},
		{"404 page", pageSignals{Status: 404, Title: "Not found", Text: "Sorry, this page does not exist.", TextLen: 32, Host: "example.com"}, challengeNone},
	} {
		if got := detectChallengeIn(tc.p); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := visibleText(`<html><head><title>x</title></head><body><script>var a = "hidden";</script><p>Shown  text</p><style>.a{}</style></body></html>`); got != "Shown text" {
		t.Errorf("visibleText = %q", got)
	}
}

func longArticle() string {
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

func TestFocusKeepsRelevantBlocksWithStructure(t *testing.T) {
	out := focusHTML(longArticle(), "cost of battery recycling routes")
	for _, want := range []string{
		"<h1>Battery recycling routes</h1>", "<h2>Costs</h2>", "<h2>Company history</h2>", // every heading, matched or not
		"Hydrometallurgical recycling, according to the study", // "recycling," with a comma
		"<td>$900</td>", "<td>Pyrometallurgy</td>", // the whole table, not single cells
		"Context after the table",  // a neighbour
		"Direct recycled cathodes", // "recycled" matches "recycling"
		"<li>Second item</li>",     // the whole list
		focusGapHTML,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("filtered content lacks %q", want)
		}
	}
	if strings.Contains(out, "Unrelated history paragraph 10<") {
		t.Errorf("filter kept an unrelated paragraph far from any match")
	}
	if len(out) > len(longArticle())/2 {
		t.Errorf("filter kept %d of %d bytes", len(out), len(longArticle()))
	}
}

func TestFocusKeepsShortPagesAndUnmatchedPagesWhole(t *testing.T) {
	short := "<article><p>One short paragraph on something else.</p></article>"
	if got := focusHTML(short, "battery recycling"); got != short {
		t.Fatalf("a short page was filtered: %s", got)
	}
	page := longArticle()
	if got := focusHTML(page, "quantum chromodynamics lattice"); got != page {
		t.Fatalf("a page the query doesn't match was cut down instead of kept whole")
	}
	if got := focusHTML(page, "cathodes"); !strings.Contains(got, "Direct recycled cathodes") || len(got) < bm25MinKeptChars {
		t.Fatalf("a single match kept %d bytes", len(got))
	}
	for _, q := range []string{"", "the of and"} {
		if got := focusHTML(page, q); got != page {
			t.Errorf("query %q changed the page", q)
		}
	}
	if got := focusHTML("<<<not html>>>", "query"); got == "" {
		t.Error("broken HTML lost")
	}
}

// focusText is the same filter on a document's text (Tika's Markdown).
func TestFocusText(t *testing.T) {
	var b strings.Builder
	b.WriteString("# Battery recycling routes\n\n")
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&b, "Unrelated history paragraph %d about the founding of the company and its offices in many cities.\n\n", i)
	}
	b.WriteString("## Costs\n\nHydrometallurgical recycling costs less per tonne.\n\n| Route | Cost |\n|---|---|\n| Hydro | $900 |\n\n")
	for i := 0; i < 80; i++ {
		fmt.Fprintf(&b, "More unrelated text %d on marketing, offices, staff and logistics around the globe.\n\n", i)
	}
	out := focusText(b.String(), "recycling cost")
	for _, want := range []string{"# Battery recycling routes", "## Costs", "Hydrometallurgical recycling", "| Hydro | $900 |", focusGap} {
		if !strings.Contains(out, want) {
			t.Errorf("focused text lacks %q", want)
		}
	}
	if strings.Contains(out, "paragraph 40 ") || len(out) > b.Len()/2 {
		t.Errorf("focused text kept %d of %d bytes", len(out), b.Len())
	}
	if focusText("short", "x y") != "short" {
		t.Error("short text changed")
	}
}

func TestStemsMatchWordForms(t *testing.T) {
	for _, p := range [][2]string{{"recycling", "recycled"}, {"recycle", "recycling"}, {"batteries", "battery"}, {"processes", "process"}, {"cases", "case"}} {
		if pageStem(p[0]) != pageStem(p[1]) {
			t.Errorf("stem(%q)=%q, stem(%q)=%q", p[0], pageStem(p[0]), p[1], pageStem(p[1]))
		}
	}
	if got := queryTerms("How do the costs of recycling compare vs. landfill?"); strings.Join(got, ",") != "cost,recycl,compar,landfill" {
		t.Errorf("queryTerms = %v", got)
	}
}

// A news index whose every item is a link card (BBC's markup): trafilatura
// keeps the descriptions and drops the headlines.
func TestHubPageKeepsItsItems(t *testing.T) {
	var b strings.Builder
	b.WriteString(`<html><head><title>Science</title></head><body><header><nav><a href="/">Home</a> <a href="/news">News</a></nav></header><main><h1>Science &amp; Environment</h1><div class="grid">`)
	for i := 0; i < 20; i++ {
		fmt.Fprintf(&b, `<div data-testid="card"><a href="/news/articles/c%d"><div class="card"><div class="img"><img src="x.jpg" alt=""></div><div data-testid="card-text-wrapper"><div><div><h2 data-testid="card-headline">Reef study %d finds coral recovers after bleaching</h2></div></div><p data-testid="card-description">Scientists measured heat stress on reef %d over ten years and report recovery rates.</p><div><span>%d days ago</span></div></div></div></a></div>`, i, i, i, i+1)
	}
	b.WriteString(`</div></main><footer>Footer links</footer></body></html>`)
	ext := extractPage(b.String(), "https://www.bbc.com/news/science_and_environment")
	if n := strings.Count(ext.ContentText, "Reef study"); n < 18 {
		t.Fatalf("a news index kept %d of 20 headlines:\n%s", n, ext.ContentText)
	}
	if md := htmlmd.PageMarkdown(ext.ContentHTML, "https://www.bbc.com/news/science_and_environment"); strings.Contains(md, "Footer links") || !strings.Contains(md, "https://www.bbc.com/news/articles/c3") {
		t.Errorf("hub markdown:\n%.600s", md)
	}
}

func TestExtractionKeepsWordBoundariesBetweenCards(t *testing.T) {
	long := strings.Repeat("Researchers measured the heat stress on coral reefs over ten years and found recovery. ", 8)
	page := "<html><body><main><article><p>" + long + "</p><p><span>3 days ago</span><span>Neanderthal wound suggests fighting</span></p><p>" + long + "</p></article></main></body></html>"
	if ext := extractMain(page, "https://example.com/science"); strings.Contains(ext.ContentText, "agoNeanderthal") {
		t.Fatalf("words of neighbouring blocks run together:\n%s", ext.ContentText)
	}
}

func TestSlimHTMLKeepsTextAndJSONLD(t *testing.T) {
	in := `<!DOCTYPE html><html><head><title>Cells</title>
<script>var big = "` + strings.Repeat("x", 1000) + `";</script>
<script type="application/ld+json">{"@type":"Article","author":"Ada"}</script>
<style>.a{color:red}</style><!-- comment --></head>
<body><svg><g><svg><path d="M0"/></svg></g></svg><noscript>enable js</noscript>
<template><p>hidden</p></template><p>Visible <b>text</b></p></body></html>`
	out := SlimHTML(in)
	for _, gone := range []string{"var big", "color:red", "comment", "<path", "enable js", "hidden"} {
		if strings.Contains(out, gone) {
			t.Errorf("slimHTML kept %q:\n%s", gone, out)
		}
	}
	for _, kept := range []string{"<title>Cells</title>", `"author":"Ada"`, "Visible <b>text</b>", "<!DOCTYPE html>"} {
		if !strings.Contains(out, kept) {
			t.Errorf("slimHTML dropped %q:\n%s", kept, out)
		}
	}
}

// A page whose HTML stays above the extraction limit after slimming is
// given as its text, without the quadratic extraction.
func TestHugePageSkipsExtraction(t *testing.T) {
	var b bytes.Buffer
	b.WriteString("<html><body><article>")
	for i := 0; b.Len() < pageMaxExtractBytes+(256<<10); i++ {
		fmt.Fprintf(&b, "<p>Paragraph %d about lithium recovery from spent cells.</p>", i)
	}
	b.WriteString("<p>Paragraph LAST</p></article></body></html>")
	start := time.Now()
	ext := extractPage(b.String(), "https://example.com/")
	if !strings.Contains(ext.ContentText, "Paragraph LAST") {
		t.Fatalf("the page's text is missing (%d bytes)", len(ext.ContentText))
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Fatalf("a %d-byte page took %v", b.Len(), d)
	}
}

func TestDocumentMIMETypes(t *testing.T) {
	for _, m := range []string{"application/pdf", "application/pdf; charset=binary", "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "application/msword", "application/vnd.ms-excel", "APPLICATION/PDF"} {
		if !documentMIME(m) {
			t.Errorf("%s not taken for a document", m)
		}
	}
	for _, m := range []string{"text/html", "application/json", "image/png", "text/plain", ""} {
		if documentMIME(m) {
			t.Errorf("%s taken for a document", m)
		}
	}
	if htmlTitle(`<html><head><title> A &amp; B </title></head></html>`) != "A & B" || htmlTitle(`<html><body><title>no</title></body></html>`) != "" {
		t.Error("htmlTitle")
	}
}

// The focus filter runs on the extracted content: the menu around the
// article never comes through, and the table and headings survive.
func TestFocusRunsOnTheExtractedContent(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	page := "<html><head><title>Routes</title></head><body><nav>" + strings.Repeat("<a href='/x'>menu item recycling</a> ", 50) +
		"</nav>" + longArticle() + "<footer>footer recycling links</footer></body></html>"
	srv, hits := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, page)
	})
	_, text, _, err := r.f.read(context.Background(), srv.URL+"/a", "cost of battery recycling routes")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, "$900") || !strings.Contains(text, "Costs") || !strings.Contains(text, focusGap) {
		t.Fatalf("focused markdown lost the table, the heading or the gap marker:\n%s", text)
	}
	if strings.Contains(text, "menu item") || strings.Contains(text, "Unrelated history paragraph 10 ") {
		t.Fatalf("focus didn't run on the extracted content:\n%s", text)
	}
	// The same page with another focus comes from the cache.
	if _, again, cached, err := r.f.read(context.Background(), srv.URL+"/a", "cathodes"); err != nil || !cached || !strings.Contains(again, "cathodes") || hits.Load() != 1 {
		t.Fatalf("second focus: cached %v, %d hits, %v", cached, hits.Load(), err)
	}
}
