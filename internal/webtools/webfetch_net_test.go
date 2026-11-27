package webtools

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// fetchRig is a fetcher whose "public internet" is the httptest servers it
// marks public, and whose DNS answers come from names.
type fetchRig struct {
	f      *WebFetcher
	mu     sync.Mutex
	public map[netip.AddrPort]bool
	names  map[string][]string // host -> answers, one per lookup (the last repeats)
	asked  map[string]int
}

func newFetchRig(t *testing.T, conf config.WebFetchConf) *fetchRig {
	t.Helper()
	conf.Enabled = true
	if conf.Timeout.Duration == 0 {
		conf.Timeout = config.Duration{Duration: 5 * time.Second}
	}
	r := &fetchRig{public: map[netip.AddrPort]bool{}, names: map[string][]string{}, asked: map[string]int{}}
	r.f = NewWebFetcher(conf, nil, nil)
	r.f.pacer = newFetchPacer(0, 4)
	r.f.Guard.TestPublic = func(ap netip.AddrPort) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.public[ap]
	}
	r.f.Guard.lookup = func(ctx context.Context, host string) ([]netip.Addr, error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		host = strings.TrimSuffix(host, ".")
		answers, ok := r.names[host]
		if !ok {
			return nil, &net.DNSError{Err: "no such host", Name: host, IsNotFound: true}
		}
		i := min(r.asked[host], len(answers)-1)
		r.asked[host]++
		var out []netip.Addr
		for _, a := range strings.Split(answers[i], ",") {
			out = append(out, netip.MustParseAddr(a))
		}
		return out, nil
	}
	t.Cleanup(r.f.client.CloseIdleConnections)
	return r
}

// serve starts a server; public marks its address as on the internet.
func (r *fetchRig) serve(t *testing.T, public bool, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	hits := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		hits.Add(1)
		h(w, req)
	}))
	t.Cleanup(srv.Close)
	if public {
		r.mu.Lock()
		r.public[netip.MustParseAddrPort(srv.Listener.Addr().String())] = true
		r.mu.Unlock()
	}
	return srv, hits
}

func (r *fetchRig) resolve(host string, answers ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names[host] = answers
	r.asked[host] = 0
}

func srvPort(srv *httptest.Server) string {
	_, p, _ := net.SplitHostPort(srv.Listener.Addr().String())
	return p
}

func notAllowed(err error) bool { return err != nil && err.Error() == errFetchNotAllowed.Error() }

func TestFetchRefusesNonPublicLiterals(t *testing.T) {
	g := newFetchGuard(nil)
	g.ownFunc = func() []netip.Addr { return nil }
	for _, raw := range []string{
		"http://127.0.0.1:8080/", "http://127.1/", "http://2130706433/", "http://0x7f000001/", "http://0x7f.1/", "http://0177.0.0.1/",
		"http://[::1]/", "http://[::ffff:127.0.0.1]/", "http://[::ffff:7f00:1]/", "http://169.254.169.254/latest/meta-data/",
		"http://10.0.0.5/", "http://192.168.1.1/", "http://172.16.0.1/", "http://100.64.0.1/", "http://100.100.100.100/",
		"http://0.0.0.0/", "http://0/", "http://[fd00::1]/", "http://[fe80::1]/", "http://[fec0::1]/", "http://[64:ff9b::a00:1]/",
		"http://[2002:7f00:1::]/", "http://[2001::1]/", "http://198.18.0.1/", "http://240.0.0.1/", "http://255.255.255.255/",
		"http://224.0.0.1/", "http://localhost/", "http://LOCALHOST./", "http://dashboard.localhost/", "https://127.0.0.1:9096/sdapi/v1/txt2img",
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		u.Host = strings.ToLower(u.Host)
		if err := g.checkURL(u); !notAllowed(err) {
			t.Errorf("%s: %v, want refused", raw, err)
		}
	}
	for _, raw := range []string{"https://example.com/", "http://93.184.215.14/", "https://[2606:4700::1111]/", "http://8.8.8.8:8080/x", "https://1.1.1.1/"} {
		u, _ := url.Parse(raw)
		if err := g.checkURL(u); err != nil {
			t.Errorf("%s: %v, want allowed", raw, err)
		}
	}
	for _, raw := range []string{"ftp://example.com/x", "file:///etc/passwd", "http://user:pass@example.com/", "http://user@example.com/", "gopher://x/"} {
		u, _ := url.Parse(raw)
		if err := g.checkURL(u); err == nil {
			t.Errorf("%s: allowed", raw)
		}
	}
	for _, raw := range []string{"javascript:alert(1)", "mailto:a@b.c", "file:///etc/passwd", "", "   "} {
		if _, err := normalizeFetchURL(raw); err == nil {
			if u, _ := normalizeFetchURL(raw); g.checkURL(u) == nil {
				t.Errorf("%q: allowed", raw)
			}
		}
	}
	if u, err := normalizeFetchURL("example.com/a#frag"); err != nil || u.String() != "https://example.com/a" {
		t.Errorf("bare host: %v %v", u, err)
	}
}

