package webtools

import (
	"context"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// Every crawl runs in a fresh browser context (limits.go), so nothing a page
// stores reaches the next crawl, except the bot-protection pass cookies kept
// here: the cookie Cloudflare, Akamai, DataDome, PerimeterX or Imperva sets
// once a browser has passed its check. Without them every visit is a first
// visit and is challenged again (NEJM, IEEE Xplore). They carry no user data:
// they vouch for this browser and IP, which are the same for every crawl.

// clearanceTTL bounds how long a pass cookie without its own expiry is kept.
const clearanceTTL = 30 * time.Minute

// maxClearanceCookies bounds the jar (it starts over when full).
const maxClearanceCookies = 5000

func clearanceCookie(name string) bool {
	n := strings.ToLower(name)
	switch n {
	case "cf_clearance", "__cf_bm", "_cfuvid", "_abck", "bm_sz", "ak_bmsc", "bm_sv", "bm_mi", "datadome", "reese84":
		return true
	}
	return strings.HasPrefix(n, "_px") || strings.HasPrefix(n, "incap_ses_") || strings.HasPrefix(n, "visid_incap_") ||
		strings.HasPrefix(n, "nlbi_")
}

type clearanceJar struct {
	mu      sync.Mutex
	cookies map[string]keptCookie // domain|path|name
}

type keptCookie struct {
	c       proto.NetworkCookie
	expires time.Time
}

// save keeps the pass cookies among cookies.
func (j *clearanceJar) save(cookies []*proto.NetworkCookie, now time.Time) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.cookies == nil || len(j.cookies) >= maxClearanceCookies {
		j.cookies = map[string]keptCookie{}
	}
	for _, c := range cookies {
		if c == nil || !clearanceCookie(c.Name) || c.Value == "" {
			continue
		}
		expires := now.Add(clearanceTTL)
		if !c.Session && c.Expires > 0 {
			expires = time.Unix(int64(c.Expires), 0)
		}
		if !expires.After(now) {
			continue
		}
		j.cookies[c.Domain+"|"+c.Path+"|"+c.Name] = keptCookie{c: *c, expires: expires}
	}
}

// forHost is the kept pass cookies a request to host would carry.
func (j *clearanceJar) forHost(host string, now time.Time) []*proto.NetworkCookieParam {
	host = strings.ToLower(strings.SplitN(host, ":", 2)[0])
	j.mu.Lock()
	defer j.mu.Unlock()
	var out []*proto.NetworkCookieParam
	for key, k := range j.cookies {
		if !k.expires.After(now) {
			delete(j.cookies, key)
			continue
		}
		d := strings.ToLower(strings.TrimPrefix(k.c.Domain, "."))
		if host != d && !strings.HasSuffix(host, "."+d) {
			continue
		}
		out = append(out, &proto.NetworkCookieParam{
			Name: k.c.Name, Value: k.c.Value, Domain: k.c.Domain, Path: k.c.Path, Secure: k.c.Secure,
			HTTPOnly: k.c.HTTPOnly, SameSite: k.c.SameSite, Expires: proto.TimeSinceEpoch(k.expires.Unix()),
		})
	}
	return out
}

// giveClearance sets the kept pass cookies for host in the crawl's context.
func (j *clearanceJar) giveClearance(browser, crawl *rod.Browser, host string) {
	cookies := j.forHost(host, time.Now())
	if len(cookies) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := (proto.StorageSetCookies{Cookies: cookies, BrowserContextID: crawl.BrowserContextID}).Call(browser.Context(ctx)); err != nil {
		log.Printf("clearance cookies: set: %v (non-fatal)", err)
	}
}

// keepClearance saves the crawl context's pass cookies before it is disposed.
func (j *clearanceJar) keepClearance(browser, crawl *rod.Browser) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	res, err := (proto.StorageGetCookies{BrowserContextID: crawl.BrowserContextID}).Call(browser.Context(ctx))
	if err != nil {
		return
	}
	j.save(res.Cookies, time.Now())
}
