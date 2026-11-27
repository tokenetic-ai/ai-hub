package mcp

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/mcpfake"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
)

func TestMCPHTTPLegacySessionAndEventStreams(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "legacy,notify")
	s := newTestMCPServer(t, "h", config.MCPServerConf{URL: h.Url()})
	sess := mustSession(t, s)
	if sess.era != McpEraLegacy || sess.version != "2025-06-18" {
		t.Fatalf("session %+v", sess)
	}
	mustTools(t, s)
	if got := h.Methods(); !slices.Equal(got, []string{"server/discover", "initialize", "notifications/initialized", "tools/list"}) {
		t.Errorf("methods %v", got)
	}
	if sid, v := h.LastHeader("tools/list", "Mcp-Session-Id"), h.LastHeader("tools/list", "MCP-Protocol-Version"); sid != "sess-1" || v != "2025-06-18" {
		t.Errorf("tools/list headers: session %q version %q", sid, v)
	}
	if h.LastHeader("tools/list", "Mcp-Method") != "" {
		t.Error("legacy requests got the modern Mcp-Method header")
	}
	// tools/call answers as an event stream that pings us first, says the
	// list changed, and splits the result over several data lines.
	if r := callFake(t, s, "echo", `{"text":"über"}`); r.Text != "echo: über" {
		t.Fatalf("echo: %+v", r)
	}
	fakes.WaitFor(t, 3*time.Second, "the answer to the server's ping", func() bool { return h.Logged(`got a response to "srv-ping"`) })
	s.mu.Lock()
	stale := s.toolsFor == nil
	s.mu.Unlock()
	if !stale {
		t.Error("tools/list_changed on the stream didn't drop the cached list")
	}
	s.Close()
	if h.Deleted == nil || h.Deleted[0] != "sess-1" {
		t.Errorf("close didn't end the session with DELETE: %v", h.Deleted)
	}
}

func TestMCPHTTPLegacySessionExpiryInitializesAgain(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	s := newTestMCPServer(t, "h", config.MCPServerConf{URL: h.Url()})
	if r := callFake(t, s, "echo", `{"text":"1"}`); r.Text != "echo: 1" {
		t.Fatalf("first: %+v", r)
	}
	h.ExpireSessions()
	if r := callFake(t, s, "echo", `{"text":"2"}`); r.Text != "echo: 2" {
		t.Fatalf("after expiry: %+v\n%v", r, s.Logs.Lines())
	}
	inits := 0
	for _, m := range h.Methods() {
		if m == "initialize" {
			inits++
		}
		if m == "server/discover" && inits > 0 {
			t.Error("the era was probed again after a session expired")
		}
	}
	if inits != 2 || h.LastHeader("tools/call", "Mcp-Session-Id") != "sess-2" {
		t.Errorf("initializes %d, session %q", inits, h.LastHeader("tools/call", "Mcp-Session-Id"))
	}
}

func TestMCPHTTPModernSendsTheRequiredHeaders(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "modern,headers")
	s := newTestMCPServer(t, "h", config.MCPServerConf{URL: h.Url(), Headers: map[string]string{"X-Team": "lab"}})
	toolList := mustTools(t, s)
	if got := h.Methods(); !slices.Equal(got, []string{"server/discover", "tools/list"}) {
		t.Errorf("methods %v (a modern server needs no initialize)", got)
	}
	for _, m := range []string{"server/discover", "tools/list"} {
		if h.LastHeader(m, "MCP-Protocol-Version") != rpc.McpModernVersion || h.LastHeader(m, "Mcp-Method") != m || h.LastHeader(m, "X-Team") != "lab" {
			t.Errorf("%s headers: %v", m, h.LastHeader(m, "Mcp-Method"))
		}
	}
	if h.LastHeader("tools/list", "Mcp-Session-Id") != "" {
		t.Error("a modern request carried a session id")
	}
	names := toolNames(toolList)
	if !slices.Contains(names, "region") || slices.Contains(names, "badheader") {
		t.Errorf("tools %v: region kept, badheader dropped", names)
	}
	if st := s.Status(); len(st.Dropped) != 1 || !strings.Contains(st.Dropped[0], "badheader") {
		t.Errorf("dropped %v", st.Dropped)
	}
	region := toolList[slices.Index(names, "region")]
	if strings.Contains(string(region.InputSchema), "x-mcp-header") {
		t.Errorf("x-mcp-header left in the schema: %s", region.InputSchema)
	}
	for args, want := range map[string]string{
		`{"region":"eu-west1","opts":{"dry":true},"query":"q"}`: "eu-west1",
		`{"region":"Zürich "}`:                                  "=?base64?WsO8cmljaCA=?=",
		`{"query":"no region"}`:                                 "",
	} {
		r := callFake(t, s, "region", args)
		if r.Err != "" || !strings.HasPrefix(r.Text, "region ") {
			t.Errorf("region %s: %+v", args, r)
		}
		if got := h.LastHeader("tools/call", "Mcp-Param-Region"); got != want {
			t.Errorf("region %s: Mcp-Param-Region %q, want %q", args, got, want)
		}
	}
	if r := callFake(t, s, "dotted.name", `{}`); r.Text != "dotted ok" || h.LastHeader("tools/call", "Mcp-Name") != "dotted.name" {
		t.Errorf("dotted: %+v %q", r, h.LastHeader("tools/call", "Mcp-Name"))
	}
}

