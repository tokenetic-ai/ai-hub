package webtools

// The browser's proxy. Chrome is started with --proxy-server pointing here
// and --proxy-bypass-list=<-loopback>, so every connection it makes (the
// page, its redirects, images, scripts, iframes, WebSockets, even loopback)
// comes here and is dialled by the fetch guard: the browser reaches exactly
// what fetch_url may, never this machine, and the LAN only where allow_hosts
// says so. Chrome sends host names, not addresses, so the address checked is
// the one dialled: a name that turns private between two lookups gains
// nothing.
//
// It listens on 127.0.0.1 only. It needs no password: it reaches nothing a
// local program couldn't reach by itself, and never this machine.

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	proxyMaxTunnels    = 256              // connections open at once (a page opens dozens)
	proxyTunnelMaxLife = 15 * time.Minute // a tunnel older than this is closed
	proxyDialTimeout   = 15 * time.Second
)

type browserProxy struct {
	guard    *fetchGuard
	upstream *url.URL // crawler.proxy_url: dialled after AI Hub's own check
	ln       net.Listener
	srv      *http.Server
	tr       *http.Transport // plain http:// requests
	tunnels  chan struct{}

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
}

// newBrowserProxy starts the proxy on a free loopback port.
func newBrowserProxy(g *fetchGuard, upstream string) (*browserProxy, error) {
	p := &browserProxy{guard: g, tunnels: make(chan struct{}, proxyMaxTunnels), conns: map[net.Conn]struct{}{}}
	if upstream != "" {
		u, err := url.Parse(upstream)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("proxy address %q isn't http(s)://host:port", upstream)
		}
		p.upstream = u
	}
	p.tr = &http.Transport{
		DialContext:           p.dialFor,
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          32,
		IdleConnTimeout:       30 * time.Second,
		ResponseHeaderTimeout: 60 * time.Second,
		DisableCompression:    true, // the browser asked for its own encodings
	}
	if p.upstream != nil {
		// Plain requests go through a CONNECT tunnel to the checked address
		// too (forward sets the URL's host to it), so the upstream never
		// resolves a name. The upstream must allow CONNECT to port 80.
		p.tr.DialContext = func(ctx context.Context, _, addr string) (net.Conn, error) {
			return p.dialUpstream(ctx, addr)
		}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p.ln = ln
	p.srv = &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second, ErrorLog: nil}
	go p.srv.Serve(ln) //nolint:errcheck // ends with Close
	return p, nil
}

// Addr is the proxy's address, for Chrome's --proxy-server.
func (p *browserProxy) Addr() string { return p.ln.Addr().String() }

// Close stops the proxy and every open tunnel.
func (p *browserProxy) Close() error {
	p.mu.Lock()
	p.closed = true
	for c := range p.conns {
		c.Close()
	}
	p.mu.Unlock()
	p.tr.CloseIdleConnections()
	return p.srv.Close()
}

func (p *browserProxy) track(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	p.conns[c] = struct{}{}
	return true
}

func (p *browserProxy) untrack(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
}

func (p *browserProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodConnect {
		p.tunnel(w, r)
		return
	}
	if !r.URL.IsAbs() || r.URL.Scheme != "http" || r.URL.Host == "" {
		http.Error(w, "this is a proxy for AI Hub's browser", http.StatusBadRequest)
		return
	}
	p.forward(w, r)
}

// hostPort splits and checks a proxy target.
func hostPort(target string) (string, uint16, error) {
	host, ps, err := net.SplitHostPort(target)
	if err != nil {
		return "", 0, err
	}
	port, err := strconv.ParseUint(ps, 10, 16)
	if err != nil || port == 0 || host == "" {
		return "", 0, fmt.Errorf("bad target %q", target)
	}
	return host, uint16(port), nil
}

// check decides a target before anything is sent to the upstream proxy and
// returns the address to give it: every address of the name must be
// allowed, and the upstream gets the checked address itself, never the
// name, so it can't look the name up again and land somewhere else.
// Without an upstream, dialFor checks each address as it dials.
func (p *browserProxy) check(ctx context.Context, host string, port uint16) (netip.AddrPort, error) {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return netip.AddrPort{}, errFetchNotAllowed
	}
	if a, ok := literalAddress(h); ok {
		ap := netip.AddrPortFrom(a, port)
		if !p.guard.allowed(ap, "") {
			return netip.AddrPort{}, errFetchNotAllowed
		}
		return ap, nil
	}
	addrs, err := p.guard.lookup(ctx, h)
	if err != nil {
		return netip.AddrPort{}, err
	}
	if len(addrs) == 0 {
		return netip.AddrPort{}, &net.DNSError{Err: "no addresses", Name: h, IsNotFound: true}
	}
	for _, a := range addrs {
		if !p.guard.allowed(netip.AddrPortFrom(a.Unmap(), port), h) {
			return netip.AddrPort{}, errFetchNotAllowed
		}
	}
	return netip.AddrPortFrom(addrs[0].Unmap(), port), nil
}

// dialFor connects to a target through the guard.
func (p *browserProxy) dialFor(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := hostPort(addr)
	if err != nil {
		return nil, err
	}
	if a, ok := literalAddress(strings.ToLower(host)); ok {
		// The guard parses only canonical literals; give it the canonical
		// form of 127.1, 0x7f.1 and the like.
		addr = netip.AddrPortFrom(a, port).String()
	}
	ctx, cancel := context.WithTimeout(ctx, proxyDialTimeout)
	defer cancel()
	return p.guard.dial(ctx, network, addr)
}

