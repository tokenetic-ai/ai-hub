package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
)

// mcpHTTPClient never uses a proxy from the environment and follows only
// redirects that stay on the same scheme, host and method.
var mcpHTTPClient = &http.Client{
	Transport: &http.Transport{
		Proxy:                 nil,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   4,
		ForceAttemptHTTP2:     true,
	},
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		first := via[0]
		switch {
		case len(via) >= 3:
			return errors.New("too many redirects")
		case req.URL.Scheme != first.URL.Scheme || req.URL.Host != first.URL.Host:
			return fmt.Errorf("redirected to another host (%s://%s); AI Hub doesn't follow that, put the final address in Settings, MCP servers", req.URL.Scheme, req.URL.Host)
		case req.Method != first.Method:
			return fmt.Errorf("redirected so that %s became %s; put the final address in Settings, MCP servers", first.Method, req.Method)
		}
		return nil
	},
}

var errMCPStreamEnded = errors.New("the server closed the stream before answering")

// errMCPSessionExpired is a legacy server that forgot our session (404):
// the next use initializes again.
var errMCPSessionExpired = errors.New("the server's session expired")

// mcpStatusError is an HTTP error answer, with the JSON-RPC error in its
// body when there is one (errors.As finds it).
type mcpStatusError struct {
	status int
	rpc    *rpc.RpcError
	body   string
}

func (e *mcpStatusError) Error() string {
	if e.rpc != nil {
		return fmt.Sprintf("HTTP %d: %s", e.status, e.rpc.Error())
	}
	if e.body != "" {
		return fmt.Sprintf("HTTP %d: %s", e.status, e.body)
	}
	return fmt.Sprintf("HTTP %d %s", e.status, http.StatusText(e.status))
}

func (e *mcpStatusError) Unwrap() error {
	if e.rpc != nil {
		return e.rpc
	}
	return nil
}

// isLegacyHTTPRefusal is a modern probe refused the way pre-2026 servers do:
// a 4xx or 5xx without a recognised modern error in the body.
func isLegacyHTTPRefusal(err error) bool {
	var se *mcpStatusError
	return errors.As(err, &se) && se.status >= 400 && !isModernError(se.rpc)
}

// mcpHTTPConn talks to a Streamable HTTP endpoint: each message is a POST,
// each answer JSON or an SSE stream.
type mcpHTTPConn struct {
	url     string
	headers http.Header
	onNote  func(string, json.RawMessage)
	log     func(string)
	nextID  atomic.Int64

	mu      sync.Mutex
	era     string
	version string
	session string // legacy Mcp-Session-Id
}

func newMCPHTTP(r config.McpResolved, logf func(string), onNote func(string, json.RawMessage)) *mcpHTTPConn {
	return &mcpHTTPConn{url: r.Url, headers: r.Headers, log: logf, onNote: onNote}
}

func (c *mcpHTTPConn) setProtocol(era, version string) {
	c.mu.Lock()
	c.era, c.version = era, version
	c.mu.Unlock()
}

func (c *mcpHTTPConn) gone() <-chan struct{} { return nil }

func (c *mcpHTTPConn) newRequest(ctx context.Context, method, rpcMethod string, body []byte, extra http.Header) (*http.Request, string) {
	req, _ := http.NewRequestWithContext(ctx, method, c.url, bytes.NewReader(body))
	for k, v := range c.headers {
		req.Header[k] = v
	}
	c.mu.Lock()
	era, version, session := c.era, c.version, c.session
	c.mu.Unlock()
	if method == http.MethodPost {
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
	}
	if version != "" {
		req.Header.Set("MCP-Protocol-Version", version)
	}
	if session != "" && era == McpEraLegacy {
		req.Header.Set("Mcp-Session-Id", session)
	}
	if era == McpEraModern && rpcMethod != "" {
		req.Header.Set("Mcp-Method", rpcMethod)
		for k, v := range extra {
			req.Header[k] = v
		}
	}
	return req, era
}

func (c *mcpHTTPConn) call(ctx context.Context, method string, params any, extra http.Header) (json.RawMessage, error) {
	res, err := c.callOnce(ctx, method, params, extra)
	// A broken stream loses the request; ask again unless asking again could
	// run a tool twice.
	if errors.Is(err, errMCPStreamEnded) && method != "tools/call" && ctx.Err() == nil {
		res, err = c.callOnce(ctx, method, params, extra)
	}
	return res, err
}

