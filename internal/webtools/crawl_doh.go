package webtools

// DNS over HTTPS (crawler.dns_over_https): the fetch guard resolves names
// through Cloudflare's resolver instead of this machine's. Chrome doesn't
// resolve names itself: it sends them to the guarded proxy, which
// resolves them, so this one resolver covers the browser, fetch_url and the
// site APIs. The resolver is reached by its address (1.1.1.1, in its
// certificate), so no ordinary DNS lookup gives the names away.

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"time"
)

const dohEndpoint = "https://1.1.1.1/dns-query"

// newDoHLookup resolves names with endpoint's JSON API (A and AAAA).
func newDoHLookup(endpoint string) func(ctx context.Context, host string) ([]netip.Addr, error) {
	return newDoHLookupWith(endpoint, &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
		TLSHandshakeTimeout: 5 * time.Second,
		ForceAttemptHTTP2:   true,
	}})
}

func newDoHLookupWith(endpoint string, client *http.Client) func(ctx context.Context, host string) ([]netip.Addr, error) {
	return func(ctx context.Context, host string) ([]netip.Addr, error) {
		host = strings.TrimSuffix(host, ".")
		var (
			wg      sync.WaitGroup
			mu      sync.Mutex
			out     []netip.Addr
			lastErr error
			nx      bool
		)
		for _, qtype := range []string{"A", "AAAA"} {
			wg.Add(1)
			go func(qtype string) {
				defer wg.Done()
				addrs, notFound, err := dohQuery(ctx, client, endpoint, host, qtype)
				mu.Lock()
				defer mu.Unlock()
				out = append(out, addrs...)
				if notFound {
					nx = true
				}
				if err != nil {
					lastErr = err
				}
			}(qtype)
		}
		wg.Wait()
		if len(out) > 0 {
			return out, nil
		}
		if nx || lastErr == nil {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		return nil, &net.DNSError{Err: lastErr.Error(), Name: host}
	}
}

type dohAnswer struct {
	Status int `json:"Status"`
	Answer []struct {
		Type int    `json:"type"`
		Data string `json:"data"`
	} `json:"Answer"`
}

func dohQuery(ctx context.Context, client *http.Client, endpoint, host, qtype string) ([]netip.Addr, bool, error) {
	u := endpoint + "?name=" + url.QueryEscape(host) + "&type=" + qtype
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Accept", "application/dns-json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("DNS over HTTPS answered %s", resp.Status)
	}
	var a dohAnswer
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&a); err != nil {
		return nil, false, err
	}
	if a.Status == 3 { // NXDOMAIN
		return nil, true, nil
	}
	if a.Status != 0 {
		return nil, false, fmt.Errorf("DNS over HTTPS status %d", a.Status)
	}
	var out []netip.Addr
	for _, ans := range a.Answer {
		if ans.Type != 1 && ans.Type != 28 {
			continue // CNAMEs: their targets' addresses follow
		}
		if ip, err := netip.ParseAddr(ans.Data); err == nil {
			out = append(out, ip.Unmap())
		}
	}
	return out, false, nil
}