func TestIsPublicAddress(t *testing.T) {
	for a, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700::1111": true, "93.184.215.14": true,
		"127.0.0.1": false, "10.1.2.3": false, "172.31.255.255": false, "192.168.0.1": false, "169.254.1.1": false,
		"100.64.0.1": false, "100.127.255.255": false, "100.128.0.1": true, "0.1.2.3": false, "192.0.0.8": false, "192.0.2.1": false,
		"198.51.100.1": false, "203.0.113.1": false, "::1": false, "::": false, "fc00::1": false, "fe80::1": false,
		"ff02::1": false, "::ffff:10.0.0.1": false, "::ffff:8.8.8.8": true, "2001:db8::1": false, "64:ff9b::808:808": false,
	} {
		if got := isPublicAddress(netip.MustParseAddr(a)); got != want {
			t.Errorf("isPublicAddress(%s) = %v, want %v", a, got, want)
		}
	}
	for host, want := range map[string]string{"127.1": "127.0.0.1", "0x7f.1": "127.0.0.1", "2130706433": "127.0.0.1", "0177.0.0.1": "127.0.0.1",
		"10.1": "10.0.0.1", "192.168.257": "192.168.1.1", "0xc0.0xa8.1.1": "192.168.1.1", "[::ffff:127.0.0.1]": "127.0.0.1"} {
		if a, ok := literalAddress(host); !ok || a.String() != want {
			t.Errorf("literalAddress(%s) = %v %v, want %s", host, a, ok, want)
		}
	}
	for _, host := range []string{"example.com", "1.2.3.4.5", "256.1.1.1", "0x", "08.1.1.1", "1.2.3.256"} {
		if a, ok := literalAddress(host); ok && host != "0x" {
			t.Errorf("literalAddress(%s) = %v, want not an address", host, a)
		}
	}
}

// A name that resolves to this machine is refused when it connects, and the
// server behind it never sees a request.
func TestFetchRefusesNameResolvingToLoopback(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	srv, hits := r.serve(t, false, htmlPage("Secret", articleBody))
	r.resolve("evil.test", "127.0.0.1")
	r.resolve("mixed.test", "10.9.8.7,127.0.0.1")
	for _, host := range []string{"evil.test", "mixed.test", "evil.test."} {
		_, _, _, err := r.f.read(context.Background(), "http://"+host+":"+srvPort(srv)+"/", "")
		if !notAllowed(err) {
			t.Errorf("%s: %v, want address not allowed", host, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("the private server got %d requests", hits.Load())
	}
	// The control check itself: whatever resolved, the dialer refuses.
	ctx := context.WithValue(context.Background(), fetchHostKey{}, "evil.test")
	if err := r.f.Guard.control(ctx, "tcp4", "127.0.0.1:"+srvPort(srv), nil); !errors.Is(err, errFetchNotAllowed) {
		t.Fatalf("control: %v", err)
	}
}

func TestFetchRefusesRedirectToPrivate(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	private, hits := r.serve(t, false, htmlPage("Secret", articleBody))
	r.resolve("internal.test", "127.0.0.1")
	var target atomic.Value
	pub, _ := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		http.Redirect(w, req, target.Load().(string), http.StatusFound)
	})
	for _, to := range []string{
		private.URL + "/", // a literal private address
		"http://internal.test:" + srvPort(private) + "/", // a name that resolves to one
		"http://0x7f.1:" + srvPort(private) + "/",        // a browser form of 127.0.0.1
		"http://[::ffff:127.0.0.1]:" + srvPort(private) + "/",
		"http://localhost:" + srvPort(private) + "/",
	} {
		target.Store(to)
		r.f.cache = newPageCache(fetchCacheEntries, fetchCacheBytes, fetchCacheTTL)
		_, _, _, err := r.f.read(context.Background(), pub.URL+"/go", "")
		if !notAllowed(err) {
			t.Errorf("redirect to %s: %v, want address not allowed", to, err)
		}
	}
	target.Store("file:///etc/passwd")
	if _, _, _, err := r.f.read(context.Background(), pub.URL+"/file", ""); err == nil || !strings.Contains(err.Error(), "http") {
		t.Errorf("redirect to file: %v", err)
	}
	if hits.Load() != 0 {
		t.Fatalf("the private server got %d requests", hits.Load())
	}
}

