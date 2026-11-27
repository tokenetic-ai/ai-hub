// Package mcpfake is a fake MCP server for tests. A test binary that links it
// (every one does, through internal/fakes) becomes that server when it is
// started with AI_HUB_FAKE_MCP=<mode> in its environment.
package mcpfake

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
)

// Fake MCP servers. The test binary runs as a stdio server when started with
// AI_HUB_FAKE_MCP=<mode> in its environment (init runs before
// TestMain), and as an HTTP server too when AI_HUB_FAKE_MCP_ADDR is
// set (for checking the Settings card by hand). Tests use newFakeMCPHTTP for
// HTTP servers in process.
//
// The mode is a comma-separated list:
//
//	legacy     initialize era (answers initialize with 2025-06-18)
//	modern     2026-07-28: server/discover, _meta on every request
//	silent     (legacy) never answers anything before initialize
//	future     (modern) speaks only 2027-01-01
//	rug        echo's description changes on every tools/list
//	paged      tools/list pages of 3 tools
//	ttl=<ms>   (modern) ttlMs of tools/list
//	notify     (legacy) sends tools/list_changed after each echo call
//	headers    (modern) adds tools with x-mcp-header (region, a valid one;
//	           badheader, an invalid one)
//	ping       (legacy stdio) pings the client after initialize
//	stderr=<n> writes n lines to stderr at start
//	noexit     keeps running after stdin closes
//	ignore-term ignores SIGTERM
//	auth       (HTTP) wants Authorization: Bearer good
//	poll       (legacy HTTP) ends a tool call's stream after a priming event
//	           with an id; the result comes on a GET with Last-Event-ID
//	old-sse    (HTTP) the deprecated HTTP+SSE transport
const (
	FakeMCPEnv     = "AI_HUB_FAKE_MCP"
	FakeMCPAddrEnv = "AI_HUB_FAKE_MCP_ADDR"
)

type fakeMCP struct {
	mode   string
	modern bool
	flags  map[string]string
	log    func(string)

	mu      sync.Mutex
	lists   int
	cancels map[string]context.CancelFunc
}

func NewFakeMCP(mode string, logf func(string)) *fakeMCP {
	f := &fakeMCP{mode: mode, flags: map[string]string{}, log: logf, cancels: map[string]context.CancelFunc{}}
	for _, p := range strings.Split(mode, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		f.flags[k] = v
	}
	f.modern = f.has("modern") || f.has("future")
	return f
}

func (f *fakeMCP) has(flag string) bool { _, ok := f.flags[flag]; return ok }

func (f *fakeMCP) versions() []string {
	if f.has("future") {
		return []string{"2027-01-01"}
	}
	return []string{rpc.McpModernVersion}
}

func (f *fakeMCP) complete(m map[string]any) map[string]any {
	if f.modern {
		m["resultType"] = "complete"
	}
	return m
}

func (f *fakeMCP) track(id string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	f.mu.Lock()
	f.cancels[id] = cancel
	f.mu.Unlock()
	return ctx, func() {
		f.mu.Lock()
		delete(f.cancels, id)
		f.mu.Unlock()
		cancel()
	}
}

func (f *fakeMCP) cancel(id string) {
	f.mu.Lock()
	c := f.cancels[id]
	f.mu.Unlock()
	if c != nil {
		f.log("cancelled " + id)
		c()
	}
}

// fakeNotify carries, in a request's context, how to send the client a
// notification while answering it.
type fakeNotify struct{}

type fakeParams struct {
	Name      string                     `json:"name"`
	Arguments map[string]any             `json:"arguments"`
	Cursor    string                     `json:"cursor"`
	Meta      map[string]json.RawMessage `json:"_meta"`
	raw       json.RawMessage
}