func (c *mcpHTTPConn) callOnce(ctx context.Context, method string, params any, extra http.Header) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	body, err := json.Marshal(rpc.RpcOut{JSONRPC: "2.0", ID: rpcID(id), Method: method, Params: params})
	if err != nil {
		return nil, err
	}
	req, era := c.newRequest(ctx, http.MethodPost, method, body, extra)
	resp, err := mcpHTTPClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("reaching %s: %w", hostOf(c.url), unwrapURLError(err))
	}
	defer resp.Body.Close()
	if method == "initialize" && resp.StatusCode == http.StatusOK {
		if sid := resp.Header.Get("Mcp-Session-Id"); validSessionID(sid) {
			c.mu.Lock()
			c.session = sid
			c.mu.Unlock()
		}
	}
	if err := c.statusErr(resp, era); err != nil {
		return nil, err
	}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	var res json.RawMessage
	switch ct {
	case "text/event-stream":
		var resume sseResume
		res, err = c.readSSE(resp.Body, id, &resume)
		if era == McpEraLegacy {
			res, err = c.resumeSSE(ctx, id, res, err, &resume)
		}
	case "application/json", "":
		res, err = readJSONReply(resp.Body, id)
	default:
		return nil, fmt.Errorf("the server answered with %s, not JSON or an event stream", ct)
	}
	if err != nil && ctx.Err() != nil {
		// The stream was closed under us: that cancels on a modern server;
		// a legacy one wants to be told.
		if era == McpEraLegacy && method != "initialize" {
			go func() {
				_ = c.notify("notifications/cancelled", map[string]any{"requestId": id, "reason": "AI Hub stopped waiting (timeout or Stop)"})
			}()
		}
		return nil, ctx.Err()
	}
	return res, err
}

