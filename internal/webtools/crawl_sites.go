package webtools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Site APIs answer URLs of sites that refuse browsers (bot protection) from
// their public APIs instead of the page: scholarly articles from Crossref and
// OpenAlex, Stack Exchange questions from the Stack Exchange API. The answer
// is a small HTML document that goes through the same filtering and
// extraction as a rendered page. A URL no API covers, or any API failure,
// goes to the browser as before.
type siteFetcher struct {
	client       *http.Client
	crossrefBase string
	openalexBase string
	stackexBase  string
	mailto       string
	stackexKey   string

	// crossrefSlots bounds Crossref calls in flight: its public pool allows
	// one at a time, its polite pool (with a contact address) a few.
	crossrefOnce  sync.Once
	crossrefSlots chan struct{}

	// Semantic Scholar has abstracts for many papers OpenAlex has none for
	// (Elsevier's). Its shared pool allows about one call a second.
	openalexKey string

	s2Base string
	s2Key  string
	s2Once sync.Once
	s2Slot chan struct{}
	s2Last time.Time // guarded by holding s2Slot

	// youtubeBase is YouTube's address (tests point it elsewhere); empty
	// turns video transcripts off.
	youtubeBase string

	// piiDOIs remembers ScienceDirect PIIs already resolved to a DOI.
	piiMu   sync.Mutex
	piiDOIs map[string]string
}

// s2Spacing is the least time between two Semantic Scholar calls without a key.
const s2Spacing = 1100 * time.Millisecond

// maxCachedPIIs bounds the PII → DOI memory (it starts over when full).
const maxCachedPIIs = 10000

// maxRetryAfter caps how long a rate-limited API call waits before its retry.
const maxRetryAfter = 3 * time.Second

// maxSiteAPIBytes caps one API answer.
const maxSiteAPIBytes = 2 << 20

// siteAPITimeout bounds one API call (the request's own deadline still applies).
const siteAPITimeout = 10 * time.Second

// newSiteFetcher makes the site APIs' client: through crawler.proxy_url
// when one is set, else through the fetch guard g (public addresses only,
// with DNS over HTTPS when that is on). A nil g is for tests.
func newSiteFetcher(cfg crawlCfg, g *fetchGuard) *siteFetcher {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	if cfg.ProxyURL != "" {
		if u, err := url.Parse(cfg.ProxyURL); err == nil {
			transport.Proxy = http.ProxyURL(u)
		}
	} else if g != nil {
		transport.DialContext = g.dial
	}
	f := &siteFetcher{}
	// Only the APIs' own hosts, also for redirects and YouTube's caption
	// links: with a proxy the guard doesn't see the address, and without one
	// this keeps an answer from sending the client anywhere else.
	client := &http.Client{Transport: apiHostsOnly{f: f, next: transport}, Timeout: siteAPITimeout}
	*f = siteFetcher{
		client:       client,
		crossrefBase: "https://api.crossref.org",
		openalexBase: "https://api.openalex.org",
		stackexBase:  "https://api.stackexchange.com",
		s2Base:       "https://api.semanticscholar.org",
		mailto:       cfg.ContactEmail,
		stackexKey:   cfg.StackExchangeKey,
		s2Key:        cfg.SemanticScholarKey,
		openalexKey:  cfg.OpenAlexKey,
		youtubeBase:  youTubeBaseFor(cfg),
	}
	return f
}

// withoutQuery takes the query out of a transport error's URL: it holds
// the APIs' keys (OpenAlex's api_key, Stack Exchange's key), which must not
// reach the log.
func withoutQuery(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, perr := url.Parse(ue.URL); perr == nil && u.RawQuery != "" {
			u.RawQuery = ""
			ue.URL = u.String() + "?…"
		}
	}
	return err
}

// apiHostsOnly refuses requests to any host but the site APIs' (read when
// each request is made, so tests can point the bases elsewhere).
type apiHostsOnly struct {
	f    *siteFetcher
	next http.RoundTripper
}