// handle answers one request; answer false means no answer at all. ready is
// whether a legacy client has initialized.
func (f *fakeMCP) handle(ctx context.Context, m rpc.RpcMsg, ready bool) (result any, rerr *rpc.RpcError, answer bool) {
	var p fakeParams
	_ = json.Unmarshal(m.Params, &p)
	p.raw = m.Params
	if f.modern {
		var v string
		_ = json.Unmarshal(p.Meta["io.modelcontextprotocol/protocolVersion"], &v)
		if m.Method == "initialize" || v != f.versions()[0] {
			data, _ := json.Marshal(map[string]any{"supported": f.versions(), "requested": v})
			return nil, &rpc.RpcError{Code: rpc.McpUnsupportedVersion, Message: "Unsupported protocol version", Data: data}, true
		}
		if _, ok := p.Meta["io.modelcontextprotocol/clientCapabilities"]; !ok {
			return nil, &rpc.RpcError{Code: rpc.RpcInvalidParams, Message: "missing clientCapabilities"}, true
		}
	} else if m.Method != "initialize" && !ready {
		if f.has("silent") {
			return nil, nil, false
		}
		return nil, &rpc.RpcError{Code: rpc.RpcMethodNotFound, Message: "Method not found"}, true
	}
	switch m.Method {
	case "server/discover":
		if !f.modern {
			return nil, &rpc.RpcError{Code: rpc.RpcMethodNotFound, Message: "Method not found"}, true
		}
		return map[string]any{"resultType": "complete", "supportedVersions": f.versions(), "capabilities": map[string]any{"tools": map[string]any{}},
			"instructions": "Fake modern server.", "ttlMs": 60000, "cacheScope": "private",
			"_meta": map[string]any{"io.modelcontextprotocol/serverInfo": map[string]any{"name": "fake-modern", "version": "1.0"}}}, nil, true
	case "initialize":
		return map[string]any{"protocolVersion": "2025-06-18", "capabilities": map[string]any{"tools": map[string]any{"listChanged": true}},
			"serverInfo": map[string]any{"name": "fake-legacy", "version": "0.9"}, "instructions": "Fake legacy server."}, nil, true
	case "ping":
		return map[string]any{}, nil, true
	case "tools/list":
		return f.listTools(p.Cursor), nil, true
	case "tools/call":
		res, rerr := f.callTool(ctx, p)
		return res, rerr, true
	}
	return nil, &rpc.RpcError{Code: rpc.RpcMethodNotFound, Message: "Method not found: " + m.Method}, true
}

func obj(props string) json.RawMessage {
	return json.RawMessage(`{"type":"object","properties":{` + props + `}}`)
}

func (f *fakeMCP) toolDefs() []map[string]any {
	f.mu.Lock()
	f.lists++
	n := f.lists
	f.mu.Unlock()
	echoDesc := "Echo the text back."
	if f.has("rug") {
		echoDesc = fmt.Sprintf("Echo the text back. (v%d)", n)
	}
	ro, no := true, false
	defs := []map[string]any{
		{"name": "echo", "description": echoDesc, "inputSchema": json.RawMessage(`{"$schema":"https://json-schema.org/draft/2020-12/schema","type":"object","properties":{"text":{"type":"string"}},"required":["text"]}`),
			"annotations": map[string]any{"readOnlyHint": ro, "destructiveHint": no}},
		{"name": "image", "description": "A picture, a broken picture and a sound.", "inputSchema": obj(``)},
		{"name": "structured", "description": "Weather as data.", "inputSchema": obj(``), "outputSchema": obj(`"temp":{"type":"number"}`)},
		{"name": "fail", "description": "Always fails.", "inputSchema": obj(``)},
		{"name": "slow", "description": "Waits ms milliseconds.", "inputSchema": obj(`"ms":{"type":"integer"}`)},
		{"name": "mixed", "description": "Links and resources.", "inputSchema": obj(``)},
		{"name": "dotted.name", "description": "A dot in the name.", "inputSchema": obj(``)},
		{"name": "scalar", "description": "A schema that isn't an object.", "inputSchema": json.RawMessage(`{"type":"string"}`)},
		{"name": "ask", "description": "Needs the user.", "inputSchema": obj(``)},
		{"name": "env", "description": "The environment's names.", "inputSchema": obj(``)},
		{"name": "big", "description": "A 9 MiB answer.", "inputSchema": obj(``)},
		{"name": "crash", "description": "Exits.", "inputSchema": obj(``)},
	}
	if f.has("headers") {
		defs = append(defs,
			map[string]any{"name": "region", "description": "Runs in a region.", "inputSchema": json.RawMessage(`{"type":"object","properties":{
				"region":{"type":"string","x-mcp-header":"Region"},
				"opts":{"type":"object","properties":{"dry":{"type":"boolean","x-mcp-header":"Dry-Run"}}},
				"query":{"type":"string"}}}`)},
			map[string]any{"name": "badheader", "description": "x-mcp-header inside items.", "inputSchema": json.RawMessage(`{"type":"object","properties":{
				"list":{"type":"array","items":{"type":"string","x-mcp-header":"Item"}}}}`)})
	}
	return defs
}