// DNS rebinding: a name that answered with a public address and then a
// private one is refused the second time, when it connects.
func TestFetchRebinding(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	pub, hits := r.serve(t, true, htmlPage("Public page", articleBody))
	r.resolve("rebind.test", "127.0.0.1", "10.0.0.1", "127.0.0.2")
	base := "http://rebind.test:" + srvPort(pub)
	if _, _, _, err := r.f.read(context.Background(), base+"/first", ""); err != nil {
		t.Fatalf("first (public) answer: %v", err)
	}
	for _, p := range []string{"/second", "/third"} {
		r.f.client.CloseIdleConnections()
		if _, _, _, err := r.f.read(context.Background(), base+p, ""); !notAllowed(err) {
			t.Errorf("%s after the name moved to a private address: %v, want address not allowed", p, err)
		}
	}
	if hits.Load() != 1 {
		t.Fatalf("the server got %d requests, want 1", hits.Load())
	}
}

// This machine's own LAN address is refused even when allow_hosts covers it.
func TestFetchRefusesOwnAddress(t *testing.T) {
	var own netip.Addr
	for _, a := range interfaceAddrs() {
		if a.Is4() && !a.IsLoopback() && !a.IsLinkLocalUnicast() {
			own = a
			break
		}
	}
	if !own.IsValid() {
		t.Skip("no non-loopback IPv4 address on this machine")
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(own.String(), "0"))
	if err != nil {
		t.Skipf("can't listen on %s: %v", own, err)
	}
	var hits atomic.Int32
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits.Add(1); fmt.Fprint(w, "own") })}
	go srv.Serve(ln)
	t.Cleanup(func() { srv.Close() })
	r := newFetchRig(t, config.WebFetchConf{AllowHosts: []string{own.String() + "/32", "self.lan"}})
	r.resolve("self.lan", own.String())
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	for _, u := range []string{"http://" + own.String() + ":" + port + "/", "http://self.lan:" + port + "/"} {
		if _, _, _, err := r.f.read(context.Background(), u, ""); !notAllowed(err) {
			t.Errorf("%s: %v, want address not allowed", u, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("this machine's server got %d requests", hits.Load())
	}
	// A public address of this machine is refused like the private ones.
	g := newFetchGuard(nil)
	g.ownFunc = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("8.8.4.4")} }
	if g.allowed(netip.MustParseAddrPort("8.8.4.4:80"), "") || !g.allowed(netip.MustParseAddrPort("8.8.8.8:80"), "") {
		t.Fatal("own public address allowed, or another public one refused")
	}
}

func TestFetchAllowHosts(t *testing.T) {
	g := newFetchGuard([]string{"10.0.0.0/8", "wiki.lan", "*.corp.lan", "192.168.7.20", "fd00:1::/32"})
	g.ownFunc = func() []netip.Addr { return []netip.Addr{netip.MustParseAddr("10.0.0.2")} }
	cases := []struct {
		addr, host string
		want       bool
	}{
		{"10.1.2.3:80", "", true},
		{"10.1.2.3:8443", "anything.example", true},
		{"10.0.0.2:80", "", false}, // this machine
		{"192.168.7.20:80", "", true},
		{"192.168.7.21:80", "", false},
		{"192.168.1.5:80", "wiki.lan", true},
		{"192.168.1.5:80", "wiki.lan.", true},
		{"192.168.1.5:80", "other.lan", false},
		{"192.168.1.5:80", "a.corp.lan", true},
		{"192.168.1.5:80", "b.a.corp.lan", true},
		{"192.168.1.5:80", "corp.lan", false},
		{"192.168.1.5:80", "xcorp.lan", false},
		{"127.0.0.1:80", "wiki.lan", false},
		{"[::1]:80", "wiki.lan", false},
		{"169.254.169.254:80", "wiki.lan", false},
		{"0.0.0.0:80", "wiki.lan", false},
		{"[fd00:1::5]:80", "", true},
		{"[fd00:2::5]:80", "", false},
		{"8.8.8.8:443", "", true},
	}
	for _, c := range cases {
		ctx := context.WithValue(context.Background(), fetchHostKey{}, c.host)
		err := g.control(ctx, "tcp", c.addr, nil)
		if got := err == nil; got != c.want {
			t.Errorf("%s for %q: allowed %v, want %v", c.addr, c.host, got, c.want)
		}
	}
	u, _ := url.Parse("http://10.4.4.4/wiki")
	if err := g.checkURL(u); err != nil {
		t.Errorf("an allowed literal: %v", err)
	}
	for _, ok := range [][]string{nil, {"wiki.lan", "*.corp.lan", "10.0.0.0/8", "fd00::/8", "192.168.1.20", "WIKI.LAN"}} {
		if err := config.CheckAllowHosts(ok); err != nil {
			t.Errorf("%v: %v", ok, err)
		}
	}
	for _, bad := range []string{"127.0.0.0/8", "127.0.0.1", "0.0.0.0/0", "::/0", "::1", "localhost", "x.localhost", "bad name", "http://wiki.lan", "*", "a.*.lan"} {
		if err := config.CheckAllowHosts([]string{bad}); err == nil {
			t.Errorf("allow_hosts %q taken", bad)
		}
	}
}

