package webtools

// fetch_url's network side: which addresses the model may make this server
// connect to. The model picks the URLs, so every connection is checked on
// the address it actually connects to (net.Dialer.ControlContext), which
// covers names that resolve to private addresses, DNS rebinding and every
// redirect hop. Literal addresses (in every form a browser reads) are refused before any lookup. Never relax the
// dialer check: behind it are this machine's auth-less sd-server and
// audiocpp_server, the llama-servers, the manager itself and the LAN.

import (
	"context"
	"errors"
	"fmt"
	mathrand "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// errFetchNotAllowed is a URL or connection to an address that isn't on the
// public internet (and not in allow_hosts).
var errFetchNotAllowed = errors.New("address not allowed (private network)")

const (
	fetchMaxRedirects = 5
	fetchDialTimeout  = 10 * time.Second
	ownAddrsTTL       = 5 * time.Second
)

// FetchTestPublic marks addresses as public for the test binary's manual
// tools rig (an httptest page on 127.0.0.1); always nil in AI Hub.
var FetchTestPublic func(netip.AddrPort) bool

// fetchGuard decides which addresses fetch_url may connect to.
type fetchGuard struct {
	allowNets  []netip.Prefix // allow_hosts CIDRs and addresses
	allowNames []string       // allow_hosts names; "*.x" matches below x
	// lookup resolves a host name (tests replace it).
	lookup func(ctx context.Context, host string) ([]netip.Addr, error)
	// TestPublic marks addresses as public in tests (httptest listens on
	// 127.0.0.1).
	TestPublic func(netip.AddrPort) bool

	mu      sync.Mutex
	own     map[netip.Addr]bool
	ownAt   time.Time
	ownFunc func() []netip.Addr // this machine's interface addresses (tests replace it)
}

func newFetchGuard(allowHosts []string) *fetchGuard {
	g := &fetchGuard{
		lookup: func(ctx context.Context, host string) ([]netip.Addr, error) {
			return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
		},
		TestPublic: FetchTestPublic,
		ownFunc:    interfaceAddrs,
	}
	for _, h := range allowHosts {
		h = strings.ToLower(strings.TrimSpace(h))
		if p, err := netip.ParsePrefix(h); err == nil {
			g.allowNets = append(g.allowNets, config.UnmapPrefix(p.Masked()))
		} else if a, err := netip.ParseAddr(h); err == nil {
			a = a.Unmap()
			g.allowNets = append(g.allowNets, netip.PrefixFrom(a, a.BitLen()))
		} else if h != "" {
			g.allowNames = append(g.allowNames, strings.TrimSuffix(h, "."))
		}
	}
	return g
}

// nameAllowed reports whether allow_hosts names host.
func (g *fetchGuard) nameAllowed(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "" {
		return false
	}
	for _, n := range g.allowNames {
		if suffix, ok := strings.CutPrefix(n, "*"); ok {
			if strings.HasSuffix(host, suffix) && len(host) > len(suffix) {
				return true
			}
		} else if host == n {
			return true
		}
	}
	return false
}

// interfaceAddrs are this machine's addresses on every interface.
func interfaceAddrs() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok {
			if ip, ok := netip.AddrFromSlice(n.IP); ok {
				out = append(out, ip.Unmap().WithZone(""))
			}
		}
	}
	return out
}

func (g *fetchGuard) isOwn(a netip.Addr) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.own == nil || time.Since(g.ownAt) > ownAddrsTTL {
		g.own = map[netip.Addr]bool{}
		for _, o := range g.ownFunc() {
			g.own[o] = true
		}
		g.ownAt = time.Now()
	}
	return g.own[a]
}

// allowed decides one connection: to address ap, for host (the URL's host
// name; "" for a literal address).
func (g *fetchGuard) allowed(ap netip.AddrPort, host string) bool {
	a := ap.Addr().Unmap().WithZone("")
	if g.TestPublic != nil && g.TestPublic(netip.AddrPortFrom(a, ap.Port())) {
		return true
	}
	if !a.IsValid() || a.IsLoopback() || a.IsUnspecified() || a.IsMulticast() || g.isOwn(a) {
		return false
	}
	if isPublicAddress(a) {
		return true
	}
	for _, p := range g.allowNets {
		if p.Contains(a) {
			return true
		}
	}
	// A name in allow_hosts may reach private ranges, not link-local ones
	// (169.254.169.254 is a cloud's metadata service).
	return g.nameAllowed(host) && !a.IsLinkLocalUnicast() && !a.IsLinkLocalMulticast()
}

type fetchHostKey struct{}

// control is the dialer's check on the address it is about to connect to.
func (g *fetchGuard) control(ctx context.Context, network, address string, _ syscall.RawConn) error {
	ap, err := netip.ParseAddrPort(address)
	if err != nil {
		return errFetchNotAllowed
	}
	host, _ := ctx.Value(fetchHostKey{}).(string)
	if !g.allowed(ap, host) {
		return errFetchNotAllowed
	}
	return nil
}