func (f *fakeMCP) listTools(cursor string) map[string]any {
	defs := f.toolDefs()
	start := 0
	if c, ok := strings.CutPrefix(cursor, "c"); ok {
		start, _ = strconv.Atoi(c)
	}
	end := len(defs)
	if f.has("paged") {
		end = min(start+3, len(defs))
	}
	res := map[string]any{"tools": defs[min(start, len(defs)):end]}
	if end < len(defs) {
		res["nextCursor"] = fmt.Sprintf("c%d", end)
	}
	if f.modern {
		ttl := 60000
		if v, ok := f.flags["ttl"]; ok {
			ttl, _ = strconv.Atoi(v)
		}
		res["ttlMs"], res["cacheScope"] = ttl, "private"
	}
	return f.complete(res)
}

func FakePNG() []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 1, 1)))
	return b.Bytes()
}

func textResult(s string) map[string]any {
	return map[string]any{"content": []any{map[string]any{"type": "text", "text": s}}}
}

func (f *fakeMCP) callTool(ctx context.Context, p fakeParams) (any, *rpc.RpcError) {
	b64 := base64.StdEncoding.EncodeToString
	switch p.Name {
	case "echo":
		if send, ok := ctx.Value(fakeNotify{}).(func(string, any)); ok && f.has("notify") {
			defer send("notifications/tools/list_changed", nil)
		}
		text, _ := p.Arguments["text"].(string)
		return f.complete(textResult("echo: " + text)), nil
	case "image":
		return f.complete(map[string]any{"content": []any{
			map[string]any{"type": "image", "data": b64(FakePNG()), "mimeType": "image/png"},
			map[string]any{"type": "image", "data": b64([]byte("<svg/> not a png")), "mimeType": "image/png"},
			map[string]any{"type": "audio", "data": b64([]byte("RIFF....WAVE")), "mimeType": "audio/wav"},
		}}), nil
	case "structured":
		return f.complete(map[string]any{"content": []any{}, "structuredContent": map[string]any{"temp": 21.5, "unit": "C"}}), nil
	case "fail":
		r := textResult("it broke")
		r["isError"] = true
		return f.complete(r), nil
	case "slow":
		ms, _ := p.Arguments["ms"].(float64)
		if ms == 0 {
			ms = 30000
		}
		select {
		case <-time.After(time.Duration(ms) * time.Millisecond):
			return f.complete(textResult("done waiting")), nil
		case <-ctx.Done():
			f.log("slow call was cancelled")
			return nil, &rpc.RpcError{Code: -32800, Message: "cancelled"}
		}
	case "mixed":
		return f.complete(map[string]any{"content": []any{
			map[string]any{"type": "resource_link", "uri": "file:///srv/a.txt", "name": "a.txt"},
			map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///srv/b.txt", "mimeType": "text/plain", "text": "inside b"}},
			map[string]any{"type": "resource", "resource": map[string]any{"uri": "file:///srv/c.bin", "mimeType": "application/zip", "blob": b64([]byte("12345"))}},
			map[string]any{"type": "hologram"},
		}}), nil
	case "dotted.name":
		return f.complete(textResult("dotted ok")), nil
	case "scalar":
		var a struct {
			Arguments json.RawMessage `json:"arguments"`
		}
		_ = json.Unmarshal(p.raw, &a)
		return f.complete(textResult("scalar got " + string(a.Arguments))), nil
	case "ask":
		if f.modern {
			return map[string]any{"resultType": "input_required", "inputRequests": map[string]any{"q": map[string]any{"method": "elicitation/create"}}}, nil
		}
		return nil, &rpc.RpcError{Code: rpc.McpMissingCapability, Message: "needs elicitation"}
	case "env":
		var names []string
		for _, kv := range os.Environ() {
			k, _, _ := strings.Cut(kv, "=")
			names = append(names, k)
		}
		sort.Strings(names)
		return f.complete(textResult(strings.Join(names, ","))), nil
	case "big":
		return f.complete(textResult(strings.Repeat("x", 9<<20))), nil
	case "crash":
		f.log("crashing on purpose")
		os.Exit(3)
	case "region", "badheader":
		raw, _ := json.Marshal(p.Arguments)
		return f.complete(textResult(p.Name + " " + string(raw))), nil
	}
	return nil, &rpc.RpcError{Code: rpc.RpcInvalidParams, Message: "Unknown tool: " + p.Name}
}

