package webtools

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// Size limits. A page or a request is never held in memory whole beyond them:
// the Go side of a crawl needs about 29 times the page's HTML at its peak, and
// trafilatura's work grows with the square of it.
const (
	defaultMaxHTMLBytes    = 5 << 20
	defaultMaxExtractBytes = 2 << 20
	defaultMaxContentBytes = 2 << 20
	maxRequestBodyBytes    = 64 << 10
	maxRequestHeaders      = 20
	maxHeaderValueBytes    = 2048
	maxSelectors           = 50
	maxScripts             = 10
	contextOpenTimeout     = 5 * time.Second
	contextDisposeTimeout  = 5 * time.Second
)

// crawlContext opens a fresh browser context on b for one crawl: no cookies,
// storage, cache or service workers from earlier crawls, none left for later
// ones, and downloads refused. dispose closes it and every tab it opened
// (popups included).
func crawlContext(b *rod.Browser) (inc *rod.Browser, dispose func(), err error) {
	octx, cancel := context.WithTimeout(context.Background(), contextOpenTimeout)
	defer cancel()
	inc, err = b.Context(octx).Incognito()
	if err != nil {
		return nil, nil, err
	}
	inc = inc.Context(context.Background())
	dispose = func() {
		dctx, dcancel := context.WithTimeout(context.Background(), contextDisposeTimeout)
		defer dcancel()
		if err := inc.Context(dctx).Close(); err != nil {
			log.Printf("dispose browser context: %v", err)
		}
	}
	if err := (proto.BrowserSetDownloadBehavior{
		Behavior:         proto.BrowserSetDownloadBehaviorBehaviorDeny,
		BrowserContextID: inc.BrowserContextID,
	}).Call(b.Context(octx)); err != nil {
		dispose()
		return nil, nil, fmt.Errorf("deny downloads: %w", err)
	}
	return inc, dispose, nil
}

// pageHTML returns the page's HTML, at most max characters of it (cut in the
// browser, so a huge DOM never crosses into this process), and whether it
// was cut.
func pageHTML(page *rod.Page, max int) (string, bool, error) {
	if max <= 0 {
		max = defaultMaxHTMLBytes
	}
	res, err := page.Eval(`(max) => {
		const el = document.documentElement;
		const h = el ? el.outerHTML : "";
		return h.length > max ? {html: h.slice(0, max), cut: true} : {html: h, cut: false};
	}`, max)
	if err != nil {
		return "", false, err
	}
	h := res.Value.Get("html").Str()
	cut := res.Value.Get("cut").Bool()
	if len(h) > max {
		h = truncateUTF8(h, max)
		cut = true
	}
	return h, cut, nil
}

// truncateUTF8 cuts s to at most n bytes without splitting a character.
func truncateUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// forbiddenHeader reports request headers a caller may not set: the browser
// owns them (Host, hop-by-hop, Sec-*, Proxy-*), or they would go to every
// host the page loads from (Cookie, Authorization).
func forbiddenHeader(name string) bool {
	n := strings.ToLower(strings.TrimSpace(name))
	if strings.HasPrefix(n, "sec-") || strings.HasPrefix(n, "proxy-") {
		return true
	}
	switch n {
	case "host", "connection", "keep-alive", "te", "trailer", "transfer-encoding", "upgrade",
		"content-length", "expect", "via", "cookie", "cookie2", "set-cookie", "authorization",
		"origin", "accept-encoding", "accept-charset", "access-control-request-headers",
		"access-control-request-method", "date", "dnt", "x-forwarded-for", "x-forwarded-host",
		"x-forwarded-proto", "x-real-ip", "forwarded":
		return true
	}
	return false
}

// checkHeaders validates the caller's request headers.
func checkHeaders(headers map[string]string) error {
	if len(headers) > maxRequestHeaders {
		return fmt.Errorf("at most %d headers", maxRequestHeaders)
	}
	for k, v := range headers {
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("empty header name")
		}
		if forbiddenHeader(k) {
			return fmt.Errorf("header %q cannot be set", k)
		}
		if len(v) > maxHeaderValueBytes {
			return fmt.Errorf("header %q is longer than %d bytes", k, maxHeaderValueBytes)
		}
		if strings.ContainsAny(k+v, "\r\n\x00") {
			return fmt.Errorf("header %q contains a line break", k)
		}
	}
	return nil
}

// usesCallerJS reports whether a request runs the caller's JavaScript.
func usesCallerJS(scripts []string, wait string, jsOnly bool) bool {
	return len(scripts) > 0 || jsOnly || isJSWait(wait)
}

func isJSWait(wait string) bool {
	return strings.HasPrefix(wait, "js:") || strings.HasPrefix(wait, "()") || strings.HasPrefix(wait, "function")
}

// limitBody caps a request body; a larger one fails to decode.
func limitBody(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
}