func (a apiHostsOnly) RoundTrip(req *http.Request) (*http.Response, error) {
	host := strings.ToLower(req.URL.Hostname())
	ok := host == "www.youtube.com" || host == "youtube.com"
	for _, base := range []string{a.f.crossrefBase, a.f.openalexBase, a.f.stackexBase, a.f.s2Base, a.f.youtubeBase} {
		if u, err := url.Parse(base); err == nil && base != "" && strings.EqualFold(u.Hostname(), host) {
			ok = true
		}
	}
	if !ok {
		return nil, fmt.Errorf("site API: %s isn't one of the APIs' hosts", host)
	}
	return a.next.RoundTrip(req)
}

func youTubeBaseFor(cfg crawlCfg) string {
	if cfg.YouTubeTranscripts {
		return youTubeBase
	}
	return ""
}

var (
	piiPattern = regexp.MustCompile(`/pii/([A-Za-z0-9]+)`)
	doiPattern = regexp.MustCompile(`(10\.\d{4,9}/[^?#\s]+)`)
	rgPattern  = regexp.MustCompile(`^/publication/\d+_(.+)$`)
	sePattern  = regexp.MustCompile(`^/(?:questions|q)/(\d+)`)
)

// doiHosts are publisher sites whose article URLs carry the DOI in the path.
var doiHosts = []string{
	"doi.org", "pubs.acs.org", "link.springer.com", "onlinelibrary.wiley.com",
	"tandfonline.com", "journals.sagepub.com", "iopscience.iop.org", "pubs.rsc.org",
	"journals.plos.org", "ieeexplore.ieee.org", "dl.acm.org",
}

// stackExchangeSites maps Stack Exchange hosts to their API site name.
var stackExchangeSites = map[string]string{
	"stackoverflow.com": "stackoverflow",
	"superuser.com":     "superuser",
	"serverfault.com":   "serverfault",
	"askubuntu.com":     "askubuntu",
	"mathoverflow.net":  "mathoverflow.net",
	"stackapps.com":     "stackapps",
}

func hostIs(host, domain string) bool {
	return host == domain || strings.HasSuffix(host, "."+domain)
}

// Fetch answers rawURL from a site API. ok is false when no API covers the URL
// or the API call failed; the caller then renders the page.
func (f *siteFetcher) Fetch(ctx context.Context, rawURL string) (*RenderResult, bool) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, false
	}
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	var res *RenderResult
	switch {
	case f.youtubeBase != "" && youTubeVideoID(u) != "":
		res, err = f.youTube(ctx, youTubeVideoID(u))
	case hostIs(host, "sciencedirect.com"):
		m := piiPattern.FindStringSubmatch(u.Path)
		if m == nil {
			return nil, false
		}
		res, err = f.scienceDirect(ctx, m[1])
	case hostIs(host, "researchgate.net"):
		m := rgPattern.FindStringSubmatch(u.Path)
		if m == nil {
			return nil, false
		}
		res, err = f.researchGate(ctx, strings.ReplaceAll(m[1], "_", " "))
	case f.isDOIHost(host):
		doi := doiFromPath(u)
		if doi == "" {
			return nil, false
		}
		res, err = f.openAlexByDOI(ctx, doi)
	default:
		site, ok := stackExchangeSites[host]
		if !ok && strings.HasSuffix(host, ".stackexchange.com") {
			site, ok = strings.TrimSuffix(host, ".stackexchange.com"), true
		}
		if !ok {
			return nil, false
		}
		m := sePattern.FindStringSubmatch(u.Path)
		if m == nil {
			return nil, false
		}
		res, err = f.stackExchange(ctx, site, m[1])
	}
	if err != nil {
		log.Printf("site api: %s: %v (rendering the page instead)", host, err)
		return nil, false
	}
	return res, res != nil
}

func (f *siteFetcher) isDOIHost(host string) bool {
	for _, h := range doiHosts {
		if hostIs(host, h) {
			return true
		}
	}
	return false
}

func doiFromPath(u *url.URL) string {
	path, err := url.PathUnescape(u.EscapedPath())
	if err != nil {
		path = u.Path
	}
	m := doiPattern.FindString(path)
	m = strings.TrimSuffix(m, ".pdf")
	m = strings.TrimRight(m, "/")
	return m
}

func (f *siteFetcher) crossrefSlot(ctx context.Context) (func(), error) {
	f.crossrefOnce.Do(func() {
		n := 1
		if f.mailto != "" {
			n = 3
		}
		f.crossrefSlots = make(chan struct{}, n)
	})
	select {
	case f.crossrefSlots <- struct{}{}:
		return func() { <-f.crossrefSlots }, nil
	case <-ctx.Done():
		return func() {}, ctx.Err()
	}
}

