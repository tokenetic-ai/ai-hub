package app

import (
	"net/http"

	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// handleDocsIndex: GET is the search index's size and queue; POST
// /api/docs/index/rebuild empties it and indexes every source again. Both
// are for admins (neither is in userMay).
func (ws *WebServer) handleDocsIndex(w http.ResponseWriter, r *http.Request) {
	if !ws.docsAvailable(w) {
		return
	}
	if ws.docs.Rag == nil {
		http.Error(w, "the search index couldn't be opened; see the log", http.StatusServiceUnavailable)
		return
	}
	switch {
	case r.URL.Path == "/api/docs/index" && r.Method == http.MethodGet:
		st, err := ws.docs.Rag.Stats()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out := docs.DocsIndexStatus{RagStats: st, Models: ws.docModels.Status()}
		if out.Models == nil {
			out.Models = []docs.DocModelStatus{}
		}
		ws.docs.Rag.Progress.Lock()
		out.Indexing = ws.docs.Rag.Progress.Doc
		ws.docs.Rag.Progress.Unlock()
		if ws.docs.Vec != nil && st.Waiting+st.Renewing > 0 {
			out.EmbedWait = ws.docs.Vec.WaitingFor()
		}
		httpx.WriteJSON(w, http.StatusOK, out)
	case r.URL.Path == "/api/docs/index/rebuild" && r.Method == http.MethodPost:
		n, err := ws.docs.RebuildIndex()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ws.Mgr.Events.Add(supervisor.EvConfig, "", "Docs search index rebuilt")
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "queued": n})
	case r.URL.Path == "/api/docs/index" || r.URL.Path == "/api/docs/index/rebuild":
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	default:
		http.NotFound(w, r)
	}
}