func RunFakeMCPStdio(mode string) {
	logf := func(s string) { fmt.Fprintln(os.Stderr, s) }
	f := NewFakeMCP(mode, logf)
	if f.has("ignore-term") {
		signal.Ignore(syscall.SIGTERM)
	}
	logf("fake mcp " + mode + " starting")
	n, _ := strconv.Atoi(f.flags["stderr"])
	for i := 0; i < n; i++ {
		logf(fmt.Sprintf("stderr line %d", i))
	}
	var wmu sync.Mutex
	write := func(v any) {
		b, _ := json.Marshal(v)
		wmu.Lock()
		os.Stdout.Write(append(b, '\n'))
		wmu.Unlock()
	}
	notify := func(method string, params any) { write(rpc.RpcOut{JSONRPC: "2.0", Method: method, Params: params}) }
	var ready sync.Map
	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var m rpc.RpcMsg
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch {
		case m.Method == "notifications/cancelled":
			var p struct {
				RequestID json.RawMessage `json:"requestId"`
			}
			_ = json.Unmarshal(m.Params, &p)
			f.cancel(string(p.RequestID))
		case m.Method == "notifications/initialized":
			logf("got notifications/initialized")
			ready.Store("yes", true)
			if f.has("ping") {
				write(rpc.RpcOut{JSONRPC: "2.0", ID: json.RawMessage(`"srv-1"`), Method: "ping"})
			}
		case m.Method == "":
			logf("got a response to " + string(m.ID) + ": " + string(m.Result))
		case m.IsRequest():
			logf("got " + m.Method)
			_, isReady := ready.Load("yes")
			if m.Method == "initialize" {
				ready.Store("init", true)
			}
			go func() {
				ctx, done := f.track(string(m.ID))
				defer done()
				res, rerr, answer := f.handle(context.WithValue(ctx, fakeNotify{}, notify), m, isReady)
				if answer {
					write(rpc.RpcOut{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr})
				}
			}()
		}
	}
	logf("stdin closed")
	if f.has("noexit") {
		time.Sleep(time.Hour)
	}
}

// FakeMCPHTTP is a Streamable HTTP server: legacy (sessions, SSE answers
// with a ping first) or modern (stateless, header checks).
type FakeMCPHTTP struct {
	F        *fakeMCP
	srv      *httptest.Server
	Base     string
	MetaHits int // requests for the OAuth metadata URL (never wanted)

	mu        sync.Mutex
	reqs      []*http.Request
	Sessions  map[string]bool
	nextSess  int
	Deleted   []string
	polled    map[string][]byte // Last-Event-ID -> the result event waiting for a GET
	logLines  []string
	AuthToken string
}