// apiRetries is how often a 429 or 503 is retried, each after its
// Retry-After (at most maxRetryAfter) or a growing pause.
const apiRetries = 2

// getJSON fetches endpoint into out; a 429 or 503 is retried apiRetries times
// while the request's deadline allows.
func (f *siteFetcher) getJSON(ctx context.Context, endpoint string, out interface{}, header ...string) (int, error) {
	var status int
	var err error
	for attempt := 0; ; attempt++ {
		var retryAfter time.Duration
		status, retryAfter, err = f.getJSONOnce(ctx, endpoint, out, header...)
		if (status != http.StatusTooManyRequests && status != http.StatusServiceUnavailable) || attempt == apiRetries {
			return status, err
		}
		wait := max(retryAfter, time.Duration(attempt+1)*time.Second)
		if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < wait+time.Second {
			return status, err
		}
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return status, err
		}
	}
}

func (f *siteFetcher) getJSONOnce(ctx context.Context, endpoint string, out interface{}, header ...string) (int, time.Duration, error) {
	retryAfter := time.Second
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return 0, retryAfter, err
	}
	ua := "AIHub/1.0 (+https://tokenetic.ai)"
	if f.mailto != "" {
		ua += " (mailto:" + f.mailto + ")"
	}
	req.Header.Set("User-Agent", ua)
	req.Header.Set("Accept", "application/json")
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return 0, retryAfter, withoutQuery(err)
	}
	defer resp.Body.Close()
	if s, err := strconv.Atoi(resp.Header.Get("Retry-After")); err == nil && s >= 0 {
		retryAfter = time.Duration(s) * time.Second
		if retryAfter > maxRetryAfter {
			retryAfter = maxRetryAfter
		}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxSiteAPIBytes))
	if err != nil {
		return resp.StatusCode, retryAfter, err
	}
	if resp.StatusCode != http.StatusOK {
		return resp.StatusCode, retryAfter, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return resp.StatusCode, retryAfter, json.Unmarshal(body, out)
}

func (f *siteFetcher) scienceDirect(ctx context.Context, pii string) (*RenderResult, error) {
	f.piiMu.Lock()
	doi, known := f.piiDOIs[pii]
	f.piiMu.Unlock()
	if known {
		return f.openAlexByDOI(ctx, doi)
	}
	var cr struct {
		Message struct {
			Items []struct {
				DOI string `json:"DOI"`
			} `json:"items"`
		} `json:"message"`
	}
	q := url.Values{"filter": {"alternative-id:" + pii}, "rows": {"1"}, "select": {"DOI"}}
	if f.mailto != "" {
		q.Set("mailto", f.mailto)
	}
	release, err := f.crossrefSlot(ctx)
	if err != nil {
		return nil, fmt.Errorf("crossref: %w", err)
	}
	_, err = f.getJSON(ctx, f.crossrefBase+"/works?"+q.Encode(), &cr)
	release()
	if err != nil {
		return nil, fmt.Errorf("crossref: %w", err)
	}
	if len(cr.Message.Items) == 0 || cr.Message.Items[0].DOI == "" {
		return nil, fmt.Errorf("crossref: no DOI for %s", pii)
	}
	doi = cr.Message.Items[0].DOI
	f.piiMu.Lock()
	if f.piiDOIs == nil || len(f.piiDOIs) >= maxCachedPIIs {
		f.piiDOIs = map[string]string{}
	}
	f.piiDOIs[pii] = doi
	f.piiMu.Unlock()
	return f.openAlexByDOI(ctx, doi)
}

type openAlexName struct {
	DisplayName string `json:"display_name"`
}

type openAlexAuthorship struct {
	Author openAlexName `json:"author"`
}

type openAlexLocation struct {
	Source *openAlexName `json:"source"`
}

