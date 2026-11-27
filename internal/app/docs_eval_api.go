package app

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// handleProjectEval: GET is the project's last eval (or the one running),
// POST starts one with the questions file as the body, DELETE stops it.
// Admins only (not in docsUserMay), and only on their own projects.
func (ws *WebServer) handleProjectEval(w http.ResponseWriter, r *http.Request, id string) {
	if !auth.IsAdmin(r) {
		http.Error(w, "the search eval is for admins", http.StatusForbidden)
		return
	}
	switch r.Method {
	case http.MethodGet:
		j := ws.docs.Evals.Get(id)
		if j == nil {
			httpx.WriteJSON(w, http.StatusOK, docs.EvalStatus{State: "none"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, j.Status())
	case http.MethodPost:
		r.Body = http.MaxBytesReader(w, r.Body, docs.MaxEvalBody)
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(r.Body); err != nil {
			http.Error(w, fmt.Sprintf("the questions file is over %d MB", docs.MaxEvalBody>>20), http.StatusRequestEntityTooLarge)
			return
		}
		f, err := docs.ParseEvalFile(buf.Bytes())
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p, err := ws.Chats.Store.GetProject(id)
		if err != nil {
			docsErr(w, err)
			return
		}
		j, err := ws.docs.StartEval(p, f)
		switch {
		case errors.Is(err, docs.ErrEvalBusy):
			http.Error(w, err.Error(), http.StatusConflict)
			return
		case err != nil:
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		httpx.WriteJSON(w, http.StatusAccepted, j.Status())
	case http.MethodDelete:
		if j := ws.docs.Evals.Get(id); j != nil {
			j.Cancel()
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}