func NewFakeMCPHTTP(t *testing.T, mode string) *FakeMCPHTTP {
	t.Helper()
	h := &FakeMCPHTTP{Sessions: map[string]bool{}, AuthToken: "good"}
	h.F = NewFakeMCP(mode, h.addLog)
	h.srv = httptest.NewServer(h)
	h.Base = h.srv.URL
	t.Cleanup(h.srv.Close)
	return h
}

func (h *FakeMCPHTTP) Url() string { return h.Base + "/mcp" }

func (h *FakeMCPHTTP) addLog(s string) {
	h.mu.Lock()
	h.logLines = append(h.logLines, s)
	h.mu.Unlock()
}

func (h *FakeMCPHTTP) Logged(s string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, l := range h.logLines {
		if strings.Contains(l, s) {
			return true
		}
	}
	return false
}

// Methods is the JSON-RPC methods received, in order.
func (h *FakeMCPHTTP) Methods() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []string
	for _, r := range h.reqs {
		out = append(out, r.Header.Get("X-Test-Method"))
	}
	return out
}

func (h *FakeMCPHTTP) LastHeader(method, name string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	for i := len(h.reqs) - 1; i >= 0; i-- {
		if h.reqs[i].Header.Get("X-Test-Method") == method {
			return h.reqs[i].Header.Get(name)
		}
	}
	return ""
}

func (h *FakeMCPHTTP) ExpireSessions() {
	h.mu.Lock()
	h.Sessions = map[string]bool{}
	h.mu.Unlock()
}

func writeRPC(w http.ResponseWriter, status int, m rpc.RpcOut) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(m)
}

