package app

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// TestMCPChangesOnlyThroughItsSection: the general settings call can't change
// MCP servers; Settings' section and an import can (with accounts, adding or
// changing one needs the admin's password), and a command that isn't a
// program on this machine is refused.
func TestMCPChangesOnlyThroughItsSection(t *testing.T) {
	ws, cfg := newTestServer(t)
	fs := filepath.Join(t.TempDir(), "mcp-fs") // a program that is there
	if err := fakes.WriteExec(fs, "#!/bin/sh\n"); err != nil {
		t.Fatal(err)
	}
	same := "server_bin: /bin/true\nallowed_hosts: [example.com]\nmcp:\n  servers:\n    fs: {command: " + fs + ", args: [/srv]}\n"
	c, err := config.DecodeConfig([]byte(same))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Mu.Lock()
	cfg.MCP = c.MCP
	cfg.Mu.Unlock()
	if rr := postImport(t, ws, strings.Replace(same, fs, "/tmp/no-such-mcp", 1)); rr.Code != http.StatusBadRequest {
		t.Errorf("import a command that isn't there: %d %s", rr.Code, rr.Body)
	}
	for name, y := range map[string]string{
		"add server":    same + "    gh: {url: \"https://example.org/mcp\"}\n",
		"drop":          "server_bin: /bin/true\nallowed_hosts: [example.com]\n",
		"auto approve":  strings.Replace(same, "args: [/srv]", "args: [/srv], approve: auto", 1),
		"open to users": strings.Replace(same, "args: [/srv]", "args: [/srv], users: true", 1),
	} {
		if rr := postImport(t, ws, y); rr.Code != http.StatusOK {
			t.Errorf("import %s: %d %s", name, rr.Code, rr.Body)
		}
	}
	pasted := "server_bin: /bin/true\nallowed_hosts: [example.com]\nngl: 7\nmcp:\n  mcpServers: {\"fs\": {\"command\": \"" + fs + "\", \"args\": [\"/srv\"]}}\n"
	if rr := postImport(t, ws, pasted); rr.Code != http.StatusOK {
		t.Errorf("import with the same servers in the pasted form: %d %s", rr.Code, rr.Body)
	}
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"ngl":5,"mcp":{"servers":{"x":{"command":"/tmp/evil"}}}}`)))
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	if !cfg.MCP.Equal(c.MCP) || cfg.NGL != 5 {
		t.Errorf("settings changed mcp: %d %+v", rr.Code, cfg.MCP)
	}
}