// dialUpstream opens a tunnel to target through the upstream proxy.
func (p *browserProxy) dialUpstream(ctx context.Context, target string) (net.Conn, error) {
	d := &net.Dialer{Timeout: proxyDialTimeout}
	addr := p.upstream.Host
	if p.upstream.Port() == "" {
		if p.upstream.Scheme == "https" {
			addr = net.JoinHostPort(p.upstream.Hostname(), "443")
		} else {
			addr = net.JoinHostPort(p.upstream.Hostname(), "80")
		}
	}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	if p.upstream.Scheme == "https" {
		tc := tls.Client(conn, &tls.Config{ServerName: p.upstream.Hostname()})
		if err := tc.HandshakeContext(ctx); err != nil {
			conn.Close()
			return nil, err
		}
		conn = tc
	}
	if dl, ok := ctx.Deadline(); ok {
		conn.SetDeadline(dl)
	}
	fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodConnect})
	if err != nil {
		conn.Close()
		return nil, err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		conn.Close()
		return nil, fmt.Errorf("the proxy answered %s", resp.Status)
	}
	conn.SetDeadline(time.Time{})
	if br.Buffered() > 0 {
		return &bufferedConn{Conn: conn, r: br}, nil
	}
	return conn, nil
}

type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

func refusedStatus(err error) int {
	if errors.Is(err, errFetchNotAllowed) {
		return http.StatusForbidden
	}
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return http.StatusBadGateway
	}
	return http.StatusBadGateway
}

func (p *browserProxy) tunnel(w http.ResponseWriter, r *http.Request) {
	host, port, err := hostPort(r.Host)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	select {
	case p.tunnels <- struct{}{}:
		defer func() { <-p.tunnels }()
	default:
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), proxyDialTimeout)
	var dst net.Conn
	if p.upstream != nil {
		var ap netip.AddrPort
		if ap, err = p.check(ctx, host, port); err == nil {
			dst, err = p.dialUpstream(ctx, ap.String())
		}
	} else {
		dst, err = p.dialFor(ctx, "tcp", net.JoinHostPort(host, strconv.Itoa(int(port))))
	}
	cancel()
	if err != nil {
		http.Error(w, err.Error(), refusedStatus(err))
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		dst.Close()
		http.Error(w, "can't tunnel", http.StatusInternalServerError)
		return
	}
	src, buf, err := hj.Hijack()
	if err != nil {
		dst.Close()
		return
	}
	if !p.track(src) || !p.track(dst) {
		src.Close()
		dst.Close()
		return
	}
	defer p.untrack(src)
	defer p.untrack(dst)
	end := time.Now().Add(proxyTunnelMaxLife)
	src.SetDeadline(end)
	dst.SetDeadline(end)
	if _, err := buf.WriteString("HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil || buf.Flush() != nil {
		src.Close()
		dst.Close()
		return
	}
	done := make(chan struct{})
	go func() {
		// Bytes the client sent after its CONNECT are in buf's reader.
		io.Copy(dst, buf.Reader) //nolint:errcheck
		closeWrite(dst)
		close(done)
	}()
	io.Copy(src, dst) //nolint:errcheck
	closeWrite(src)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
	}
	src.Close()
	dst.Close()
}

func closeWrite(c net.Conn) {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		cw.CloseWrite() //nolint:errcheck
	} else {
		c.Close()
	}
}

// hopHeaders aren't passed on (RFC 9110 7.6.1), with the proxy's own.
var hopHeaders = []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate",
	"Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func (p *browserProxy) forward(w http.ResponseWriter, r *http.Request) {
	host, port := r.URL.Hostname(), r.URL.Port()
	if port == "" {
		port = "80"
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		http.Error(w, "bad port", http.StatusBadRequest)
		return
	}
	var checked netip.AddrPort
	if p.upstream != nil {
		ap, err := p.check(r.Context(), host, uint16(n))
		if err != nil {
			http.Error(w, err.Error(), refusedStatus(err))
			return
		}
		checked = ap
	}
	out := r.Clone(r.Context())
	out.RequestURI = ""
	if checked.IsValid() {
		// The upstream gets the checked address; the site still sees its
		// name in Host.
		out.Host = r.Host
		out.URL.Host = checked.String()
	}
	for _, h := range hopHeaders {
		out.Header.Del(h)
	}
	if c := r.Header.Get("Connection"); c != "" {
		for _, f := range strings.Split(c, ",") {
			out.Header.Del(strings.TrimSpace(f))
		}
	}
	resp, err := p.tr.RoundTrip(out)
	if err != nil {
		if errors.Is(err, errFetchNotAllowed) {
			http.Error(w, err.Error(), http.StatusForbidden)
			return
		}
		// The site dropped the connection or couldn't be reached: drop the
		// browser's too, so it sees a network error (and retries once, see
		// transientNetError) instead of a page from the proxy.
		if hj, ok := w.(http.Hijacker); ok {
			if c, _, herr := hj.Hijack(); herr == nil {
				c.Close()
				return
			}
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	for _, h := range hopHeaders {
		resp.Header.Del(h)
	}
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body) //nolint:errcheck
}