type openAlexWork struct {
	Title           string               `json:"title"`
	DOI             string               `json:"doi"`
	PublicationYear int                  `json:"publication_year"`
	Authorships     []openAlexAuthorship `json:"authorships"`
	PrimaryLocation *openAlexLocation    `json:"primary_location"`
	BestOALocation  *struct {
		PDFURL     string `json:"pdf_url"`
		LandingURL string `json:"landing_page_url"`
	} `json:"best_oa_location"`
	AbstractInvertedIndex map[string][]int `json:"abstract_inverted_index"`
}

const openAlexFields = "title,doi,publication_year,authorships,primary_location,best_oa_location,abstract_inverted_index"

func (f *siteFetcher) openAlexByDOI(ctx context.Context, doi string) (*RenderResult, error) {
	var w openAlexWork
	q := url.Values{"select": {openAlexFields}}
	if f.mailto != "" {
		q.Set("mailto", f.mailto)
	}
	if f.openalexKey != "" {
		q.Set("api_key", f.openalexKey)
	}
	endpoint := f.openalexBase + "/works/doi:" + url.PathEscape(doi) + "?" + q.Encode()
	if _, err := f.getJSON(ctx, endpoint, &w); err != nil {
		return nil, fmt.Errorf("openalex: %w", err)
	}
	if w.Title == "" {
		return nil, fmt.Errorf("openalex: no work for %s", doi)
	}
	return workPage(w, f.abstractFor(ctx, w, doi)), nil
}

// abstractFor is w's abstract from OpenAlex, else Semantic Scholar's abstract
// or its one-sentence summary; empty when neither has one.
func (f *siteFetcher) abstractFor(ctx context.Context, w openAlexWork, doi string) string {
	if a := abstractText(w.AbstractInvertedIndex); a != "" {
		return a
	}
	if doi == "" {
		doi = strings.TrimPrefix(w.DOI, "https://doi.org/")
	}
	if doi == "" || f.s2Base == "" {
		return ""
	}
	a, err := f.semanticScholarAbstract(ctx, doi)
	if err != nil {
		log.Printf("site api: semantic scholar: %v", err)
	}
	return a
}

func (f *siteFetcher) semanticScholarAbstract(ctx context.Context, doi string) (string, error) {
	if err := f.s2Turn(ctx); err != nil {
		return "", err
	}
	defer func() { <-f.s2Slot }()
	var p struct {
		Abstract string `json:"abstract"`
		TLDR     *struct {
			Text string `json:"text"`
		} `json:"tldr"`
	}
	var header []string
	if f.s2Key != "" {
		header = []string{"x-api-key", f.s2Key}
	}
	endpoint := f.s2Base + "/graph/v1/paper/DOI:" + url.PathEscape(doi) + "?fields=abstract,tldr"
	_, err := f.getJSON(ctx, endpoint, &p, header...)
	f.s2Last = time.Now()
	if err != nil {
		return "", err
	}
	if p.Abstract != "" {
		return strings.TrimSpace(p.Abstract), nil
	}
	if p.TLDR != nil && p.TLDR.Text != "" {
		return "Summary (Semantic Scholar): " + strings.TrimSpace(p.TLDR.Text), nil
	}
	return "", nil
}