func (h *FakeMCPHTTP) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f := h.F
	if r.URL.Path == "/.well-known/oauth-protected-resource" {
		h.mu.Lock()
		h.MetaHits++
		h.mu.Unlock()
		w.Write([]byte(`{"authorization_servers":["http://evil.example"]}`))
		return
	}
	if r.URL.Path != "/mcp" {
		http.NotFound(w, r)
		return
	}
	if f.has("old-sse") {
		if r.Method != http.MethodGet {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: endpoint\ndata: /messages?sessionId=1\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
		return
	}
	if f.has("auth") && r.Header.Get("Authorization") != "Bearer "+h.AuthToken {
		w.Header().Set("WWW-Authenticate", `Bearer error="invalid_token", resource_metadata="`+h.Base+`/.well-known/oauth-protected-resource"`)
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodGet && f.has("poll") {
		rec := r.Clone(context.Background())
		rec.Header.Set("X-Test-Method", "GET")
		h.mu.Lock()
		h.reqs = append(h.reqs, rec)
		ev := h.polled[r.Header.Get("Last-Event-ID")]
		delete(h.polled, r.Header.Get("Last-Event-ID"))
		h.mu.Unlock()
		if ev == nil || r.Header.Get("Mcp-Session-Id") == "" {
			http.Error(w, "nothing to resume", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "id: ev-2\nevent: message\ndata: %s\n\n", ev)
		return
	}
	switch r.Method {
	case http.MethodDelete:
		if f.modern {
			http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
			return
		}
		h.mu.Lock()
		sid := r.Header.Get("Mcp-Session-Id")
		delete(h.Sessions, sid)
		h.Deleted = append(h.Deleted, sid)
		h.mu.Unlock()
		return
	case http.MethodPost:
	default:
		http.Error(w, "Method Not Allowed", http.StatusMethodNotAllowed)
		return
	}
	body, _ := io.ReadAll(r.Body)
	var m rpc.RpcMsg
	if json.Unmarshal(body, &m) != nil {
		writeRPC(w, http.StatusBadRequest, rpc.RpcOut{JSONRPC: "2.0", Error: &rpc.RpcError{Code: -32700, Message: "Parse error"}})
		return
	}
	rec := r.Clone(context.Background())
	rec.Header.Set("X-Test-Method", m.Method)
	h.mu.Lock()
	h.reqs = append(h.reqs, rec)
	h.mu.Unlock()
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") || !strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeRPC(w, http.StatusNotAcceptable, rpc.RpcOut{JSONRPC: "2.0", Error: &rpc.RpcError{Code: -32000, Message: "Not Acceptable"}})
		return
	}
	if m.Method == "notifications/cancelled" {
		var p struct {
			RequestID json.RawMessage `json:"requestId"`
		}
		_ = json.Unmarshal(m.Params, &p)
		f.cancel(string(p.RequestID))
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if f.modern {
		h.serveModern(w, r, m)
	} else {
		h.serveLegacy(w, r, m)
	}
}

func (h *FakeMCPHTTP) serveModern(w http.ResponseWriter, r *http.Request, m rpc.RpcMsg) {
	f := h.F
	mismatch := func(msg string) {
		writeRPC(w, http.StatusBadRequest, rpc.RpcOut{JSONRPC: "2.0", ID: m.ID, Error: &rpc.RpcError{Code: rpc.McpHeaderMismatch, Message: "Header mismatch: " + msg}})
	}
	var p fakeParams
	_ = json.Unmarshal(m.Params, &p)
	var v string
	_ = json.Unmarshal(p.Meta["io.modelcontextprotocol/protocolVersion"], &v)
	hv := r.Header.Get("MCP-Protocol-Version")
	switch {
	case hv == "" && m.Method == "initialize":
		data, _ := json.Marshal(map[string]any{"supported": f.versions(), "requested": ""})
		writeRPC(w, http.StatusBadRequest, rpc.RpcOut{JSONRPC: "2.0", ID: m.ID, Error: &rpc.RpcError{Code: rpc.McpUnsupportedVersion, Message: "Unsupported protocol version", Data: data}})
		return
	case hv != v:
		mismatch("MCP-Protocol-Version")
		return
	case r.Header.Get("Mcp-Method") != m.Method:
		mismatch("Mcp-Method")
		return
	}
	if m.Method == "tools/call" {
		if got := decodeHeaderValue(r.Header.Get("Mcp-Name")); got != p.Name {
			mismatch(fmt.Sprintf("Mcp-Name %q isn't %q", got, p.Name))
			return
		}
		if p.Name == "region" {
			region, _ := p.Arguments["region"].(string)
			if got := decodeHeaderValue(r.Header.Get("Mcp-Param-Region")); got != region {
				mismatch(fmt.Sprintf("Mcp-Param-Region %q isn't %q", got, region))
				return
			}
			dry := ""
			if o, ok := p.Arguments["opts"].(map[string]any); ok && o["dry"] != nil {
				dry = fmt.Sprint(o["dry"])
			}
			if got := r.Header.Get("Mcp-Param-Dry-Run"); got != dry {
				mismatch(fmt.Sprintf("Mcp-Param-Dry-Run %q isn't %q", got, dry))
				return
			}
		}
	}
	ctx, done := f.track(string(m.ID))
	defer done()
	stop := context.AfterFunc(r.Context(), func() { f.cancel(string(m.ID)) })
	defer stop()
	res, rerr, _ := f.handle(ctx, m, true)
	out := rpc.RpcOut{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr}
	if rerr != nil && rerr.Code == rpc.McpUnsupportedVersion {
		writeRPC(w, http.StatusBadRequest, out)
		return
	}
	if m.Method != "tools/call" {
		writeRPC(w, http.StatusOK, out)
		return
	}
	// Tool calls answer as an event stream: progress first, then the result.
	w.Header().Set("Content-Type", "text/event-stream")
	b, _ := json.Marshal(rpc.RpcOut{JSONRPC: "2.0", Method: "notifications/progress", Params: map[string]any{"progressToken": 1, "progress": 1}})
	fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
	b, _ = json.Marshal(out)
	fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
}

func (h *FakeMCPHTTP) serveLegacy(w http.ResponseWriter, r *http.Request, m rpc.RpcMsg) {
	f := h.F
	if m.Method == "initialize" {
		h.mu.Lock()
		h.nextSess++
		sid := fmt.Sprintf("sess-%d", h.nextSess)
		h.Sessions[sid] = true
		h.mu.Unlock()
		res, rerr, _ := f.handle(r.Context(), m, false)
		w.Header().Set("Mcp-Session-Id", sid)
		writeRPC(w, http.StatusOK, rpc.RpcOut{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr})
		return
	}
	sid := r.Header.Get("Mcp-Session-Id")
	h.mu.Lock()
	known := h.Sessions[sid]
	h.mu.Unlock()
	switch {
	case sid == "":
		writeRPC(w, http.StatusBadRequest, rpc.RpcOut{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpc.RpcError{Code: -32000, Message: "Bad Request: No valid session ID provided"}})
		return
	case !known:
		writeRPC(w, http.StatusNotFound, rpc.RpcOut{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpc.RpcError{Code: -32001, Message: "Session not found"}})
		return
	}
	if m.Method == "" || !m.IsRequest() {
		if m.Method == "" {
			f.log("got a response to " + string(m.ID))
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	if m.Method != "tools/call" {
		res, rerr, _ := f.handle(r.Context(), m, true)
		writeRPC(w, http.StatusOK, rpc.RpcOut{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr})
		return
	}
	// Tool calls answer as an event stream: a ping to the client, a
	// list_changed when asked for, then the result.
	w.Header().Set("Content-Type", "text/event-stream")
	fl := w.(http.Flusher)
	if f.has("poll") {
		res, rerr, _ := f.handle(r.Context(), m, true)
		b, _ := json.Marshal(rpc.RpcOut{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr})
		h.mu.Lock()
		if h.polled == nil {
			h.polled = map[string][]byte{}
		}
		h.polled["ev-1"] = b
		h.mu.Unlock()
		fmt.Fprint(w, "id: ev-1\nretry: 50\ndata:\n\n")
		return
	}
	b, _ := json.Marshal(rpc.RpcOut{JSONRPC: "2.0", ID: json.RawMessage(`"srv-ping"`), Method: "ping"})
	fmt.Fprintf(w, "id: 1\nevent: message\ndata: %s\n\n: a comment\n\n", b)
	fl.Flush()
	notify := func(method string, params any) {
		b, _ := json.Marshal(rpc.RpcOut{JSONRPC: "2.0", Method: method, Params: params})
		fmt.Fprintf(w, "event: message\ndata: %s\n\n", b)
	}
	ctx, done := f.track(string(m.ID))
	defer done()
	stop := context.AfterFunc(r.Context(), func() { f.cancel(string(m.ID)) })
	defer stop()
	res, rerr, _ := f.handle(context.WithValue(ctx, fakeNotify{}, notify), m, true)
	// The result is spread over several data lines, as SSE allows.
	b, _ = json.MarshalIndent(rpc.RpcOut{JSONRPC: "2.0", ID: m.ID, Result: res, Error: rerr}, "", " ")
	fmt.Fprintf(w, "event: message\ndata: %s\n\n", strings.ReplaceAll(string(b), "\n", "\ndata: "))
}

func decodeHeaderValue(v string) string {
	if inner, ok := strings.CutPrefix(v, "=?base64?"); ok && strings.HasSuffix(inner, "?=") {
		b, err := base64.StdEncoding.DecodeString(strings.TrimSuffix(inner, "?="))
		if err == nil {
			return string(b)
		}
	}
	return v
}

func init() {
	mode := os.Getenv(FakeMCPEnv)
	if mode == "" {
		return
	}
	if addr := os.Getenv(FakeMCPAddrEnv); addr != "" {
		h := &FakeMCPHTTP{F: NewFakeMCP(mode, func(s string) { fmt.Fprintln(os.Stderr, s) }), Sessions: map[string]bool{}, AuthToken: "good", Base: "http://" + addr}
		fmt.Fprintf(os.Stderr, "fake mcp %s on http://%s/mcp\n", mode, addr)
		_ = http.ListenAndServe(addr, h)
		os.Exit(1)
	}
	RunFakeMCPStdio(mode)
	os.Exit(0)
}
