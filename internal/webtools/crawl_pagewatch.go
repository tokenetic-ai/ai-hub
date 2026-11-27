package webtools

import (
	"context"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// mainResponse records the main frame's document response: its status, MIME
// type and URL. A subframe's response (an iframe that answers 404) does not
// count.
type mainResponse struct {
	mu     sync.Mutex
	frame  proto.PageFrameID
	status int
	mime   string
	url    string
	seen   chan struct{}
	once   sync.Once
	count  int // main responses seen
}

func watchMainResponse(page *rod.Page) *mainResponse {
	m := &mainResponse{frame: page.FrameID, seen: make(chan struct{})}
	wait := page.EachEvent(func(e *proto.NetworkResponseReceived) {
		if e.Type != proto.NetworkResourceTypeDocument || e.Response == nil {
			return
		}
		if m.frame != "" && e.FrameID != "" && e.FrameID != m.frame {
			return
		}
		m.mu.Lock()
		m.status, m.mime, m.url = e.Response.Status, strings.ToLower(e.Response.MIMEType), e.Response.URL
		m.count++
		m.mu.Unlock()
		m.once.Do(func() { close(m.seen) })
	})
	go wait()
	return m
}

func (m *mainResponse) get() (status int, mime, url string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status, m.mime, m.url
}

// await waits up to d for the main response to be seen (its event can trail
// a navigation that failed because the response was a download).
func (m *mainResponse) await(d time.Duration) {
	select {
	case <-m.seen:
	case <-time.After(d):
	}
}

// DocumentError is a URL whose main response is a document (a PDF without
// ".pdf" in its path, an Office file): answered 415 with the document's
// final URL so the caller can send it to a document extractor.
type DocumentError struct {
	URL         string
	ContentType string
	StatusCode  int
}

func (e *DocumentError) Error() string {
	return fmt.Sprintf("%s is a document (%s)", e.URL, e.ContentType)
}

// trackerPatterns are ad, analytics and tag-manager hosts. Blocking them
// makes pages settle sooner, opens a fraction of the connections through the
// egress proxy, and loses nothing a reader sees. Bot-check providers are not
// in it: blocking their scripts would only make the block certain.
var trackerPatterns = func() []string {
	hosts := []string{
		"doubleclick.net", "googlesyndication.com", "googleadservices.com", "google-analytics.com",
		"googletagmanager.com", "googletagservices.com", "adservice.google.com", "amazon-adsystem.com",
		"adnxs.com", "rubiconproject.com", "pubmatic.com", "openx.net", "casalemedia.com", "criteo.com",
		"criteo.net", "taboola.com", "outbrain.com", "scorecardresearch.com", "quantserve.com",
		"chartbeat.com", "chartbeat.net", "hotjar.com", "moatads.com", "doubleverify.com", "adsrvr.org",
		"bidswitch.net", "smartadserver.com", "connect.facebook.net", "hs-analytics.net", "mixpanel.com",
		"nr-data.net", "permutive.com", "permutive.app", "the-ozone-project.com", "media.net", "adform.net",
		"teads.tv", "yieldmo.com", "sharethrough.com", "indexww.com", "lijit.com", "33across.com",
		"gumgum.com", "2mdn.net", "adsafeprotected.com", "imrworldwide.com", "dotmetrics.net",
		"speedcurve.com", "webcontentassessor.com", "clarity.ms", "bat.bing.com", "analytics.tiktok.com",
		"snap.licdn.com", "ads.linkedin.com", "pixel.wp.com", "stats.wp.com", "sb.scorecardresearch.com",
	}
	out := make([]string, 0, 2*len(hosts))
	for _, h := range hosts {
		out = append(out, "*://"+h+"/*", "*://*."+h+"/*")
	}
	return out
}()

// blockTrackers stops the page's requests to trackerPatterns (non-fatal).
func blockTrackers(page *rod.Page) {
	if err := (proto.NetworkEnable{}).Call(page); err != nil {
		log.Printf("block trackers: network enable: %v (non-fatal)", err)
		return
	}
	if err := (proto.NetworkSetBlockedURLs{Urls: trackerPatterns}).Call(page); err != nil {
		log.Printf("block trackers: %v (non-fatal)", err)
	}
}

// pageSignals reads the title and the visible text of a rendered page. A
// page whose text cannot be read is taken as long (never a challenge for
// lack of text).
type pageText struct {
	Title   string
	Text    string
	TextLen int
}

func readPageText(page *rod.Page) pageText {
	// Text nodes outside scripts and styles, without innerText's layout
	// (which takes seconds on very deep pages).
	res, err := page.Eval(`() => {
		const b = document.body;
		let len = 0, text = "";
		if (b) {
			const skip = {SCRIPT: 1, STYLE: 1, NOSCRIPT: 1, TEMPLATE: 1};
			const w = document.createTreeWalker(b, NodeFilter.SHOW_TEXT, {acceptNode: n =>
				n.parentNode && skip[n.parentNode.nodeName] ? NodeFilter.FILTER_REJECT : NodeFilter.FILTER_ACCEPT});
			for (let n = w.nextNode(); n && len < 100000; n = w.nextNode()) {
				const t = n.nodeValue.trim();
				if (!t) continue;
				len += t.length + 1;
				if (text.length < 3000) text += t + " ";
			}
		}
		return {title: document.title || "", text: text.slice(0, 3000), len: len};
	}`)
	if err != nil {
		title, terr := page.Eval(`() => document.title`)
		pt := pageText{TextLen: challengeTextLimit}
		if terr == nil && title != nil {
			pt.Title = title.Value.Str()
		}
		return pt
	}
	return pageText{Title: res.Value.Get("title").Str(), Text: res.Value.Get("text").Str(), TextLen: res.Value.Get("len").Int()}
}

// documentShown is a DocumentError when the page shows a document in a
// viewer (its document's content type), for a response event that came late.
func documentShown(page *rod.Page, target string) error {
	res, err := page.Eval(`() => document.contentType || ""`)
	if err != nil || res == nil {
		return nil
	}
	if mime := strings.ToLower(res.Value.Str()); documentMIME(mime) {
		u, _ := page.Eval(`() => location.href`)
		final := target
		if u != nil && u.Value.Str() != "" {
			final = u.Value.Str()
		}
		return &DocumentError{URL: final, ContentType: mime, StatusCode: 200}
	}
	return nil
}

// documentResponse is a DocumentError when the main response was a document.
func documentResponse(m *mainResponse, target string) error {
	status, mime, u := m.get()
	if !documentMIME(mime) {
		return nil
	}
	return &DocumentError{URL: firstNonEmpty(u, target), ContentType: mime, StatusCode: status}
}

// retryNavigationLeft is the least time left for a navigation to be retried.
const retryNavigationLeft = 8 * time.Second

// transientNetError reports navigation errors a second try may not repeat.
func transientNetError(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	for _, code := range []string{"ERR_TUNNEL_CONNECTION_FAILED", "ERR_CONNECTION_RESET", "ERR_CONNECTION_CLOSED",
		"ERR_NAME_NOT_RESOLVED", "ERR_NETWORK_CHANGED", "ERR_PROXY_CONNECTION_FAILED", "ERR_EMPTY_RESPONSE",
		"ERR_TIMED_OUT", "ERR_CONNECTION_TIMED_OUT"} {
		if strings.Contains(msg, code) {
			return true
		}
	}
	return false
}

func enoughLeft(ctx context.Context, d time.Duration) bool {
	deadline, ok := ctx.Deadline()
	return !ok || time.Until(deadline) > d
}

// responses is how many main-frame document responses were seen.
func (m *mainResponse) responses() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.count
}

