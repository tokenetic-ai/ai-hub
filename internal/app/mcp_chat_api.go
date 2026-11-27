package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/mcp"
)

// attachMCPTools offers the MCP servers' tools to the chat.
func (ws *WebServer) attachMCPTools(chats *chat.ChatService) {
	if chats == nil || ws.mcp == nil {
		return
	}
	ws.mcp.Events = ws.Mgr.Events
	ws.mcp.Pins = mcp.NewMCPPins(chats.Store.Db, ws.Mgr.Events)
	chats.Tools.Add(mcp.McpToolSource{M: ws.mcp, Cfg: ws.Cfg})
}

// handleMCPAccept is POST /api/mcp/{server}/tools/{tool}/accept {"hash"}:
// an admin accepts a tool's changed definition (the one shown, by hash).
func (ws *WebServer) handleMCPAccept(w http.ResponseWriter, r *http.Request, s *mcp.McpServer) {
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/api/mcp/"), "/")
	if len(parts) != 4 || parts[1] != "tools" || parts[3] != "accept" {
		http.NotFound(w, r)
		return
	}
	tool, err := url.PathUnescape(parts[2])
	if err != nil || tool == "" {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var body struct {
		Hash string `json:"hash"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body.Hash == "" {
		http.Error(w, `send {"hash": …}: the changed definition's hash, as Settings shows it`, http.StatusBadRequest)
		return
	}
	switch err := ws.mcp.Pins.Accept(s.Id, tool, body.Hash); err {
	case nil:
		s.Note("an admin accepted the new definition of %s", tool)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "accepted"})
	case mcp.ErrPinNotFound:
		http.Error(w, err.Error(), http.StatusNotFound)
	default:
		http.Error(w, err.Error(), http.StatusConflict)
	}
}

// handleChatTools is GET /api/tools: the composer's tool switches for this
// user, with the tools of every server they may use listed now (servers that
// aren't running are started).
func (ws *WebServer) handleChatTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	u := auth.UserOf(r)
	if ws.mcp != nil && ws.Chats != nil {
		tc := ws.Chats.ToolCtx("", u, nil, chat.ChatParams{})
		var ids []string
		for _, s := range ws.mcp.Servers {
			if s.Usable(tc) {
				ids = append(ids, s.Id)
			}
		}
		if len(ids) > 0 {
			ctx, cancel := context.WithTimeout(r.Context(), mcp.McpListForMenu)
			ws.mcp.Tools(ctx, ids...)
			cancel()
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"toggles": ws.Chats.ToolToggles(u)})
}
