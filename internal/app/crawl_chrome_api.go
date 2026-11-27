package app

// POST /api/crawler/chrome (admins only, with the password): download
// Google's Chrome for Testing for the crawler's browser and point
// crawler.browser.chrome_path at it. For machines without Chrome; it never
// happens by itself.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
)

// chromeDownload fetches the browser (tests replace it).
var chromeDownload = func(ctx context.Context) (string, string, error) {
	return webtools.DownloadChrome(ctx, webtools.ChromeDownloadDir())
}

func (ws *WebServer) handleCrawlerChrome(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req passwordField
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if !ws.confirmChange(w, r, "it downloads Google's Chrome for Testing and lets AI Hub run it", req.Password) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()
	bin, version, err := chromeDownload(ctx)
	if err != nil {
		status := http.StatusBadGateway
		if errors.Is(err, webtools.ErrNoChromeBuild) {
			status = http.StatusConflict
		}
		http.Error(w, "the browser wasn't downloaded: "+err.Error(), status)
		return
	}
	cur, _ := ws.Cfg.Sections()["crawler"].(config.CrawlerConf)
	cur.Browser.ChromePath = bin
	raw, _ := json.Marshal(cur)
	if _, err := ws.Cfg.SetSection("crawler", raw, true); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"path": bin, "version": version})
}
