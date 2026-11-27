package webtools

// fetch_url's extraction: the page's main content with go-trafilatura, the cleaned page instead on hub and list pages, as
// Markdown.

import (
	"bytes"
	"net/url"
	"strings"
	"time"

	"github.com/PuerkitoBio/goquery"
	"github.com/markusmobius/go-trafilatura"
	"golang.org/x/net/html"
	"golang.org/x/net/publicsuffix"

	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// pageExtraction is a page's main content and what it says about itself.
type pageExtraction struct {
	ContentHTML string
	ContentText string
	Title       string
	Date        string
	Sitename    string
	// For the crawl API's metadata.
	Author      string
	Description string
	Language    string
}

const (
	// pageMaxExtractBytes is the largest HTML given to trafilatura (its work
	// grows with the square of the page); a larger page loses its scripts
	// and styles first, and one still larger is given as its text.
	pageMaxExtractBytes = 2 << 20
	// pageMaxContentBytes caps a page's Markdown kept for paging.
	pageMaxContentBytes = 2 << 20
)

// extractMain runs trafilatura on a page that is already UTF-8: parsed here,
// so trafilatura's own charset guess (chardet, which ignores Content-Type)
// never runs. The readability and dom-distiller fallbacks stay off.
func extractMain(rawHTML, pageURL string) *pageExtraction {
	res := &pageExtraction{}
	opts := trafilatura.Options{IncludeImages: false, IncludeLinks: true, EnableFallback: false}
	if u, err := url.Parse(pageURL); err == nil && pageURL != "" {
		opts.OriginalURL = u
	}
	doc, err := html.Parse(strings.NewReader(spaceBlocks(rawHTML)))
	var ex *trafilatura.ExtractResult
	if err == nil {
		ex, err = trafilatura.ExtractDocument(doc, opts)
	}
	if err != nil || ex == nil {
		res.ContentHTML = rawHTML
		res.ContentText = pageBodyText(rawHTML)
		return res
	}
	res.ContentText = ex.ContentText
	res.ContentHTML = rawHTML
	if ex.ContentNode != nil {
		var buf bytes.Buffer
		if html.Render(&buf, ex.ContentNode) == nil {
			res.ContentHTML = buf.String()
		}
	}
	res.Title = ex.Metadata.Title
	res.Date = formatPageDate(ex.Metadata.Date)
	res.Sitename = ex.Metadata.Sitename
	res.Author, res.Description, res.Language = ex.Metadata.Author, ex.Metadata.Description, ex.Metadata.Language
	return res
}

// pageBlockEnds puts a space after the end of each block (and span or time)
// element: trafilatura joins the text of sibling elements it merges into one
// paragraph without one (BBC's cards: "3 days agoWas Neanderthal life…").
var pageBlockEnds = func() *strings.Replacer {
	var pairs []string
	for _, tag := range []string{"div", "p", "h1", "h2", "h3", "h4", "h5", "h6", "li", "section", "article", "header",
		"footer", "td", "th", "tr", "dt", "dd", "figcaption", "blockquote", "time", "span", "label", "button"} {
		pairs = append(pairs, "</"+tag+">", "</"+tag+"> ")
	}
	return strings.NewReplacer(pairs...)
}()

func spaceBlocks(rawHTML string) string { return pageBlockEnds.Replace(rawHTML) }

func formatPageDate(d time.Time) string {
	if d.IsZero() {
		return ""
	}
	return d.Format("2006-01-02")
}

// pageBodyText is the visible text of a page's body, roughly.
func pageBodyText(rawHTML string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawHTML))
	if err != nil {
		return rawHTML
	}
	return strings.TrimSpace(doc.Find("body").Text())
}

// extractPage runs the extraction within the size limit, and takes the
// cleaned page instead when trafilatura kept little of it: on a hub or
// list page (a news section, a topic page) it keeps one block of many, and
// it drops headlines inside link cards.
func extractPage(pageHTML, pageURL string) *pageExtraction {
	return extractPageMax(pageHTML, pageURL, pageMaxExtractBytes)
}

// extractPageMax is extractPage with its own size cap.
func extractPageMax(pageHTML, pageURL string, maxBytes int) *pageExtraction {
	if maxBytes <= 0 {
		maxBytes = pageMaxExtractBytes
	}
	if len(pageHTML) > maxBytes {
		pageHTML = SlimHTML(pageHTML)
	}
	if len(pageHTML) > maxBytes {
		return &pageExtraction{ContentHTML: pageHTML, ContentText: pageBodyText(pageHTML)}
	}
	ext := extractMain(pageHTML, pageURL)
	if body, n, headings := cleanedBody(pageHTML); (n >= minFallbackChars && float64(len(ext.ContentText)) < fallbackShare*float64(n)) ||
		(n >= minHeadingFallbackChars && headingsLost(headings, ext.ContentText)) {
		ext.ContentHTML, ext.ContentText = body, blockText(body)
	}
	return ext
}

