package webtools

// The search behind the chat's web_search tool: a SearXNG server the admin
// runs (deploy/docker-compose.yml has one, and Settings can start it),
// asked through its JSON API (GET /search?format=json). SearXNG asks the
// search engines, merges their results and ranks them; AI Hub only reads
// the answer.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// searchRequestTimeout bounds one request to SearXNG, which itself waits
	// for its engines (a few seconds by default).
	searchRequestTimeout = 20 * time.Second
	// searchMaxResponseBytes caps how much of SearXNG's answer is read.
	searchMaxResponseBytes = 4 << 20
	searchCacheTTL         = 10 * time.Minute
	searchCacheMax         = 200
)

// searchTimeRanges are the time_range values SearXNG takes.
var searchTimeRanges = map[string]bool{"day": true, "week": true, "month": true, "year": true}

// searchQuery is one web_search, as sent to SearXNG.
type searchQuery struct {
	Query      string
	Lang       string // "all" or a code like en, de-DE
	SafeSearch int    // 0 off, 1 moderate, 2 strict
	TimeRange  string // "", day, week, month or year
}

func (q searchQuery) key() string {
	return strings.Join([]string{strings.ToLower(q.Query), q.Lang, strconv.Itoa(q.SafeSearch), q.TimeRange}, "\x00")
}

type searchHit struct {
	Title   string
	URL     string
	Snippet string
	Date    *time.Time
}

type searchAnswer struct {
	Answer string
	URL    string
}

type searchInfoboxURL struct {
	Title string `json:"title"`
	URL   string `json:"url"`
}

type searchInfobox struct {
	Name    string
	Content string
	URLs    []searchInfoboxURL
}

// searchUnresponsive is an engine SearXNG couldn't get an answer from.
type searchUnresponsive struct {
	Engine string
	Reason string
}

// searchOutcome is SearXNG's answer, or Err when there was none.
type searchOutcome struct {
	Hits         []searchHit
	Answers      []searchAnswer
	Infoboxes    []searchInfobox
	Unresponsive []searchUnresponsive
	Err          error
}

// webSearcher asks one SearXNG server, remembers recent answers and counts
// how it went, for Settings.
type webSearcher struct {
	base   *url.URL
	client *http.Client
	cache  *searchCache

	mu                 sync.Mutex
	requests, failures int
	lastOK, lastErrAt  time.Time
	lastErr            string
}