// dial resolves the host itself (so tests can answer for it) and connects
// to its addresses in turn; the dialer's ControlContext checks each one.
func (g *fetchGuard) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, err
	}
	port, err := strconv.ParseUint(portStr, 10, 16)
	if err != nil {
		return nil, fmt.Errorf("bad port %q", portStr)
	}
	var addrs []netip.Addr
	name := ""
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		name = host
		if addrs, err = g.lookup(ctx, host); err != nil {
			return nil, err
		}
	}
	if len(addrs) == 0 {
		return nil, &net.DNSError{Err: "no addresses", Name: host, IsNotFound: true}
	}
	d := &net.Dialer{Timeout: fetchDialTimeout, KeepAlive: 30 * time.Second, ControlContext: g.control}
	ctx = context.WithValue(ctx, fetchHostKey{}, name)
	var firstErr error
	for _, a := range addrs {
		conn, err := d.DialContext(ctx, network, netip.AddrPortFrom(a.Unmap(), uint16(port)).String())
		if err == nil {
			return conn, nil
		}
		// A refused address says so even when a later one fails otherwise.
		if firstErr == nil || errors.Is(err, errFetchNotAllowed) && !errors.Is(firstErr, errFetchNotAllowed) {
			firstErr = err
		}
		if ctx.Err() != nil {
			break
		}
	}
	return nil, firstErr
}

// checkURL refuses what can be refused before any lookup: other schemes,
// credentials, localhost names and literal addresses that aren't allowed.
func (g *fetchGuard) checkURL(u *url.URL) error {
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("only http and https URLs can be opened")
	}
	if u.User != nil {
		return fmt.Errorf("URLs with a user name or password are refused")
	}
	host := strings.TrimSuffix(strings.ToLower(u.Hostname()), ".")
	if host == "" {
		return fmt.Errorf("the URL has no host")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return errFetchNotAllowed
	}
	if a, ok := literalAddress(host); ok {
		port := 80
		if u.Scheme == "https" {
			port = 443
		}
		if p := u.Port(); p != "" {
			n, err := strconv.Atoi(p)
			if err != nil || n <= 0 || n > 65535 {
				return fmt.Errorf("bad port %q", p)
			}
			port = n
		}
		if !g.allowed(netip.AddrPortFrom(a, uint16(port)), "") {
			return errFetchNotAllowed
		}
	}
	return nil
}

// newClient is fetch_url's HTTP client: no environment proxy, every
// connection through the guard, at most fetchMaxRedirects hops, each one
// checked like the first.
func (g *fetchGuard) newClient() *http.Client {
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            g.dial,
		ForceAttemptHTTP2:      true,
		MaxIdleConns:           16,
		MaxIdleConnsPerHost:    2,
		IdleConnTimeout:        30 * time.Second,
		TLSHandshakeTimeout:    10 * time.Second,
		MaxResponseHeaderBytes: 64 << 10,
	}
	return &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) > fetchMaxRedirects {
			return fmt.Errorf("more than %d redirects", fetchMaxRedirects)
		}
		return g.checkURL(req.URL)
	}}
}

// literalAddress parses an IP literal: IPv6, or IPv4 in any form a browser
// accepts (one to four parts, each decimal, octal with a leading 0, or hex
// with 0x), so 127.1, 2130706433 and 0x7f.1 are all 127.0.0.1.
func literalAddress(host string) (netip.Addr, bool) {
	if addr, err := netip.ParseAddr(strings.Trim(host, "[]")); err == nil {
		return addr.Unmap().WithZone(""), true
	}
	parts := strings.Split(host, ".")
	if len(parts) == 0 || len(parts) > 4 {
		return netip.Addr{}, false
	}
	nums := make([]uint64, len(parts))
	for i, p := range parts {
		n, ok := parseIPv4Part(p)
		if !ok {
			return netip.Addr{}, false
		}
		nums[i] = n
	}
	var v uint64
	for i, n := range nums[:len(nums)-1] {
		if n > 255 {
			return netip.Addr{}, false
		}
		v |= n << (8 * uint(3-i))
	}
	last := nums[len(nums)-1]
	if last >= 1<<(8*uint(5-len(nums))) {
		return netip.Addr{}, false
	}
	v |= last
	return netip.AddrFrom4([4]byte{byte(v >> 24), byte(v >> 16), byte(v >> 8), byte(v)}), true
}

func parseIPv4Part(p string) (uint64, bool) {
	if p == "" {
		return 0, false
	}
	base := 10
	switch {
	case strings.HasPrefix(p, "0x") || strings.HasPrefix(p, "0X"):
		base, p = 16, p[2:]
		if p == "" {
			return 0, true
		}
	case len(p) > 1 && p[0] == '0':
		base, p = 8, p[1:]
	}
	n, err := strconv.ParseUint(p, base, 32)
	return n, err == nil
}