// Extraction fallback: a cleaned page of at least minFallbackChars of text
// replaces an extraction that kept less than fallbackShare of it; one of at
// least minHeadingFallbackChars replaces an extraction that kept fewer than
// headingsKeptShare of its headings (when it has minFallbackHeadings).
const (
	minFallbackChars        = 3000
	fallbackShare           = 0.15
	minHeadingFallbackChars = 1500
	minFallbackHeadings     = 6
	headingsKeptShare       = 0.4
)

func headingsLost(headings []string, text string) bool {
	if len(headings) < minFallbackHeadings {
		return false
	}
	kept := 0
	for _, h := range headings {
		if strings.Contains(text, h) {
			kept++
		}
	}
	return float64(kept) < headingsKeptShare*float64(len(headings))
}

// lightBoilerplate is what the extraction fallback removes: page furniture
// only (wider rules, "promo-", "related-", would remove a hub page's items).
const lightBoilerplate = "script, style, noscript, template, svg, iframe, nav, header, footer, aside, form, " +
	"[role='navigation'], [role='banner'], [role='contentinfo'], [class*='cookie' i], [id*='cookie' i], " +
	"[class*='newsletter' i], [class*='social-share' i], [class*='advert' i], [id*='advert' i]"

// cleanedBody is the page's body without its furniture, the length of its
// text and its headings (h1–h4, the first 40 bytes).
func cleanedBody(pageHTML string) (string, int, []string) {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(pageHTML))
	if err != nil {
		return "", 0, nil
	}
	body := doc.Find("body")
	body.Find(lightBoilerplate).Each(func(_ int, s *goquery.Selection) {
		if s.Is("main, article") || s.Find("main, article").Length() > 0 {
			return
		}
		s.Remove()
	})
	h, err := body.Html()
	if err != nil {
		return "", 0, nil
	}
	var headings []string
	body.Find("h1, h2, h3, h4").Each(func(_ int, s *goquery.Selection) {
		if t := strings.Join(strings.Fields(s.Text()), " "); len(t) >= 10 {
			headings = append(headings, textx.CutUTF8(t, 40))
		}
	})
	return h, len(strings.Join(strings.Fields(body.Text()), " ")), headings
}

// SlimHTML drops what text extraction doesn't read (scripts other than
// JSON-LD, styles, noscript, templates, inline SVG, comments), in one pass.
// On modern pages these are most of the bytes.
func SlimHTML(raw string) string {
	z := html.NewTokenizer(strings.NewReader(raw))
	var b strings.Builder
	b.Grow(len(raw) / 2)
	skip := ""
	depth := 0
	for {
		tt := z.Next()
		if tt == html.ErrorToken {
			return b.String()
		}
		switch tt {
		case html.CommentToken:
			continue
		case html.StartTagToken, html.EndTagToken, html.SelfClosingTagToken:
			name, hasAttr := z.TagName()
			tag := string(name)
			if depth > 0 {
				if tag == skip {
					if tt == html.StartTagToken {
						depth++
					} else if tt == html.EndTagToken {
						depth--
					}
				}
				continue
			}
			if tt == html.StartTagToken && dropTag(tag, hasAttr, z) {
				skip, depth = tag, 1
				continue
			}
			b.Write(z.Raw())
		default:
			if depth == 0 {
				b.Write(z.Raw())
			}
		}
	}
}

// dropTag reports whether slimHTML drops a start tag's element. It reads
// the tag's attributes, so it is called once per tag.
func dropTag(tag string, hasAttr bool, z *html.Tokenizer) bool {
	switch tag {
	case "style", "noscript", "template", "svg":
		return true
	case "script":
		for hasAttr {
			var k, v []byte
			k, v, hasAttr = z.TagAttr()
			if string(k) == "type" && strings.Contains(strings.ToLower(string(v)), "ld+json") {
				return false
			}
		}
		return true
	}
	return false
}

// documentMIME reports types a browser downloads or shows in a viewer
// instead of rendering: for Tika, not for the HTML extraction.
func documentMIME(mime string) bool {
	mime = strings.ToLower(strings.TrimSpace(strings.SplitN(mime, ";", 2)[0]))
	switch {
	case mime == "application/pdf", mime == "application/x-pdf", mime == "application/msword",
		mime == "application/rtf", mime == "text/rtf", mime == "application/epub+zip",
		strings.HasPrefix(mime, "application/vnd.openxmlformats-officedocument."),
		strings.HasPrefix(mime, "application/vnd.ms-"),
		strings.HasPrefix(mime, "application/vnd.oasis.opendocument."):
		return true
	}
	return false
}

// Bot protection a page can be.
const (
	challengeNone       = ""
	challengeCloudflare = "cloudflare"
	challengeDataDome   = "datadome"
	challengePerimeterX = "perimeterx"
	challengeAkamai     = "akamai"
	challengeGeneric    = "generic"
	// challengeBlocked is a page with no text whose title is only the
	// site's name: what DataDome, Akamai and others serve a blocked client
	// (and what a page built only by JavaScript looks like without it).
	challengeBlocked = "blocked"
)

