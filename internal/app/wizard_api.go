package app

import (
	"encoding/json"
	"log"
	"net/http"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// The setup steps after the first account (the wizard): the first admin
// account marks them pending; finishing or skipping them marks them done;
// Settings → About can run them again. Only AI Hubs set up after this
// feature see them: an older chats.db has no mark.

const wizardKey = "wizard"

// wizardPending: the admin still has the setup steps to see.
func (ws *WebServer) wizardPending() bool {
	if ws.Chats == nil || ws.Chats.Store == nil {
		return false
	}
	v, ok, err := ws.Chats.Store.HubState(wizardKey)
	return err == nil && ok && v == "pending"
}

func (ws *WebServer) setWizard(v string) {
	if ws.Chats == nil || ws.Chats.Store == nil {
		return
	}
	if err := ws.Chats.Store.SetHubState(wizardKey, v); err != nil {
		log.Printf("setup steps: %v", err)
	}
}

// handleWizard is POST /api/setup/wizard {"done": true} (finished or
// skipped) or {"done": false} (run them again).
func (ws *WebServer) handleWizard(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !auth.IsAdmin(r) {
		http.Error(w, "only an admin can do this", http.StatusForbidden)
		return
	}
	var req struct {
		Done bool `json:"done"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if req.Done {
		ws.setWizard("done")
	} else {
		ws.setWizard("pending")
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]bool{"wizard": ws.wizardPending()})
}