func validSessionID(s string) bool {
	if s == "" || len(s) > 1024 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

var authParamRe = regexp.MustCompile(`(?i)\b(resource_metadata|error|scope)\s*=\s*"([^"]*)"`)

// statusErr turns a non-success answer into an error. A 401 never leads to
// fetching the discovery URL the server names (SSRF, and CVE-2025-6514 was a
// command injection through it): the admin sets a token in config instead.
func (c *mcpHTTPConn) statusErr(resp *http.Response, era string) error {
	switch resp.StatusCode {
	case http.StatusOK:
		return nil
	case http.StatusAccepted:
		return errors.New("the server accepted the request but sent no answer (HTTP 202)")
	case http.StatusUnauthorized, http.StatusForbidden:
		params := map[string]string{}
		for _, m := range authParamRe.FindAllStringSubmatch(resp.Header.Get("WWW-Authenticate"), -1) {
			params[strings.ToLower(m[1])] = m[2]
		}
		if resp.StatusCode == http.StatusForbidden && params["error"] != "insufficient_scope" {
			break
		}
		return &mcpAuthError{msg: authHelp(resp.StatusCode, params, c.headers.Get("Authorization") != "")}
	case http.StatusNotFound:
		c.mu.Lock()
		// Judged by the session the request carried: another request may
		// have found it expired first.
		sent := resp.Request.Header.Get("Mcp-Session-Id")
		if sent != "" && c.session == sent {
			c.session = ""
		}
		c.mu.Unlock()
		if era == McpEraLegacy && sent != "" {
			return errMCPSessionExpired
		}
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	se := &mcpStatusError{status: resp.StatusCode}
	var m rpc.RpcMsg
	if json.Unmarshal(b, &m) == nil && m.Error != nil {
		se.rpc = m.Error
	} else {
		se.body = rpc.McpOneLine(string(b), 200)
	}
	return se
}

func authHelp(status int, params map[string]string, haveToken bool) string {
	switch {
	case status == http.StatusForbidden:
		return "the token in headers.Authorization lacks a permission this server needs (HTTP 403 insufficient_scope" + scopeNote(params) + ")"
	case haveToken:
		return "the server refused the token in headers.Authorization (HTTP 401); check that it is valid and not expired"
	case params["resource_metadata"] != "":
		return "needs an OAuth token: AI Hub doesn't sign in with OAuth; create a token for this server (a personal access token, for example) and set the header Authorization: Bearer ${TOKEN} in Settings, MCP servers"
	}
	return "needs credentials (HTTP 401): set an Authorization header (or the one the server wants) in Settings, MCP servers"
}

func scopeNote(p map[string]string) string {
	if p["scope"] != "" {
		return ", scope " + p["scope"]
	}
	return ""
}

func readJSONReply(r io.Reader, id int64) (json.RawMessage, error) {
	b, err := io.ReadAll(io.LimitReader(r, mcpMaxFrame+1))
	if err != nil {
		return nil, fmt.Errorf("reading the answer: %w", err)
	}
	if len(b) > mcpMaxFrame {
		return nil, errMCPTooBig
	}
	b = bytes.TrimSpace(b)
	var msgs []rpc.RpcMsg
	if len(b) > 0 && b[0] == '[' {
		if err := json.Unmarshal(b, &msgs); err != nil {
			return nil, fmt.Errorf("the answer isn't JSON-RPC: %v", err)
		}
	} else {
		var m rpc.RpcMsg
		if err := json.Unmarshal(b, &m); err != nil {
			return nil, fmt.Errorf("the answer isn't JSON-RPC: %s", rpc.McpOneLine(string(b), 120))
		}
		msgs = []rpc.RpcMsg{m}
	}
	for _, m := range msgs {
		n, ok := m.IdNum()
		if m.Method != "" || (ok && n != id) {
			continue
		}
		if m.Error != nil {
			return nil, m.Error
		}
		if ok && m.Result != nil {
			return m.Result, nil
		}
	}
	return nil, errors.New("the answer doesn't answer the request")
}

// readSSE reads events until the response to request id. Notifications
// before it go to onNote; a legacy server's own requests (ping) are answered.
// sseResume is where a legacy event stream left off: the last event id and
// the server's retry delay.
type sseResume struct {
	lastID string
	retry  time.Duration
}

// mcpMaxResumes caps how often one legacy request's stream is picked up again.
const mcpMaxResumes = 100

// resumeSSE follows a legacy (2025-11-25) server that ends a request's
// stream early, after an event with an id, and expects the client to fetch
// the rest with GET and Last-Event-ID (SSE polling). 2026-07-28 removed it.
func (c *mcpHTTPConn) resumeSSE(ctx context.Context, id int64, res json.RawMessage, err error, at *sseResume) (json.RawMessage, error) {
	for n := 0; n < mcpMaxResumes && errors.Is(err, errMCPStreamEnded) && at.lastID != ""; n++ {
		if !sleepCtx(ctx, min(max(at.retry, 50*time.Millisecond), 30*time.Second)) {
			return nil, ctx.Err()
		}
		req, era := c.newRequest(ctx, http.MethodGet, "", nil, nil)
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Last-Event-ID", at.lastID)
		resp, gerr := mcpHTTPClient.Do(req)
		if gerr != nil {
			return nil, fmt.Errorf("picking the event stream up again: %w", unwrapURLError(gerr))
		}
		if serr := c.statusErr(resp, era); serr != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("picking the event stream up again: %w", serr)
		}
		res, err = c.readSSE(resp.Body, id, at)
		resp.Body.Close()
	}
	return res, err
}

func (c *mcpHTTPConn) readSSE(r io.Reader, id int64, at *sseResume) (json.RawMessage, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	var data bytes.Buffer
	event := ""
	for {
		line, tooBig, err := readFrame(br, mcpMaxFrame)
		if tooBig || data.Len() > mcpMaxFrame {
			return nil, errMCPTooBig
		}
		switch {
		case len(line) == 0 && err == nil:
			if data.Len() > 0 && (event == "" || event == "message") {
				if res, rerr, done := c.handleEvent(data.Bytes(), id); done {
					return res, rerr
				}
			}
			data.Reset()
			event = ""
		case len(line) > 0 && line[0] == ':':
		case len(line) > 0:
			field, value, _ := bytes.Cut(line, []byte(":"))
			value = bytes.TrimPrefix(value, []byte(" "))
			switch string(field) {
			case "data":
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.Write(value)
			case "event":
				event = string(value)
			case "id":
				if at != nil && !bytes.ContainsRune(value, 0) {
					at.lastID = string(value)
				}
			case "retry":
				if ms, err := strconv.Atoi(string(value)); err == nil && at != nil {
					at.retry = time.Duration(ms) * time.Millisecond
				}
			}
		}
		if err != nil {
			if err == io.EOF {
				// A last event the server didn't end with a blank line.
				if data.Len() > 0 && (event == "" || event == "message") {
					if res, rerr, done := c.handleEvent(data.Bytes(), id); done {
						return res, rerr
					}
				}
				return nil, errMCPStreamEnded
			}
			return nil, fmt.Errorf("reading the event stream: %w", err)
		}
	}
}

func (c *mcpHTTPConn) handleEvent(b []byte, id int64) (json.RawMessage, error, bool) {
	var msgs []rpc.RpcMsg
	b = bytes.TrimSpace(b)
	if len(b) > 0 && b[0] == '[' {
		if json.Unmarshal(b, &msgs) != nil {
			return nil, nil, false
		}
	} else {
		var m rpc.RpcMsg
		if json.Unmarshal(b, &m) != nil {
			c.log("[ai-hub] an event that isn't JSON-RPC: " + rpc.McpOneLine(string(b), 200))
			return nil, nil, false
		}
		msgs = []rpc.RpcMsg{m}
	}
	for _, m := range msgs {
		switch {
		case m.IsRequest():
			out := rpc.RpcOut{JSONRPC: "2.0", ID: m.ID}
			if m.Method == "ping" {
				out.Result = struct{}{}
			} else {
				out.Error = &rpc.RpcError{Code: rpc.RpcMethodNotFound, Message: "AI Hub doesn't support " + m.Method}
			}
			go func() { _ = c.post(out) }()
		case m.Method != "":
			if c.onNote != nil {
				c.onNote(m.Method, m.Params)
			}
		default:
			if n, ok := m.IdNum(); ok && n == id {
				if m.Error != nil {
					return nil, m.Error, true
				}
				return m.Result, nil, true
			}
		}
	}
	return nil, nil, false
}

// post sends a notification or a response; the server answers 202.
func (c *mcpHTTPConn) post(m rpc.RpcOut) error {
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	req, era := c.newRequest(ctx, http.MethodPost, m.Method, body, nil)
	resp, err := mcpHTTPClient.Do(req)
	if err != nil {
		return fmt.Errorf("reaching %s: %w", hostOf(c.url), unwrapURLError(err))
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	switch resp.StatusCode {
	case http.StatusAccepted, http.StatusOK, http.StatusNoContent:
		return nil
	}
	return c.statusErr(resp, era)
}

func (c *mcpHTTPConn) notify(method string, params any) error {
	return c.post(rpc.RpcOut{JSONRPC: "2.0", Method: method, Params: params})
}

// close ends a legacy session with DELETE, as the spec asks.
func (c *mcpHTTPConn) close() {
	c.mu.Lock()
	session, era := c.session, c.era
	c.session = ""
	c.mu.Unlock()
	if session == "" || era != McpEraLegacy {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodDelete, c.url, nil)
	for k, v := range c.headers {
		req.Header[k] = v
	}
	req.Header.Set("Mcp-Session-Id", session)
	if resp, err := mcpHTTPClient.Do(req); err == nil {
		resp.Body.Close()
	}
}

// oldSSEEndpoint tells whether url is the deprecated HTTP+SSE transport: a
// GET opens an event stream whose first event is "endpoint".
func oldSSEEndpoint(ctx context.Context, c *mcpHTTPConn) bool {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, c.url, nil)
	for k, v := range c.headers {
		req.Header[k] = v
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := mcpHTTPClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	if ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type")); resp.StatusCode != http.StatusOK || ct != "text/event-stream" {
		return false
	}
	br := bufio.NewReaderSize(resp.Body, 4096)
	for i := 0; i < 20; i++ {
		line, tooBig, err := readFrame(br, 4096)
		if tooBig || err != nil {
			return false
		}
		if s := string(line); strings.HasPrefix(s, "event:") {
			return strings.TrimSpace(strings.TrimPrefix(s, "event:")) == "endpoint"
		}
	}
	return false
}

// encodeHeaderValue applies the spec's rule for Mcp-Name and Mcp-Param-*:
// plain when it is visible ASCII without edge spaces, else =?base64?…?=.
func encodeHeaderValue(v string) string {
	plain := v != "" && v == strings.TrimSpace(v) && !(strings.HasPrefix(v, "=?base64?") && strings.HasSuffix(v, "?="))
	for i := 0; plain && i < len(v); i++ {
		if v[i] != ' ' && v[i] != '\t' && (v[i] < 0x21 || v[i] > 0x7e) {
			plain = false
		}
	}
	if plain || v == "" {
		return v
	}
	return "=?base64?" + base64.StdEncoding.EncodeToString([]byte(v)) + "?="
}

func hostOf(raw string) string {
	if i := strings.Index(raw, "://"); i >= 0 {
		raw = raw[i+3:]
	}
	if i := strings.IndexAny(raw, "/?#"); i >= 0 {
		raw = raw[:i]
	}
	return raw
}

func unwrapURLError(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// sleepCtx waits d; false when ctx ended first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}