// pageSignals is what a fetched page tells about itself.
type pageSignals struct {
	Status  int
	Title   string
	HTML    string
	Text    string // the start of the page's visible text
	TextLen int    // its full length
	Host    string
}

// A challenge or block page has little visible text; a page with more is
// content, whatever scripts it loads.
const (
	challengeTextLimit = 2000
	blankTextLimit     = 50
	markerTextLimit    = 500
)

var challengeTitles = map[string][]string{
	challengeCloudflare: {"just a moment", "attention required! | cloudflare", "cloudflare | attention required", "please wait... | cloudflare"},
	challengeDataDome:   {"datadome"},
	challengePerimeterX: {"px-captcha", "perimeterx"},
	challengeGeneric: {"verifying you are human", "please verify you are a human", "are you a robot", "checking your browser",
		"security check", "access to this page has been denied", "pardon our interruption"},
}

var challengeHTMLMarkers = map[string][]string{
	challengeCloudflare: {"cf-challenge-running", "__cf_chl_jschl_tk__", "cf_chl_opt", "challenges.cloudflare.com", "data-translate=\"checking_browser\""},
	challengeDataDome:   {"dd-blocker", "datadome.co/captcha", "captcha-delivery.com", "window._dd_"},
	challengePerimeterX: {"_pxhost", "px-captcha", "perimeterx.net", "_pxaction"},
}

// akamaiMarkers are on many ordinary pages of Akamai's customers; they mark
// a block only with an error status.
var akamaiMarkers = []string{"_abck", "akam-sw.js", "sec-tc.akamaihd.net"}

// challengeBlockWords in the short text of an error page name a block.
var challengeBlockWords = []string{"cloudflare", "access denied", "blocked", "captcha", "robot", "unusual traffic",
	"automated", "request could not be satisfied", "not a bot"}

// detectChallenge reads a page from its status, title and HTML.
func detectChallenge(status int, title, rawHTML, host string) string {
	text := visibleText(rawHTML)
	return detectChallengeIn(pageSignals{Status: status, Title: title, HTML: rawHTML, Text: text, TextLen: len(text), Host: host})
}

// visibleText is the text of a page's body without scripts and styles, its
// white space collapsed: roughly what a browser shows.
func visibleText(rawHTML string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(rawHTML))
	if err != nil {
		return ""
	}
	body := doc.Find("body")
	body.Find("script, style, noscript, template, svg").Remove()
	return strings.Join(strings.Fields(body.Text()), " ")
}

// detectChallengeIn reports the kind of challenge or block p is, if any.
func detectChallengeIn(p pageSignals) string {
	title := strings.ToLower(strings.TrimSpace(p.Title))
	errorStatus := p.Status == 403 || p.Status == 429 || p.Status == 503
	short := p.TextLen < challengeTextLimit
	if !short && !errorStatus {
		return challengeNone
	}
	htmlLower := strings.ToLower(p.HTML)
	for _, kind := range []string{challengeCloudflare, challengeDataDome, challengePerimeterX, challengeGeneric} {
		for _, m := range challengeTitles[kind] {
			if strings.Contains(title, m) {
				return kind
			}
		}
	}
	if p.TextLen < markerTextLimit {
		for _, kind := range []string{challengeCloudflare, challengeDataDome, challengePerimeterX} {
			for _, m := range challengeHTMLMarkers[kind] {
				if strings.Contains(htmlLower, m) {
					return kind
				}
			}
		}
	}
	if errorStatus && short {
		for _, m := range akamaiMarkers {
			if strings.Contains(htmlLower, m) {
				return challengeAkamai
			}
		}
		text := strings.ToLower(p.Text)
		if strings.Contains(text, "cloudflare") || strings.Contains(htmlLower[:min(len(htmlLower), 4096)], "cloudflare") {
			return challengeCloudflare
		}
		for _, w := range challengeBlockWords {
			if strings.Contains(text, w) || strings.Contains(title, w) {
				return challengeGeneric
			}
		}
	}
	if p.TextLen < blankTextLimit && titleIsSiteName(title, p.Host) && (title != "" || p.TextLen == 0) {
		return challengeBlocked
	}
	return challengeNone
}

// titleIsSiteName reports a title that is empty or only the host's name
// ("researchgate.net", "www.reuters.com").
func titleIsSiteName(title, host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" {
		return false
	}
	if title == "" {
		return true
	}
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		site = host
	}
	t := strings.TrimPrefix(title, "www.")
	return t == strings.TrimPrefix(host, "www.") || t == site
}

// htmlTitle is a page's <title>, from its head.
func htmlTitle(rawHTML string) string {
	z := html.NewTokenizer(strings.NewReader(rawHTML))
	for {
		switch z.Next() {
		case html.ErrorToken:
			return ""
		case html.StartTagToken:
			name, _ := z.TagName()
			switch string(name) {
			case "title":
				if z.Next() == html.TextToken {
					return strings.Join(strings.Fields(string(z.Text())), " ")
				}
				return ""
			case "body":
				return ""
			}
		}
	}
}