// nonPublicPrefixes are ranges netip's predicates don't cover: shared
// address space (CGNAT, Tailscale), IETF and benchmark ranges, documentation,
// reserved space, and the IPv6 transition ranges that can carry a private
// IPv4 address (NAT64, 6to4, Teredo).
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b::/96"),
	netip.MustParsePrefix("64:ff9b:1::/48"),
	netip.MustParsePrefix("100::/64"),
	netip.MustParsePrefix("2001::/32"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("fec0::/10"),
}

// isPublicAddress reports whether addr is on the public internet.
func isPublicAddress(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsUnspecified() || addr.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

// fetchPacer spaces requests to one host (one a second by default, after a
// burst of crawler.host_burst), caps those in flight (two by default) and
// makes a host that answered 403, 429 or 503 wait (backoff, a penalty). Hosts are forgotten once idle, so the map doesn't grow.
type fetchPacer struct {
	interval time.Duration
	burst    int
	inFlight int

	mu    sync.Mutex
	hosts map[string]*paceHost
}

type paceHost struct {
	tat     time.Time     // the theoretical arrival time of the next request
	penalty time.Time     // no request before this, after a block
	slots   chan struct{} // requests in flight
	users   int           // requests running or waiting
}

func newFetchPacer(interval time.Duration, inFlight int) *fetchPacer {
	return &fetchPacer{interval: interval, burst: 1, inFlight: inFlight, hosts: map[string]*paceHost{}}
}

// newHostPacer is the pacer the crawler settings describe.
func newHostPacer(c config.CrawlerConf) *fetchPacer {
	p := newFetchPacer(time.Duration(float64(time.Second)/c.HostRPSOrDefault()), c.HostInflightOrDefault())
	p.burst = c.HostBurstOrDefault()
	return p
}

// idle reports a host that can be forgotten: nothing running or waiting, no
// pacing or penalty still to keep.
func (h *paceHost) idle(now time.Time) bool {
	return h.users == 0 && !h.tat.After(now) && !h.penalty.After(now)
}

// Penalty limits: a wait never takes more than
// 1/maxPenaltyShare of what is left of the request's deadline, and never
// more than maxPenalty.
const (
	maxPenaltyShare = 4
	maxPenalty      = 60 * time.Second
)

// backoff makes host's next request wait after it answered status: 2 s
// after a 403 or 503, 5 s after a 429, doubled per attempt, ±20%. It returns
// the wait (0 for other statuses).
func (p *fetchPacer) backoff(host string, status, attempt int) time.Duration {
	var base time.Duration
	switch status {
	case 429:
		base = 5 * time.Second
	case 403, 503:
		base = 2 * time.Second
	default:
		return 0
	}
	if host == "" {
		return 0
	}
	d := base << min(max(attempt, 0), 6)
	d = time.Duration(float64(d) * (0.8 + 0.4*mathrand.Float64()))
	d = min(d, maxPenalty)
	p.mu.Lock()
	h := p.hosts[host]
	if h == nil {
		h = &paceHost{slots: make(chan struct{}, p.inFlight)}
		p.hosts[host] = h
	}
	h.penalty = time.Now().Add(d)
	p.mu.Unlock()
	return d
}

// wait blocks until a request to host may start; release ends it.
func (p *fetchPacer) wait(ctx context.Context, host string) (release func(), err error) {
	p.mu.Lock()
	now := time.Now()
	if len(p.hosts) > 64 {
		for k, h := range p.hosts {
			if h.idle(now) {
				delete(p.hosts, k)
			}
		}
	}
	h := p.hosts[host]
	if h == nil {
		h = &paceHost{slots: make(chan struct{}, p.inFlight)}
		p.hosts[host] = h
	}
	h.users++
	// GCRA: up to burst requests at once after a pause, then one per
	// interval. With a burst of 1 this is even spacing.
	base := h.tat
	if base.Before(now) {
		base = now
	}
	start := base.Add(-time.Duration(p.burst-1) * p.interval)
	if start.Before(now) {
		start = now
	}
	h.tat = base.Add(p.interval)
	if pen := h.penalty.Sub(now); pen > 0 {
		if dl, ok := ctx.Deadline(); ok {
			pen = min(pen, time.Until(dl)/maxPenaltyShare)
		}
		if t := now.Add(pen); t.After(start) {
			start = t
		}
	}
	p.mu.Unlock()
	done := func() {
		p.mu.Lock()
		h.users--
		if h.idle(time.Now()) && p.hosts[host] == h {
			delete(p.hosts, host)
		}
		p.mu.Unlock()
	}
	if d := time.Until(start); d > 0 {
		t := time.NewTimer(d)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			done()
			return nil, ctx.Err()
		}
	}
	select {
	case h.slots <- struct{}{}:
	case <-ctx.Done():
		done()
		return nil, ctx.Err()
	}
	return func() { <-h.slots; done() }, nil
}

func (p *fetchPacer) size() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.hosts)
}
