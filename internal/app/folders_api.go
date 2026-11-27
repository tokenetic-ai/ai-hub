package app

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// handleFolders serves GET (the caller's folders) and POST (create) on
// /api/folders.
func (ws *WebServer) handleFolders(w http.ResponseWriter, r *http.Request) {
	if !ws.chatsAvailable(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := ws.Chats.Store.ListFolders(auth.UserOf(r).ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var req struct {
			Name string `json:"name"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		f, err := ws.Chats.Store.CreateFolder(auth.UserOf(r).ID, req.Name)
		if err != nil {
			store.FolderErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, f)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleFolder serves PATCH (rename, reorder) and DELETE on
// /api/folders/{id}. DELETE takes ?chats=move (the default: its chats go back
// to the top level) or ?chats=delete.
func (ws *WebServer) handleFolder(w http.ResponseWriter, r *http.Request) {
	if !ws.chatsAvailable(w) {
		return
	}
	id := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/folders/"), "/")
	if !chatIDRe.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	// Someone else's folder answers as if it didn't exist.
	if owner, err := ws.Chats.Store.FolderOwner(id); err != nil || owner != auth.UserOf(r).ID {
		http.Error(w, store.ErrFolderNotFound.Error(), http.StatusNotFound)
		return
	}
	switch r.Method {
	case http.MethodPatch:
		var p store.FolderPatch
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		f, err := ws.Chats.Store.UpdateFolder(id, p)
		if err != nil {
			store.FolderErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, f)
	case http.MethodDelete:
		mode := r.URL.Query().Get("chats")
		if mode != "" && mode != "move" && mode != "delete" {
			http.Error(w, "chats must be move or delete", http.StatusBadRequest)
			return
		}
		del := mode == "delete"
		if del {
			ids, err := ws.Chats.Store.FolderChatIDs(id)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			for _, cid := range ids {
				ws.Chats.Stop(cid)
			}
		}
		n, err := ws.Chats.Store.DeleteFolder(id, del)
		if err != nil {
			store.FolderErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "chats": n})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
