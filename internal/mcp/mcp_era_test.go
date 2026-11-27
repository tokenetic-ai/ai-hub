package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/mcpfake"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
)

func TestMCPEraNegotiationAgainstEveryFake(t *testing.T) {
	shortMCPTimings(t)
	httpLegacy, httpModern := mcpfake.NewFakeMCPHTTP(t, "legacy"), mcpfake.NewFakeMCPHTTP(t, "modern")
	for _, tc := range []struct {
		name         string
		conf         config.MCPServerConf
		era, version string
		slowerThan   time.Duration
		serverName   string
		instructions string
	}{
		{"stdio legacy", fakeStdioConf("legacy"), McpEraLegacy, "2025-06-18", 0, "fake-legacy", "Fake legacy server."},
		{"stdio modern", fakeStdioConf("modern"), McpEraModern, rpc.McpModernVersion, 0, "fake-modern", "Fake modern server."},
		{"stdio silent before initialize", fakeStdioConf("legacy,silent"), McpEraLegacy, "2025-06-18", McpProbeTimeout, "fake-legacy", "Fake legacy server."},
		{"http legacy", config.MCPServerConf{URL: httpLegacy.Url()}, McpEraLegacy, "2025-06-18", 0, "fake-legacy", "Fake legacy server."},
		{"http modern", config.MCPServerConf{URL: httpModern.Url()}, McpEraModern, rpc.McpModernVersion, 0, "fake-modern", "Fake modern server."},
	} {
		s := newTestMCPServer(t, "srv", tc.conf)
		start := time.Now()
		sess := mustSession(t, s)
		took := time.Since(start)
		if sess.era != tc.era || sess.version != tc.version || sess.serverName != tc.serverName || sess.instructions != tc.instructions {
			t.Errorf("%s: %+v", tc.name, sess)
		}
		if took < tc.slowerThan {
			t.Errorf("%s: took %s, less than the probe timeout", tc.name, took)
		}
		if r := callFake(t, s, "echo", `{"text":"ok"}`); r.Text != "echo: ok" {
			t.Errorf("%s: echo %+v", tc.name, r)
		}
	}
}

func TestMCPEraIsCachedAcrossRestarts(t *testing.T) {
	shortMCPTimings(t)
	s := newTestMCPServer(t, "fs", fakeStdioConf("legacy"))
	pid := mustSession(t, s).pid
	probes := func() int { return strings.Count(strings.Join(s.Logs.Lines(), "\n"), "got server/discover") }
	callFake(t, s, "crash", `{}`)
	fakes.WaitFor(t, 5*time.Second, "the restart", func() bool { st := s.Status(); return st.State == McpStateReady && st.PID != pid })
	if n := probes(); n != 1 {
		t.Errorf("the restarted legacy server was probed again (%d probes)", n)
	}
	s.Restart()
	fakes.WaitFor(t, 5*time.Second, "the restart by hand", func() bool { return s.Status().State == McpStateReady && probes() == 2 })
}

func TestMCPEraUpgradeToModernIsNoticed(t *testing.T) {
	shortMCPTimings(t)
	s := newTestMCPServer(t, "fs", fakeStdioConf("modern"))
	s.era = McpEraLegacy // as if it had been legacy before an upgrade
	sess := mustSession(t, s)
	if sess.era != McpEraModern || !logHas(s, "got initialize") || !logHas(s, "got server/discover") {
		t.Errorf("session %+v, log %v", sess, s.Logs.Lines())
	}
}