func TestFetchRedirectLimit(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	var srv *httptest.Server
	srv, _ = r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		var n int
		fmt.Sscanf(strings.TrimPrefix(req.URL.Path, "/r"), "%d", &n)
		if n > 0 {
			http.Redirect(w, req, fmt.Sprintf("%s/r%d", srv.URL, n-1), http.StatusMovedPermanently)
			return
		}
		htmlPage("Landed", articleBody)(w, req)
	})
	p, _, _, err := r.f.read(context.Background(), srv.URL+"/r5", "")
	if err != nil || p.FinalURL != srv.URL+"/r0" || p.Title != "Landed" {
		t.Fatalf("5 redirects: %+v %v", p, err)
	}
	if _, _, _, err := r.f.read(context.Background(), srv.URL+"/r6", ""); err == nil || !strings.Contains(err.Error(), "redirects") {
		t.Fatalf("6 redirects: %v", err)
	}
}

func TestFetchIgnoresEnvironmentProxy(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { proxied.Add(1); fmt.Fprint(w, "proxy") }))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	r := newFetchRig(t, config.WebFetchConf{})
	srv, hits := r.serve(t, true, htmlPage("Direct", articleBody))
	r.resolve("direct.test", "127.0.0.1")
	if _, _, _, err := r.f.read(context.Background(), "http://direct.test:"+srvPort(srv)+"/", ""); err != nil {
		t.Fatal(err)
	}
	if proxied.Load() != 0 || hits.Load() != 1 {
		t.Fatalf("proxy %d, server %d", proxied.Load(), hits.Load())
	}
}

func TestFetchPacer(t *testing.T) {
	p := newFetchPacer(40*time.Millisecond, 2)
	ctx := context.Background()
	var starts []time.Time
	for i := 0; i < 3; i++ {
		rel, err := p.wait(ctx, "a.example")
		if err != nil {
			t.Fatal(err)
		}
		starts = append(starts, time.Now())
		rel()
	}
	for i := 1; i < 3; i++ {
		if d := starts[i].Sub(starts[i-1]); d < 30*time.Millisecond {
			t.Errorf("requests %d and %d %v apart, want about 40ms", i-1, i, d)
		}
	}
	// Two in flight at most.
	q := newFetchPacer(0, 2)
	r1, _ := q.wait(ctx, "b.example")
	r2, _ := q.wait(ctx, "b.example")
	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	if _, err := q.wait(short, "b.example"); err == nil {
		t.Error("a third request in flight was let through")
	}
	cancel()
	r1()
	r3, err := q.wait(ctx, "b.example")
	if err != nil {
		t.Fatal(err)
	}
	r2()
	r3()
	// Idle hosts are forgotten.
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			rel, err := q.wait(ctx, fmt.Sprintf("h%d.example", i))
			if err == nil {
				rel()
			}
		}(i)
	}
	wg.Wait()
	if n := q.size(); n != 0 {
		t.Errorf("%d idle hosts kept", n)
	}
	p2 := newFetchPacer(10*time.Millisecond, 2)
	for i := 0; i < 100; i++ {
		rel, _ := p2.wait(ctx, fmt.Sprintf("h%d.example", i))
		rel()
	}
	time.Sleep(20 * time.Millisecond)
	rel, _ := p2.wait(ctx, "last.example")
	rel()
	if n := p2.size(); n > 2 {
		t.Errorf("%d hosts kept after they went idle", n)
	}
}