// Waiting for a self-solving challenge: at most challengeWait, and only with
// challengeWaitLeft of the request's deadline left.
const (
	challengeWait     = 10 * time.Second
	challengeWaitLeft = 8 * time.Second
	challengePoll     = 500 * time.Millisecond
)

// selfSolving reports challenges a browser can pass without a person:
// JavaScript checks. DataDome's and PerimeterX's are captchas.
func selfSolving(k ChallengeKind) bool {
	return k == ChallengeCloudflare || k == ChallengeAkamai || k == ChallengeGeneric || k == ChallengeBlocked
}

// awaitChallenge waits for a challenge page to be replaced: a new main
// response, or the page no longer reading as a challenge. It reports whether
// that happened; the page has then been given a moment to settle.
func awaitChallenge(ctx context.Context, page *rod.Page, main *mainResponse, host string) bool {
	limit := challengeWait
	if d, ok := ctx.Deadline(); ok {
		limit = min(limit, time.Until(d)-3*time.Second)
	}
	start := main.responses()
	stop := time.Now().Add(limit)
	for time.Now().Before(stop) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(challengePoll):
		}
		replaced := main.responses() != start
		if !replaced {
			t := readPageText(page)
			status, _, _ := main.get()
			replaced = DetectChallengeIn(PageSignals{Status: status, Title: t.Title, Text: t.Text, TextLen: t.TextLen, Host: host}) == ChallengeNone
		}
		if replaced {
			_ = applyWaitBounded(page, "stable", time.Until(stop)+3*time.Second, 3*time.Second)
			return true
		}
	}
	return false
}
