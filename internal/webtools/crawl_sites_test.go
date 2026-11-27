package webtools

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeAPIs struct {
	*httptest.Server
	mu       sync.Mutex
	paths    []string
	failWith int
}

func newFakeAPIs(t *testing.T) *fakeAPIs {
	t.Helper()
	f := &fakeAPIs{}
	work := map[string]interface{}{
		"title":            "Pyrometallurgical recycling of different lithium-ion battery cell systems",
		"doi":              "https://doi.org/10.1016/j.jclepro.2023.137834",
		"publication_year": 2023,
		"authorships":      []map[string]interface{}{{"author": map[string]string{"display_name": "A. Author"}}},
		"primary_location": map[string]interface{}{"source": map[string]string{"display_name": "Journal of Cleaner Production"}},
		"best_oa_location": map[string]string{"pdf_url": "https://example.org/paper.pdf"},
		"abstract_inverted_index": map[string][]int{
			"Pyrometallurgy": {0}, "smelts": {1}, "battery": {2}, "cells": {3}, "and": {4}, "recovers": {5}, "cobalt": {6},
		},
	}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.paths = append(f.paths, r.URL.Path+"?"+r.URL.RawQuery)
		fail := f.failWith
		f.mu.Unlock()
		if fail != 0 {
			w.WriteHeader(fail)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasPrefix(r.URL.Path, "/works/doi:"):
			json.NewEncoder(w).Encode(work)
		case r.URL.Path == "/works" && r.URL.Query().Get("filter") != "":
			json.NewEncoder(w).Encode(map[string]interface{}{"message": map[string]interface{}{"items": []map[string]string{{"DOI": "10.1016/j.jclepro.2023.137834"}}}})
		case r.URL.Path == "/works" && r.URL.Query().Get("search") != "":
			json.NewEncoder(w).Encode(map[string]interface{}{"results": []interface{}{work}})
		case strings.HasSuffix(r.URL.Path, "/answers"):
			fmt.Fprint(w, `{"items":[{"body":"<p>Use logical replication for selected tables.</p>","score":42,"is_accepted":true}]}`)
		case strings.HasPrefix(r.URL.Path, "/2.3/questions/"):
			fmt.Fprint(w, `{"items":[{"title":"Difference between stream replication and logical replication","body":"<p>What is the difference?</p>","score":7}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeAPIs) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

func siteServer(t *testing.T, apis *fakeAPIs) (*CrawlServer, *fakeRenderer) {
	t.Helper()
	fr := &fakeRenderer{renderResult: &RenderResult{HTML: "<p>browser page</p>", StatusCode: 200}}
	srv := newTestServer(fr)
	srv.sites = &siteFetcher{client: apis.Client(), crossrefBase: apis.URL, openalexBase: apis.URL, stackexBase: apis.URL}
	return srv, fr
}

func scrapeMarkdown(t *testing.T, srv *CrawlServer, url string) (int, string, string) {
	t.Helper()
	rec := postJSON(srv.Handler(), "/scrape", map[string]string{"url": url, "format": "markdown"})
	var body map[string]interface{}
	_ = json.Unmarshal(rec.Body.Bytes(), &body)
	content, _ := body["content"].(string)
	return rec.Code, content, rec.Header().Get("X-Crawl-Source")
}

func TestSiteAPIScienceDirect(t *testing.T) {
	apis := newFakeAPIs(t)
	srv, fr := siteServer(t, apis)

	code, content, source := scrapeMarkdown(t, srv, "https://www.sciencedirect.com/science/article/pii/S0959652623019923")
	if code != 200 || source != "site-api" || fr.lastRenderURL != "" {
		t.Fatalf("status %d source %q browser %q", code, source, fr.lastRenderURL)
	}
	if !strings.Contains(content, "smelts battery cells") || !strings.Contains(content, "Journal of Cleaner Production") {
		t.Fatalf("content lacks the abstract or venue:\n%s", content)
	}
	reqs := strings.Join(apis.requests(), "\n")
	if !strings.Contains(reqs, "alternative-id%3AS0959652623019923") || !strings.Contains(reqs, "/works/doi:10.1016") {
		t.Fatalf("requests:\n%s", reqs)
	}
}

func TestSiteAPIDOIURLs(t *testing.T) {
	cases := map[string]string{
		"https://pubs.acs.org/doi/pdf/10.1021/acs.est.4c13838":                 "/works/doi:10.1021/acs.est.4c13838",
		"https://link.springer.com/content/pdf/10.1007/s12613-024-2907-7.pdf":  "/works/doi:10.1007/s12613-024-2907-7",
		"https://doi.org/10.3390/ma18030613":                                   "/works/doi:10.3390/ma18030613",
		"https://onlinelibrary.wiley.com/doi/full/10.1002/aenm.202301234?af=R": "/works/doi:10.1002/aenm.202301234",
	}
	for u, want := range cases {
		apis := newFakeAPIs(t)
		srv, fr := siteServer(t, apis)
		code, _, source := scrapeMarkdown(t, srv, u)
		if code != 200 || source != "site-api" || fr.lastRenderURL != "" {
			t.Errorf("%s: status %d source %q browser %q", u, code, source, fr.lastRenderURL)
			continue
		}
		if reqs := apis.requests(); len(reqs) != 1 || !strings.HasPrefix(reqs[0], want+"?") {
			t.Errorf("%s: requests %v, want %s", u, reqs, want)
		}
	}
}

func TestSiteAPIResearchGate(t *testing.T) {
	apis := newFakeAPIs(t)
	srv, fr := siteServer(t, apis)
	code, content, source := scrapeMarkdown(t, srv, "https://www.researchgate.net/publication/374652919_Pyrometallurgical_recycling_of_different_lithium-ion_battery_cell_systems")
	if code != 200 || source != "site-api" || fr.lastRenderURL != "" || !strings.Contains(content, "smelts") {
		t.Fatalf("status %d source %q browser %q content %q", code, source, fr.lastRenderURL, content)
	}

	apis = newFakeAPIs(t)
	srv, fr = siteServer(t, apis)
	if _, _, source := scrapeMarkdown(t, srv, "https://www.researchgate.net/publication/1_A_completely_different_paper_title"); source == "site-api" || fr.lastRenderURL == "" {
		t.Fatal("a ResearchGate title that matches no work must go to the browser, not to the wrong paper")
	}
}

func TestSiteAPIStackExchange(t *testing.T) {
	for u, site := range map[string]string{
		"https://stackoverflow.com/questions/33621906/difference-between-stream-replication-and-logical-replication": "site=stackoverflow",
		"https://dba.stackexchange.com/questions/294249/postgresql-physical-replication-vs-logical-replication":      "site=dba",
	} {
		apis := newFakeAPIs(t)
		srv, fr := siteServer(t, apis)
		code, content, source := scrapeMarkdown(t, srv, u)
		if code != 200 || source != "site-api" || fr.lastRenderURL != "" {
			t.Fatalf("%s: status %d source %q browser %q", u, code, source, fr.lastRenderURL)
		}
		if !strings.Contains(content, "logical replication for selected tables") || !strings.Contains(content, "What is the difference") {
			t.Fatalf("%s: content lacks the question or the answer:\n%s", u, content)
		}
		if reqs := strings.Join(apis.requests(), "\n"); !strings.Contains(reqs, site) || !strings.Contains(reqs, "filter=withbody") {
			t.Fatalf("%s: requests:\n%s", u, reqs)
		}
	}
}

func TestSiteAPIFailureFallsBackToTheBrowser(t *testing.T) {
	apis := newFakeAPIs(t)
	apis.failWith = http.StatusServiceUnavailable
	srv, fr := siteServer(t, apis)
	code, content, source := scrapeMarkdown(t, srv, "https://doi.org/10.3390/ma18030613")
	if code != 200 || source == "site-api" || fr.lastRenderURL == "" || !strings.Contains(content, "browser page") {
		t.Fatalf("status %d source %q browser %q", code, source, fr.lastRenderURL)
	}
}

func TestOtherSitesUseTheBrowser(t *testing.T) {
	apis := newFakeAPIs(t)
	srv, fr := siteServer(t, apis)
	for _, u := range []string{"https://en.wikipedia.org/wiki/Lithium", "https://www.sciencedirect.com/topics/engineering/battery", "https://stackoverflow.com/tags/go"} {
		fr.lastRenderURL = ""
		scrapeMarkdown(t, srv, u)
		if fr.lastRenderURL != u {
			t.Errorf("%s did not go to the browser", u)
		}
	}
	if reqs := apis.requests(); len(reqs) != 0 {
		t.Fatalf("site APIs called for other URLs: %v", reqs)
	}
}

func TestSiteAPICrossrefOneAtATimeAndRetriesA429(t *testing.T) {
	var mu sync.Mutex
	inFlight, maxSeen, calls := 0, 0, 0
	apis := newFakeAPIs(t)
	crossref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		calls++
		first := calls == 1
		inFlight++
		if inFlight > maxSeen {
			maxSeen = inFlight
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()
		time.Sleep(50 * time.Millisecond)
		if first {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprint(w, `{"message":{"items":[{"DOI":"10.1016/j.jclepro.2023.137834"}]}}`)
	}))
	defer crossref.Close()
	srv, _ := siteServer(t, apis)
	srv.sites.crossrefBase = crossref.URL

	var wg sync.WaitGroup
	sources := make([]string, 4)
	for i := range sources {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, _, sources[i] = scrapeMarkdown(t, srv, fmt.Sprintf("https://www.sciencedirect.com/science/article/pii/S09596526230199%02d", i))
		}(i)
	}
	wg.Wait()
	for i, src := range sources {
		if src != "site-api" {
			t.Errorf("article %d went to the browser (a 429 must be retried once)", i)
		}
	}
	if maxSeen != 1 {
		t.Fatalf("%d Crossref calls at once, want 1 (its public pool)", maxSeen)
	}
}
