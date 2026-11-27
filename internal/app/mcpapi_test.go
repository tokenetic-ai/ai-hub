package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/mcp"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/mcpfake"
)

func getMCP(t *testing.T, ws *WebServer) (int, []mcp.McpServerStatus, string) {
	t.Helper()
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/mcp", nil))
	var out struct {
		Servers []mcp.McpServerStatus `json:"servers"`
	}
	_ = json.Unmarshal(rr.Body.Bytes(), &out)
	return rr.Code, out.Servers, rr.Body.String()
}

func TestMCPStatusAPI(t *testing.T) {
	shortMCPTimings(t)
	t.Setenv("MCP_TEST_SECRET", "hunter2")
	t.Setenv("MCP_TEST_PAT", "good")
	h := mcpfake.NewFakeMCPHTTP(t, "modern,auth")
	stdio := fakeStdioConf("legacy,stderr=3")
	stdio.Env["TOKEN"] = "${MCP_TEST_SECRET}"
	stdio.Args = []string{"--flag", "two words"}
	ws, _ := newTestServer(t)
	ws.mcp = mcp.NewMCPManager(config.MCPConf{Servers: map[string]config.MCPServerConf{
		"fs": stdio,
		"gh": {URL: h.Url() + "?key=${MCP_TEST_SECRET}", Headers: map[string]string{"authorization": "Bearer ${MCP_TEST_PAT}"}, Approve: config.McpApproveReadonly, Users: true},
	}})
	t.Cleanup(ws.mcp.Close)

	code, servers, _ := getMCP(t, ws)
	if code != http.StatusOK || len(servers) != 2 || servers[0].ID != "fs" || servers[0].State != mcp.McpStateStopped {
		t.Fatalf("before any use: %d %+v", code, servers)
	}
	for _, id := range []string{"fs", "gh"} {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/mcp/"+id+"/restart", nil))
		if rr.Code != http.StatusAccepted {
			t.Fatalf("restart %s: %d %s", id, rr.Code, rr.Body)
		}
	}
	var body string
	fakes.WaitFor(t, 10*time.Second, "both ready with their tools", func() bool {
		_, servers, body = getMCP(t, ws)
		return len(servers) == 2 && servers[0].State == mcp.McpStateReady && servers[1].State == mcp.McpStateReady && len(servers[0].Tools) > 0 && len(servers[1].Tools) > 0
	})
	fs, gh := servers[0], servers[1]
	if fs.Transport != config.McpStdio || !strings.HasSuffix(fs.Command, " --flag 'two words'") || fs.Era != mcp.McpEraLegacy || fs.Version != "2025-06-18" || fs.PID == 0 ||
		fs.ServerName != "fake-legacy" || fs.Approve != config.McpApproveAsk || fs.Users || fs.TimeoutSec != 60 || len(fs.Log) == 0 {
		t.Errorf("fs: %+v", fs)
	}
	if strings.Join(fs.Env, ",") != "AI_HUB_FAKE_MCP,GORACE,TOKEN" {
		t.Errorf("env names %v", fs.Env)
	}
	if gh.Transport != config.McpHTTP || gh.URL != h.Url()+"?…" || gh.Era != mcp.McpEraModern || strings.Join(gh.Headers, ",") != "Authorization" || gh.Approve != config.McpApproveReadonly || !gh.Users {
		t.Errorf("gh: %+v", gh)
	}
	if gh.Tools[0].ModelName != "gh_echo" || gh.Tools[0].Annotations == nil || !gh.Tools[0].Annotations.ReadOnly() {
		t.Errorf("gh tools: %+v", gh.Tools[0])
	}
	if strings.Contains(body, "hunter2") || strings.Contains(body, "Bearer good") {
		t.Error("/api/mcp shows a secret")
	}

	pid := fs.PID
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/mcp/fs/restart", nil))
	fakes.WaitFor(t, 10*time.Second, "a new process", func() bool {
		_, servers, _ = getMCP(t, ws)
		return servers[0].State == mcp.McpStateReady && servers[0].PID != pid
	})
	if pidAlive(pid) {
		t.Errorf("the old process %d is still running", pid)
	}

	for _, tc := range []struct {
		method, path string
		code         int
	}{
		{http.MethodPost, "/api/mcp/nope/restart", http.StatusNotFound},
		{http.MethodPost, "/api/mcp/fs/stop", http.StatusNotFound},
		{http.MethodGet, "/api/mcp/fs/restart", http.StatusMethodNotAllowed},
		{http.MethodPost, "/api/mcp", http.StatusMethodNotAllowed},
	} {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(tc.method, tc.path, nil))
		if rr.Code != tc.code {
			t.Errorf("%s %s: %d, want %d", tc.method, tc.path, rr.Code, tc.code)
		}
	}
}

func TestMCPStatusWithoutServers(t *testing.T) {
	ws, _ := newTestServer(t)
	if code, servers, body := getMCP(t, ws); code != http.StatusOK || servers == nil || len(servers) != 0 {
		t.Errorf("%d %s", code, body)
	}
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/mcp/x/restart", nil))
	if rr.Code != http.StatusNotFound {
		t.Errorf("restart without servers: %d", rr.Code)
	}
}

func TestMCPStatusIsForAdminsOnly(t *testing.T) {
	rig := newUsersRig(t)
	rig.ws.mcp = mcp.NewMCPManager(config.MCPConf{Servers: map[string]config.MCPServerConf{"fs": {Command: "/usr/bin/mcp-fs"}}})
	admin, bob, _ := withAdminAndUser(t, rig)
	if code, out := bob.do("GET", "/api/mcp", nil); code != http.StatusForbidden || strings.Contains(string(out), "mcp-fs") {
		t.Errorf("user GET: %d %s", code, out)
	}
	if code, _ := bob.do("POST", "/api/mcp/fs/restart", nil); code != http.StatusForbidden {
		t.Errorf("user restart: %d", code)
	}
	if code, out := admin.do("GET", "/api/mcp", nil); code != http.StatusOK || !strings.Contains(string(out), "/usr/bin/mcp-fs") {
		t.Errorf("admin GET: %d %s", code, out)
	}
	anon := rig.browser(t)
	if code, _ := anon.do("GET", "/api/mcp", nil); code != http.StatusUnauthorized {
		t.Errorf("signed out: %d", code)
	}
}
