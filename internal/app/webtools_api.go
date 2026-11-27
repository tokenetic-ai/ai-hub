package app

// The chat's built-in web tools (web_tools in config.yaml): the web_search
// tool on top of the metasearch in websearch.go, its composer switch, and
// the admin status at GET /api/webtools. web_tools decides where users'
// queries go, so a SearXNG on another machine or private addresses for
// fetch_url ask for the admin's password (Settings' web_tools section).

import (
	"net/http"

	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
)

// attachWebTools gives the chat service the web tools and the rounds limit.
func (ws *WebServer) attachWebTools(chats *chat.ChatService) {
	if chats == nil {
		return
	}
	ws.Cfg.Mu.RLock()
	chats.MaxRounds = ws.Cfg.WebTools.MaxRounds
	ws.Cfg.Mu.RUnlock()
	if ws.webTools != nil {
		chats.Tools.Add(webtools.WebToolSource{WT: ws.webTools})
	}
	if ws.webFetch != nil {
		chats.Tools.Add(webtools.WebFetchSource{F: ws.webFetch})
	}
}

// handleWebTools is GET /api/webtools (admins only: it isn't in userMay).
func (ws *WebServer) handleWebTools(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	ws.Cfg.Mu.RLock()
	rounds := ws.Cfg.WebTools.MaxRounds
	ws.Cfg.Mu.RUnlock()
	if rounds <= 0 {
		rounds = config.DefaultToolRounds
	}
	out := webtools.WebToolsStatus{MaxRounds: min(rounds, config.MaxToolRounds)}
	if ws.webTools != nil {
		out.Search = ws.webTools.Status()
	}
	if ws.webFetch != nil {
		out.Fetch = ws.webFetch.Status()
	}
	out.Crawler = ws.crawl.CrawlStatus()
	httpx.WriteJSON(w, http.StatusOK, out)
}