func TestMCPEraWithoutACommonVersion(t *testing.T) {
	shortMCPTimings(t)
	s := newTestMCPServer(t, "fs", fakeStdioConf("future"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := s.session(ctx)
	if err == nil || !strings.Contains(err.Error(), "no protocol version in common") || !strings.Contains(err.Error(), "2027-01-01") {
		t.Fatalf("future server: %v", err)
	}
	if logHas(s, "got initialize") {
		t.Error("a modern server's version error must not fall back to initialize")
	}
	if st := s.Status(); st.State != mcpStateError {
		t.Errorf("state %s", st.State)
	}
}

// scriptConn answers server/discover with a scripted result or error.
type scriptConn struct {
	res  string
	err  error
	wait bool
}

func (c *scriptConn) call(ctx context.Context, method string, _ any, _ http.Header) (json.RawMessage, error) {
	if c.wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return json.RawMessage(c.res), c.err
}

func (c *scriptConn) notify(string, any) error { return nil }

func (c *scriptConn) setProtocol(string, string) {}

func (c *scriptConn) gone() <-chan struct{} { return nil }

func (c *scriptConn) close() {}

func TestMCPProbeClassifiesAnswers(t *testing.T) {
	shortMCPTimings(t)
	data := func(v ...string) json.RawMessage { b, _ := json.Marshal(map[string]any{"supported": v}); return b }
	for name, tc := range map[string]struct {
		conn      *scriptConn
		transport string
		legacy    bool
		errHas    string
	}{
		"discover result":          {&scriptConn{res: `{"resultType":"complete","supportedVersions":["2026-07-28"],"capabilities":{}}`}, config.McpStdio, false, ""},
		"not a discover result":    {&scriptConn{res: `{}`}, config.McpStdio, true, ""},
		"only legacy versions":     {&scriptConn{res: `{"supportedVersions":["2025-11-25"]}`}, config.McpStdio, true, ""},
		"method not found":         {&scriptConn{err: &rpc.RpcError{Code: -32601, Message: "Method not found"}}, config.McpStdio, true, ""},
		"invalid params":           {&scriptConn{err: &rpc.RpcError{Code: -32602, Message: "bad"}}, config.McpStdio, true, ""},
		"implementation-defined":   {&scriptConn{err: &rpc.RpcError{Code: -32000, Message: "not initialized"}}, config.McpStdio, true, ""},
		"no answer":                {&scriptConn{wait: true}, config.McpStdio, true, ""},
		"unsupported, legacy too":  {&scriptConn{err: &rpc.RpcError{Code: rpc.McpUnsupportedVersion, Data: data("2027-01-01", "2025-11-25")}}, config.McpStdio, true, ""},
		"unsupported, future only": {&scriptConn{err: &rpc.RpcError{Code: rpc.McpUnsupportedVersion, Data: data("2027-01-01")}}, config.McpStdio, false, "no protocol version in common"},
		"missing capability":       {&scriptConn{err: &rpc.RpcError{Code: rpc.McpMissingCapability, Data: json.RawMessage(`{"requiredCapabilities":{"sampling":{}}}`)}}, config.McpStdio, false, "client capabilities"},
		"header mismatch":          {&scriptConn{err: &mcpStatusError{status: 400, rpc: &rpc.RpcError{Code: rpc.McpHeaderMismatch, Message: "bad header"}}}, config.McpHTTP, false, "headers"},
		"http 400 no body":         {&scriptConn{err: &mcpStatusError{status: 400}}, config.McpHTTP, true, ""},
		"http 400 legacy error":    {&scriptConn{err: &mcpStatusError{status: 400, rpc: &rpc.RpcError{Code: -32000, Message: "No valid session ID"}}}, config.McpHTTP, true, ""},
		"http 401":                 {&scriptConn{err: &mcpAuthError{msg: "needs an OAuth token"}}, config.McpHTTP, false, "OAuth"},
		"network":                  {&scriptConn{err: errors.New("connection refused")}, config.McpHTTP, false, "refused"},
	} {
		sess, legacy, err := probeModern(context.Background(), tc.conn, tc.transport)
		switch {
		case legacy != tc.legacy:
			t.Errorf("%s: legacy = %v", name, legacy)
		case tc.errHas != "" && (err == nil || !strings.Contains(err.Error(), tc.errHas)):
			t.Errorf("%s: err = %v, want %q", name, err, tc.errHas)
		case tc.errHas == "" && err != nil:
			t.Errorf("%s: err = %v", name, err)
		case !tc.legacy && tc.errHas == "" && (sess == nil || sess.era != McpEraModern):
			t.Errorf("%s: session %+v", name, sess)
		}
	}
}