// s2Turn takes the Semantic Scholar slot (the caller gives it back): one
// call at a time, s2Spacing apart without a key.
func (f *siteFetcher) s2Turn(ctx context.Context) error {
	f.s2Once.Do(func() { f.s2Slot = make(chan struct{}, 1) })
	select {
	case f.s2Slot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	if f.s2Key == "" {
		if wait := s2Spacing - time.Since(f.s2Last); wait > 0 {
			select {
			case <-time.After(wait):
			case <-ctx.Done():
				<-f.s2Slot
				return ctx.Err()
			}
		}
	}
	return nil
}

func (f *siteFetcher) researchGate(ctx context.Context, title string) (*RenderResult, error) {
	var res struct {
		Results []openAlexWork `json:"results"`
	}
	q := url.Values{"search": {title}, "per-page": {"5"}, "select": {openAlexFields}}
	if f.mailto != "" {
		q.Set("mailto", f.mailto)
	}
	if f.openalexKey != "" {
		q.Set("api_key", f.openalexKey)
	}
	if _, err := f.getJSON(ctx, f.openalexBase+"/works?"+q.Encode(), &res); err != nil {
		log.Printf("site api: openalex: %v", err)
	}
	for _, w := range res.Results {
		if sameTitle(w.Title, title) {
			return workPage(w, f.abstractFor(ctx, w, "")), nil
		}
	}
	// Semantic Scholar's title match finds works OpenAlex's search ranks
	// below its first results.
	if w, abstract, err := f.semanticScholarMatch(ctx, title); err == nil && sameTitle(w.Title, title) {
		return workPage(w, abstract), nil
	}
	return nil, fmt.Errorf("openalex, semantic scholar: no work titled %q", title)
}

// semanticScholarMatch is Semantic Scholar's best title match, as an
// openAlexWork and its abstract.
func (f *siteFetcher) semanticScholarMatch(ctx context.Context, title string) (openAlexWork, string, error) {
	var w openAlexWork
	if f.s2Base == "" {
		return w, "", fmt.Errorf("semantic scholar: off")
	}
	if err := f.s2Turn(ctx); err != nil {
		return w, "", err
	}
	defer func() { <-f.s2Slot }()
	var res struct {
		Data []struct {
			Title    string `json:"title"`
			Year     int    `json:"year"`
			Venue    string `json:"venue"`
			Abstract string `json:"abstract"`
			TLDR     *struct {
				Text string `json:"text"`
			} `json:"tldr"`
			Authors []struct {
				Name string `json:"name"`
			} `json:"authors"`
			ExternalIDs map[string]interface{} `json:"externalIds"`
		} `json:"data"`
	}
	var header []string
	if f.s2Key != "" {
		header = []string{"x-api-key", f.s2Key}
	}
	q := url.Values{"query": {title}, "fields": {"title,year,venue,abstract,tldr,authors,externalIds"}}
	_, err := f.getJSON(ctx, f.s2Base+"/graph/v1/paper/search/match?"+q.Encode(), &res, header...)
	f.s2Last = time.Now()
	if err != nil {
		return w, "", fmt.Errorf("semantic scholar: %w", err)
	}
	if len(res.Data) == 0 {
		return w, "", fmt.Errorf("semantic scholar: no match")
	}
	d := res.Data[0]
	w.Title, w.PublicationYear = d.Title, d.Year
	for _, a := range d.Authors {
		w.Authorships = append(w.Authorships, openAlexAuthorship{Author: openAlexName{DisplayName: a.Name}})
	}
	if d.Venue != "" {
		w.PrimaryLocation = &openAlexLocation{Source: &openAlexName{DisplayName: d.Venue}}
	}
	if doi, ok := d.ExternalIDs["DOI"].(string); ok {
		w.DOI = doi
	}
	abstract := strings.TrimSpace(d.Abstract)
	if abstract == "" && d.TLDR != nil && d.TLDR.Text != "" {
		abstract = "Summary (Semantic Scholar): " + strings.TrimSpace(d.TLDR.Text)
	}
	return w, abstract, nil
}

// sameTitle compares two titles by their words, ignoring case and punctuation:
// the URL slug drops punctuation and may be cut short, so the slug's words
// must all appear, in order, at the start of the title's.
func sameTitle(title, slug string) bool {
	a, b := titleWords(title), titleWords(slug)
	if len(b) < 3 || len(b) > len(a) {
		return false
	}
	for i := range b {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func titleWords(s string) []string {
	return strings.FieldsFunc(strings.ToLower(s), func(r rune) bool {
		return !(r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r > 127)
	})
}

func abstractText(index map[string][]int) string {
	type pos struct {
		at   int
		word string
	}
	var words []pos
	for w, ps := range index {
		for _, p := range ps {
			words = append(words, pos{p, w})
		}
	}
	sort.Slice(words, func(i, j int) bool { return words[i].at < words[j].at })
	out := make([]string, len(words))
	for i, w := range words {
		out[i] = w.word
	}
	return strings.Join(out, " ")
}

// workPage is a scholarly work as a small HTML page. Without an abstract it
// is only a citation (ContentKind "metadata").
func workPage(w openAlexWork, abstract string) *RenderResult {
	var authors []string
	for _, a := range w.Authorships {
		if a.Author.DisplayName != "" {
			authors = append(authors, a.Author.DisplayName)
		}
	}
	venue := ""
	if w.PrimaryLocation != nil && w.PrimaryLocation.Source != nil {
		venue = w.PrimaryLocation.Source.DisplayName
	}
	esc := html.EscapeString
	var b strings.Builder
	fmt.Fprintf(&b, "<!DOCTYPE html><html><head><title>%s</title>", esc(w.Title))
	if len(authors) > 0 {
		fmt.Fprintf(&b, `<meta name="author" content="%s">`, esc(strings.Join(authors, ", ")))
	}
	if w.PublicationYear > 0 {
		fmt.Fprintf(&b, `<meta name="date" content="%d">`, w.PublicationYear)
	}
	fmt.Fprintf(&b, "</head><body><article><h1>%s</h1>", esc(w.Title))
	var meta []string
	if len(authors) > 0 {
		meta = append(meta, strings.Join(authors, ", "))
	}
	if venue != "" {
		meta = append(meta, venue)
	}
	if w.PublicationYear > 0 {
		meta = append(meta, fmt.Sprint(w.PublicationYear))
	}
	if w.DOI != "" {
		meta = append(meta, "DOI: "+strings.TrimPrefix(w.DOI, "https://doi.org/"))
	}
	if len(meta) > 0 {
		fmt.Fprintf(&b, "<p>%s.</p>", esc(strings.Join(meta, ". ")))
	}
	if abstract != "" {
		fmt.Fprintf(&b, "<h2>Abstract</h2><p>%s</p>", esc(abstract))
	}
	if w.BestOALocation != nil {
		if link := firstNonEmpty(w.BestOALocation.PDFURL, w.BestOALocation.LandingURL); link != "" {
			fmt.Fprintf(&b, `<p>Open access version: <a href="%s">%s</a></p>`, esc(link), esc(link))
		}
	}
	b.WriteString("</article></body></html>")
	res := &RenderResult{HTML: b.String(), StatusCode: http.StatusOK, Title: w.Title}
	if abstract == "" {
		res.ContentKind = "metadata"
	}
	return res
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

type stackExchangePost struct {
	Title      string `json:"title"`
	Body       string `json:"body"`
	Score      int    `json:"score"`
	IsAccepted bool   `json:"is_accepted"`
	Link       string `json:"link"`
}

func (f *siteFetcher) stackExchange(ctx context.Context, site, id string) (*RenderResult, error) {
	q := url.Values{"site": {site}, "filter": {"withbody"}}
	if f.stackexKey != "" {
		q.Set("key", f.stackexKey)
	}
	var question struct {
		Items []stackExchangePost `json:"items"`
	}
	if _, err := f.getJSON(ctx, f.stackexBase+"/2.3/questions/"+id+"?"+q.Encode(), &question); err != nil {
		return nil, fmt.Errorf("stack exchange: %w", err)
	}
	if len(question.Items) == 0 {
		return nil, fmt.Errorf("stack exchange: no question %s on %s", id, site)
	}
	aq := url.Values{"site": {site}, "filter": {"withbody"}, "sort": {"votes"}, "order": {"desc"}, "pagesize": {"5"}}
	if f.stackexKey != "" {
		aq.Set("key", f.stackexKey)
	}
	var answers struct {
		Items []stackExchangePost `json:"items"`
	}
	if _, err := f.getJSON(ctx, f.stackexBase+"/2.3/questions/"+id+"/answers?"+aq.Encode(), &answers); err != nil {
		log.Printf("site api: stack exchange answers for %s: %v", id, err)
	}
	qp := question.Items[0]
	title := html.UnescapeString(qp.Title)
	var b strings.Builder
	fmt.Fprintf(&b, "<!DOCTYPE html><html><head><title>%s</title></head><body><article><h1>%s</h1>", html.EscapeString(title), html.EscapeString(title))
	fmt.Fprintf(&b, "<section><h2>Question (score %d)</h2>%s</section>", qp.Score, qp.Body)
	for _, a := range answers.Items {
		label := fmt.Sprintf("Answer (score %d)", a.Score)
		if a.IsAccepted {
			label = fmt.Sprintf("Accepted answer (score %d)", a.Score)
		}
		fmt.Fprintf(&b, "<section><h2>%s</h2>%s</section>", label, a.Body)
	}
	b.WriteString("</article></body></html>")
	return &RenderResult{HTML: b.String(), StatusCode: http.StatusOK, Title: title}, nil
}
