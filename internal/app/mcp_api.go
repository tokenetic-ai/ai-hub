package app

import (
	"context"
	"net/http"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/mcp"
)

// handleMCP is GET /api/mcp: every configured server, for admins. Ready
// servers with an old tool list get it fetched in the background, so the
// next poll shows it.
func (ws *WebServer) handleMCP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !auth.IsAdmin(r) {
		http.Error(w, "only admins can see MCP servers", http.StatusForbidden)
		return
	}
	out := []mcp.McpServerStatus{}
	if ws.mcp != nil {
		for _, s := range ws.mcp.Servers {
			if s.ToolsStale() {
				go func() {
					ctx, cancel := context.WithTimeout(context.Background(), s.Conf.TimeoutOrDefault())
					defer cancel()
					_, _ = s.ListTools(ctx)
				}()
			}
			st := s.Status()
			ws.mcp.ChatStatus(s, &st)
			out = append(out, st)
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"servers": out})
}

// handleMCPAction is POST /api/mcp/{server}/restart: start a stopped server,
// or stop and start a running one (its era is probed again). Accepting a
// changed tool is POST /api/mcp/{server}/tools/{tool}/accept (mcpchat.go).
func (ws *WebServer) handleMCPAction(w http.ResponseWriter, r *http.Request) {
	if !auth.IsAdmin(r) {
		http.Error(w, "only admins can restart MCP servers", http.StatusForbidden)
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/mcp/"), "/")
	s := ws.mcp.Server(id)
	if s != nil && strings.HasPrefix(action, "tools/") {
		ws.handleMCPAccept(w, r, s)
		return
	}
	if s == nil || action != "restart" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	go s.Restart()
	httpx.WriteJSON(w, http.StatusAccepted, map[string]string{"status": "restarting"})
}
