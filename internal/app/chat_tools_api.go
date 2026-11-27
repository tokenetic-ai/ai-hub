package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// handleToolDecision answers a tool call that asks first:
// POST /api/chats/{id}/tools/{call_id} {"decision": "once" | "chat_tool" |
// "chat_source" | "deny", "reason"}. The chat's owner was already checked.
func (ws *WebServer) handleToolDecision(w http.ResponseWriter, r *http.Request, chatID, callID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var d chat.ToolDecision
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&d); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	switch d.Decision {
	case chat.DecideOnce, chat.DecideChatTool, chat.DecideChatSource, chat.DecideDeny:
	default:
		http.Error(w, `decision must be "once", "chat_tool", "chat_source" or "deny"`, http.StatusBadRequest)
		return
	}
	d.Reason = strings.TrimSpace(d.Reason)
	if !utf8.ValidString(d.Reason) || utf8.RuneCountInString(d.Reason) > 500 {
		http.Error(w, "reason must be UTF-8 text of at most 500 characters", http.StatusBadRequest)
		return
	}
	if d.Decision != chat.DecideDeny {
		d.Reason = ""
	}
	tool, ok := ws.Chats.Decide(chatID, callID, d)
	if !ok {
		http.Error(w, "this call isn't waiting for an answer anymore: it was answered, timed out, or the reply ended", http.StatusConflict)
		return
	}
	out := map[string]any{"status": "ok"}
	if g, ok := d.Grant(tool); ok {
		params, err := ws.Chats.Store.AddToolGrant(chatID, g)
		if err != nil {
			http.Error(w, "allowed for this call, but saving it for the chat failed: "+err.Error(), http.StatusInternalServerError)
			return
		}
		out["params"] = params
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}