func TestMCPHTTPLegacyStreamIsPickedUpAgain(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "legacy,poll")
	s := newTestMCPServer(t, "h", config.MCPServerConf{URL: h.Url()})
	start := time.Now()
	if r := callFake(t, s, "echo", `{"text":"later"}`); r.Text != "echo: later" {
		t.Fatalf("polled result: %+v", r)
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Error("the server's retry delay wasn't respected")
	}
	if got := h.LastHeader("GET", "Last-Event-ID"); got != "ev-1" || h.LastHeader("GET", "Mcp-Session-Id") != "sess-1" {
		t.Errorf("GET Last-Event-ID %q", got)
	}
	m := mcpfake.NewFakeMCPHTTP(t, "modern")
	c := &mcpHTTPConn{url: m.Url(), log: func(string) {}}
	c.setProtocol(McpEraModern, rpc.McpModernVersion)
	if _, err := c.resumeSSE(context.Background(), 1, nil, errMCPStreamEnded, &sseResume{}); err != errMCPStreamEnded {
		t.Errorf("without an event id there is nothing to pick up: %v", err)
	}
}

func TestMCPHeaderValueEncoding(t *testing.T) {
	for in, want := range map[string]string{
		"us-west1":            "us-west1",
		"Hello, 世界":           "=?base64?SGVsbG8sIOS4lueVjA==?=",
		" padded ":            "=?base64?IHBhZGRlZCA=?=",
		"line1\nline2":        "=?base64?bGluZTEKbGluZTI=?=",
		"=?base64?literal?=":  "=?base64?PT9iYXNlNjQ/bGl0ZXJhbD89?=",
		"tab\tinside is fine": "tab\tinside is fine",
	} {
		if got := encodeHeaderValue(in); got != want {
			t.Errorf("%q: %q, want %q", in, got, want)
		}
	}
}

func TestMCPHTTPRedirectsStayOnTheHost(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "modern")
	same := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/old" {
			http.Redirect(w, r, "/mcp", http.StatusPermanentRedirect)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer same.Close()
	s := newTestMCPServer(t, "same", config.MCPServerConf{URL: same.URL + "/old"})
	if r := callFake(t, s, "echo", `{"text":"moved"}`); r.Text != "echo: moved" {
		t.Errorf("same-host redirect: %+v", r)
	}

	away := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, h.Url(), http.StatusTemporaryRedirect)
	}))
	defer away.Close()
	s2 := newTestMCPServer(t, "away", config.MCPServerConf{URL: away.URL + "/mcp"})
	r := callFake(t, s2, "echo", `{"text":"x"}`)
	if !strings.Contains(r.Err, "another host") {
		t.Errorf("cross-host redirect: %+v", r)
	}
	if st := s2.Status(); st.State != mcpStateError {
		t.Errorf("state %s", st.State)
	}

	post2get := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/elsewhere", http.StatusFound)
	}))
	defer post2get.Close()
	s3 := newTestMCPServer(t, "p2g", config.MCPServerConf{URL: post2get.URL + "/mcp"})
	if r := callFake(t, s3, "echo", `{}`); !strings.Contains(r.Err, "became GET") {
		t.Errorf("POST turned into GET by a redirect: %+v", r)
	}
}

