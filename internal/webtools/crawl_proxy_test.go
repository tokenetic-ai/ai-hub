package webtools

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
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

// proxyClient is an HTTP client that goes through p, as Chrome does; it
// trusts the certificates of the given test servers.
func proxyClient(p *browserProxy, trust ...*httptest.Server) *http.Client {
	pu, _ := url.Parse("http://" + p.Addr())
	roots := x509.NewCertPool()
	for _, s := range trust {
		roots.AddCert(s.Certificate())
	}
	return &http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{
		Proxy:           http.ProxyURL(pu),
		TLSClientConfig: &tls.Config{RootCAs: roots},
	}}
}

func newTestProxy(t *testing.T, g *fetchGuard, upstream string) *browserProxy {
	t.Helper()
	p, err := newBrowserProxy(g, upstream)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

// TestBrowserProxyReachesOnlyWhatFetchURLMay: the browser's proxy dials
// through the fetch guard, for plain requests and tunnels alike.
func TestBrowserProxyReachesOnlyWhatFetchURLMay(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	pub, hits := r.serve(t, true, htmlPage("Public", "<p>ok</p>"))
	private, privHits := r.serve(t, false, htmlPage("Private", "<p>secret</p>"))
	tlsSrv := httptest.NewTLSServer(htmlPage("Secure", "<p>tls ok</p>"))
	t.Cleanup(tlsSrv.Close)
	r.mu.Lock()
	r.public[netip.MustParseAddrPort(tlsSrv.Listener.Addr().String())] = true
	r.mu.Unlock()
	p := newTestProxy(t, r.f.Guard, "")
	c := proxyClient(p, tlsSrv)

	get := func(u string) (int, string) {
		t.Helper()
		resp, err := c.Get(u)
		if err != nil {
			return 0, err.Error()
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := get(pub.URL + "/"); code != 200 || !strings.Contains(body, "ok") {
		t.Fatalf("public page: %d %q", code, body)
	}
	if code, body := get(tlsSrv.URL + "/"); code != 200 || !strings.Contains(body, "tls ok") {
		t.Fatalf("public page over a tunnel: %d %q", code, body)
	}
	r.resolve("site.test", "127.0.0.1")
	if code, _ := get("http://site.test:" + srvPort(pub) + "/"); code != 200 {
		t.Fatalf("a public name: %d", code)
	}

	// Refused: a private test server, a name that resolves to it, private
	// literals, this machine through a tunnel, and the proxy itself.
	r.resolve("lan.test", "127.0.0.1")
	r.resolve("rebind.test", "10.1.2.3")
	for _, u := range []string{
		private.URL + "/",
		"http://lan.test:" + srvPort(private) + "/",
		"http://10.0.0.1/", "http://192.168.1.1/", "http://169.254.169.254/latest/meta-data/",
		"https://127.0.0.1:" + srvPort(private) + "/",
		"https://rebind.test/",
		"http://" + p.Addr() + "/",
	} {
		if code, body := get(u); code == 200 {
			t.Errorf("%s: reached (%q)", u, body)
		}
	}
	if privHits.Load() != 0 {
		t.Errorf("the private server was reached %d times", privHits.Load())
	}
	if hits.Load() != 2 {
		t.Errorf("public hits: %d", hits.Load())
	}
}

// TestBrowserProxyTunnelSpeaksCONNECT checks the tunnel at the wire: a
// refused CONNECT is answered 403 and never dialled.
func TestBrowserProxyTunnelSpeaksCONNECT(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	pub, _ := r.serve(t, true, htmlPage("Public", "<p>ok</p>"))
	p := newTestProxy(t, r.f.Guard, "")
	connect := func(target string) (int, net.Conn) {
		t.Helper()
		conn, err := net.Dial("tcp", p.Addr())
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
		resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
		if err != nil {
			conn.Close()
			return 0, nil
		}
		return resp.StatusCode, conn
	}
	code, conn := connect(pub.Listener.Addr().String())
	if code != 200 {
		t.Fatalf("CONNECT to the public server: %d", code)
	}
	fmt.Fprintf(conn, "GET / HTTP/1.1\r\nHost: x\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("through the tunnel: %v %v", resp, err)
	}
	conn.Close()
	for _, target := range []string{"127.0.0.1:22", "10.0.0.1:443", "[::1]:443", "no-port", "example.com:99999"} {
		if code, conn := connect(target); code == 200 {
			conn.Close()
			t.Errorf("CONNECT %s: allowed", target)
		} else if conn != nil {
			conn.Close()
		}
	}
}

// TestBrowserProxyChainsToTheUpstream: with crawler.proxy_url the tunnel goes
// through the admin's proxy, after AI Hub's own check; a refused address
// never reaches the upstream.
func TestBrowserProxyChainsToTheUpstream(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	pub, _ := r.serve(t, true, htmlPage("Public", "<p>via upstream</p>"))
	var mu sync.Mutex
	var asked []string
	var n atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		n.Add(1)
		mu.Lock()
		asked = append(asked, req.Method+" "+req.Host)
		mu.Unlock()
		if req.Method != http.MethodConnect {
			// A plain request in absolute form: forward it.
			out, _ := http.NewRequest(req.Method, req.URL.String(), nil)
			resp, err := http.DefaultTransport.RoundTrip(out)
			if err != nil {
				http.Error(w, err.Error(), 502)
				return
			}
			defer resp.Body.Close()
			w.WriteHeader(resp.StatusCode)
			io.Copy(w, resp.Body)
			return
		}
		dst, err := net.Dial("tcp", req.Host)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		hj, _ := w.(http.Hijacker)
		conn, buf, _ := hj.Hijack()
		buf.WriteString("HTTP/1.1 200 OK\r\n\r\n")
		buf.Flush()
		go func() { io.Copy(dst, conn); dst.Close() }()
		io.Copy(conn, dst)
		conn.Close()
	}))
	t.Cleanup(up.Close)
	p := newTestProxy(t, r.f.Guard, up.URL)
	c := proxyClient(p)
	resp, err := c.Get(pub.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !strings.Contains(string(b), "via upstream") {
		t.Fatalf("through the upstream: %d %q", resp.StatusCode, b)
	}
	if n.Load() == 0 {
		t.Fatal("the upstream wasn't used")
	}
	before := n.Load()
	r.resolve("lan.test", "192.168.1.9")
	for _, u := range []string{"http://10.0.0.1/", "https://lan.test/", "http://lan.test/"} {
		if resp, err := c.Get(u); err == nil {
			resp.Body.Close()
			if resp.StatusCode == 200 {
				t.Errorf("%s: allowed", u)
			}
		}
	}
	if n.Load() != before {
		mu.Lock()
		t.Errorf("refused addresses reached the upstream: %v", asked)
		mu.Unlock()
	}
}

// TestBrowserProxyGivesTheUpstreamTheCheckedAddress: the upstream proxy gets
// the address AI Hub checked, never the name, so it can't resolve the name
// again to somewhere private (DNS rebinding through the upstream).
func TestBrowserProxyGivesTheUpstreamTheCheckedAddress(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	pub, _ := r.serve(t, true, htmlPage("Public", "<p>named</p>"))
	var mu sync.Mutex
	var asked []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		mu.Lock()
		asked = append(asked, req.Method+" "+req.Host+" "+req.URL.Host)
		mu.Unlock()
		if req.Method == http.MethodConnect {
			http.Error(w, "no tunnels here", http.StatusForbidden)
			return
		}
		out, _ := http.NewRequest(req.Method, req.URL.String(), nil)
		out.Host = req.Header.Get("Host")
		resp, err := http.DefaultTransport.RoundTrip(out)
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		io.Copy(w, resp.Body)
	}))
	t.Cleanup(up.Close)
	r.resolve("named.test", "127.0.0.1")
	p := newTestProxy(t, r.f.Guard, up.URL)
	c := proxyClient(p)
	port := srvPort(pub)
	if resp, err := c.Get("http://named.test:" + port + "/"); err == nil {
		resp.Body.Close()
	}
	if resp, err := c.Get("https://named.test:" + port + "/"); err == nil {
		resp.Body.Close()
	}
	mu.Lock()
	defer mu.Unlock()
	if len(asked) < 2 {
		t.Fatalf("the upstream saw %v", asked)
	}
	for _, a := range asked {
		if strings.Contains(strings.SplitN(a, " ", 3)[2], "named.test") || (strings.HasPrefix(a, "CONNECT") && strings.Contains(a, "named.test")) {
			t.Errorf("the upstream was given the name: %q", a)
		}
	}
}