func newWebSearcher(base string) *webSearcher {
	u, _ := url.Parse(strings.TrimRight(base, "/")) // checked by config
	return &webSearcher{base: u, cache: newSearchCache(searchCacheTTL, searchCacheMax), client: &http.Client{
		Timeout: searchRequestTimeout,
		Transport: &http.Transport{
			// SearXNG is reached directly, whatever HTTP(S)_PROXY says.
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
			ResponseHeaderTimeout: searchRequestTimeout,
			MaxIdleConnsPerHost:   4,
			IdleConnTimeout:       60 * time.Second,
		},
		// A redirect means the address is wrong (a login page, http to
		// https): say so rather than follow it somewhere else.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

func (s *webSearcher) search(ctx context.Context, q searchQuery) searchOutcome {
	if out, ok := s.cache.get(q.key()); ok {
		return out
	}
	out := s.ask(ctx, q)
	s.mu.Lock()
	s.requests++
	if out.Err != nil {
		s.failures++
		s.lastErr, s.lastErrAt = out.Err.Error(), time.Now()
	} else {
		s.lastOK = time.Now()
	}
	s.mu.Unlock()
	if out.Err == nil && len(out.Hits)+len(out.Answers)+len(out.Infoboxes) > 0 {
		s.cache.put(q.key(), out)
	}
	return out
}

// searxngAnswer is the part of SearXNG's JSON answer web_search reads.
type searxngAnswer struct {
	Results []struct {
		Title         string `json:"title"`
		URL           string `json:"url"`
		Content       string `json:"content"`
		PublishedDate string `json:"publishedDate"`
	} `json:"results"`
	Answers   []json.RawMessage `json:"answers"` // strings, or {"answer": ..., "url": ...}
	Infoboxes []struct {
		Infobox string             `json:"infobox"`
		Content string             `json:"content"`
		URLs    []searchInfoboxURL `json:"urls"`
	} `json:"infoboxes"`
	Unresponsive [][]any `json:"unresponsive_engines"` // [engine, reason]
}

func (s *webSearcher) ask(ctx context.Context, q searchQuery) searchOutcome {
	v := url.Values{"q": {q.Query}, "format": {"json"}, "safesearch": {strconv.Itoa(q.SafeSearch)}, "categories": {"general"}, "pageno": {"1"}}
	if q.Lang != "" && q.Lang != "all" {
		v.Set("language", q.Lang)
	}
	if q.TimeRange != "" {
		v.Set("time_range", q.TimeRange)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.base.String()+"/search?"+v.Encode(), nil)
	if err != nil {
		return searchOutcome{Err: err}
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "AIHub/1.0 (+https://tokenetic.ai)")
	resp, err := s.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return searchOutcome{Err: ctx.Err()}
		}
		return searchOutcome{Err: fmt.Errorf("SearXNG at %s isn't answering (%s); start it (Settings, Web tools, Start with Docker) or check web_tools.search.url", s.base.Host, shortNetErr(err))}
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusForbidden:
		return searchOutcome{Err: errors.New("SearXNG refused the JSON format: add json to search.formats in its settings.yml (the one AI Hub's Docker setup uses has it)")}
	case resp.StatusCode == http.StatusTooManyRequests:
		return searchOutcome{Err: errors.New("SearXNG's limiter blocked AI Hub: turn server.limiter off in its settings.yml, which a private server doesn't need")}
	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		return searchOutcome{Err: fmt.Errorf("SearXNG answered with a redirect to %s: check web_tools.search.url", resp.Header.Get("Location"))}
	case resp.StatusCode != http.StatusOK:
		return searchOutcome{Err: fmt.Errorf("SearXNG answered %s", resp.Status)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, searchMaxResponseBytes))
	if err != nil {
		return searchOutcome{Err: fmt.Errorf("reading SearXNG's answer: %w", err)}
	}
	var a searxngAnswer
	if err := json.Unmarshal(body, &a); err != nil {
		return searchOutcome{Err: errors.New("SearXNG sent an answer AI Hub can't read; is web_tools.search.url a SearXNG server?")}
	}
	return a.outcome()
}

func (a searxngAnswer) outcome() searchOutcome {
	var out searchOutcome
	seen := map[string]bool{}
	for _, r := range a.Results {
		u, err := url.Parse(r.URL)
		if r.URL == "" || err != nil || (u.Scheme != "http" && u.Scheme != "https") || seen[r.URL] {
			continue
		}
		seen[r.URL] = true
		h := searchHit{Title: strings.TrimSpace(r.Title), URL: r.URL, Snippet: strings.TrimSpace(r.Content), Date: parseSearchDate(r.PublishedDate)}
		if h.Title == "" {
			h.Title = u.Host
		}
		out.Hits = append(out.Hits, h)
	}
	for _, raw := range a.Answers {
		var text string
		if json.Unmarshal(raw, &text) == nil {
			if text = strings.TrimSpace(text); text != "" {
				out.Answers = append(out.Answers, searchAnswer{Answer: text})
			}
			continue
		}
		var o struct {
			Answer string `json:"answer"`
			URL    string `json:"url"`
		}
		if json.Unmarshal(raw, &o) == nil && strings.TrimSpace(o.Answer) != "" {
			out.Answers = append(out.Answers, searchAnswer{Answer: strings.TrimSpace(o.Answer), URL: o.URL})
		}
	}
	for _, b := range a.Infoboxes {
		if strings.TrimSpace(b.Infobox) == "" && strings.TrimSpace(b.Content) == "" {
			continue
		}
		out.Infoboxes = append(out.Infoboxes, searchInfobox{Name: strings.TrimSpace(b.Infobox), Content: strings.TrimSpace(b.Content), URLs: b.URLs})
	}
	for _, u := range a.Unresponsive {
		if len(u) == 0 {
			continue
		}
		e := searchUnresponsive{Engine: fmt.Sprint(u[0])}
		if len(u) > 1 {
			e.Reason = fmt.Sprint(u[1])
		}
		out.Unresponsive = append(out.Unresponsive, e)
	}
	return out
}

// parseSearchDate reads publishedDate as SearXNG writes it (Python's
// isoformat, with or without a zone); nil when there is none.
func parseSearchDate(s string) *time.Time {
	s = strings.TrimSpace(s)
	if s == "" || s == "None" {
		return nil
	}
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999", "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02"} {
		if t, err := time.Parse(layout, s); err == nil && t.Year() > 1900 {
			return &t
		}
	}
	return nil
}

// shortNetErr is a network error without the request's whole URL.
func shortNetErr(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "it took too long"
	case strings.Contains(err.Error(), "connection refused"):
		return "connection refused"
	case strings.Contains(err.Error(), "no such host"):
		return "no such host"
	}
	return err.Error()
}

func (s *webSearcher) stats() (requests, failures int, lastOK, lastErrAt time.Time, lastErr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.requests, s.failures, s.lastOK, s.lastErrAt, s.lastErr
}

// searchCache keeps recent answers, so a model asking the same thing again
// in one reply (or a regenerated reply) doesn't search again.
type searchCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	max     int
	entries map[string]searchCacheEntry
}

type searchCacheEntry struct {
	out searchOutcome
	at  time.Time
}

func newSearchCache(ttl time.Duration, max int) *searchCache {
	return &searchCache{ttl: ttl, max: max, entries: map[string]searchCacheEntry{}}
}

func (c *searchCache) get(key string) (searchOutcome, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok || time.Since(e.at) > c.ttl {
		delete(c.entries, key)
		return searchOutcome{}, false
	}
	return e.out, true
}

func (c *searchCache) put(key string, out searchOutcome) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.entries) >= c.max {
		// Drop the oldest; the cache is small, a scan is cheap.
		var oldK string
		var oldT time.Time
		for k, e := range c.entries {
			if oldK == "" || e.at.Before(oldT) {
				oldK, oldT = k, e.at
			}
		}
		delete(c.entries, oldK)
	}
	c.entries[key] = searchCacheEntry{out: out, at: time.Now()}
}

func (c *searchCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