func TestMCPHTTPNeedsAuthWithoutFollowingDiscovery(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "modern,auth")
	s := newTestMCPServer(t, "gh", config.MCPServerConf{URL: h.Url()})
	r := callFake(t, s, "echo", `{"text":"x"}`)
	st := s.Status()
	if st.State != mcpStateAuth || !strings.Contains(st.Error, "OAuth token") || !strings.Contains(r.Err, "Authorization: Bearer") {
		t.Errorf("no token: %+v / %+v", st.State, r)
	}
	t.Setenv("MCP_TEST_PAT", "wrong")
	s2 := newTestMCPServer(t, "gh2", config.MCPServerConf{URL: h.Url(), Headers: map[string]string{"Authorization": "Bearer ${MCP_TEST_PAT}"}})
	callFake(t, s2, "echo", `{}`)
	if st := s2.Status(); st.State != mcpStateAuth || !strings.Contains(st.Error, "refused the token") {
		t.Errorf("wrong token: %+v", st)
	}
	t.Setenv("MCP_TEST_PAT", "good")
	s3 := newTestMCPServer(t, "gh3", config.MCPServerConf{URL: h.Url(), Headers: map[string]string{"Authorization": "Bearer ${MCP_TEST_PAT}"}})
	if r := callFake(t, s3, "echo", `{"text":"in"}`); r.Text != "echo: in" {
		t.Errorf("good token: %+v", r)
	}
	if h.MetaHits != 0 {
		t.Errorf("the resource_metadata URL was fetched %d times", h.MetaHits)
	}
}

func TestMCPHTTPRefusesTheOldSSETransport(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "old-sse")
	s := newTestMCPServer(t, "old", config.MCPServerConf{URL: h.Url()})
	if r := callFake(t, s, "echo", `{}`); !strings.Contains(r.Err, "old HTTP+SSE transport") {
		t.Errorf("old SSE server: %+v", r)
	}
}

func TestMCPHTTPCancelClosesTheStream(t *testing.T) {
	shortMCPTimings(t)
	for _, mode := range []string{"modern", "legacy"} {
		h := mcpfake.NewFakeMCPHTTP(t, mode)
		conf := config.MCPServerConf{URL: h.Url(), Timeout: config.Duration{Duration: 300 * time.Millisecond}}
		s := newTestMCPServer(t, "h", conf)
		mustSession(t, s)
		if r := callFake(t, s, "slow", `{"ms":20000}`); !strings.Contains(r.Err, "didn't answer within") {
			t.Errorf("%s: %+v", mode, r)
		}
		fakes.WaitFor(t, 3*time.Second, mode+": the server noticing", func() bool { return h.Logged("slow call was cancelled") })
		if mode == "legacy" {
			fakes.WaitFor(t, 3*time.Second, "notifications/cancelled", func() bool { return slices.Contains(h.Methods(), "notifications/cancelled") })
		} else if slices.Contains(h.Methods(), "notifications/cancelled") {
			t.Error("a modern server got notifications/cancelled; closing the stream is the signal")
		}
	}
}

func TestMCPHTTPReadsOnlyItsOwnAnswer(t *testing.T) {
	c := &mcpHTTPConn{log: func(string) {}}
	stream := "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":6,\"result\":{\"x\":1}}\n\n" +
		": keep-alive\n\nevent: other\ndata: {\"jsonrpc\":\"2.0\",\"id\":7,\"result\":{\"x\":2}}\n\n" +
		"data: {\"jsonrpc\":\"2.0\",\r\ndata: \"id\":7,\"result\":{\"x\":3}}"
	res, err := c.readSSE(strings.NewReader(stream), 7, nil)
	if err != nil || string(res) != `{"x":3}` {
		t.Errorf("readSSE: %s %v", res, err)
	}
	if _, err := c.readSSE(strings.NewReader("data: {}\n\n"), 7, nil); err != errMCPStreamEnded {
		t.Errorf("a stream without the answer: %v", err)
	}
	res, err = readJSONReply(strings.NewReader(`[{"jsonrpc":"2.0","id":1,"result":{}},{"jsonrpc":"2.0","id":2,"error":{"code":-32602,"message":"bad"}}]`), 2)
	var re *rpc.RpcError
	if res != nil || !errors.As(err, &re) || re.Code != -32602 {
		t.Errorf("batch: %s %v", res, err)
	}
}

func TestMCPHTTPUnreachable(t *testing.T) {
	shortMCPTimings(t)
	port := fakes.FreePort(t)
	s := newTestMCPServer(t, "down", config.MCPServerConf{URL: "http://127.0.0.1:" + strconv.Itoa(port) + "/mcp"})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.session(ctx); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("unreachable: %v", err)
	}
	if st := s.Status(); st.State != mcpStateError {
		t.Errorf("state %s", st.State)
	}
}
