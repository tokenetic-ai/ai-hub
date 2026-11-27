package app

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/cloud"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// cloudStatus is the cloud's line in /api/status: whether to draw the
// button, and whether this account may pick cloud models.
type cloudStatus struct {
	Connected bool `json:"connected"`
	Mine      bool `json:"mine"`
}

func cloudWho(r *http.Request) cloud.Who {
	u := auth.UserOf(r)
	return cloud.Who{ID: u.ID, Admin: u.Role == auth.AccountAdmin}
}

func (ws *WebServer) cloudStatus(r *http.Request) *cloudStatus {
	if ws.cloud == nil {
		return nil
	}
	return &cloudStatus{Connected: ws.cloud.Connected(), Mine: ws.cloud.Mine(cloudWho(r))}
}

// cloudTarget resolves a chat's cloud model ("cloud:<id>") for the request's
// account: 409 when the cloud is off or not connected, 404 for a model the
// account may not use or that isn't there, 429 when a budget is used up.
func (ws *WebServer) cloudTarget(w http.ResponseWriter, r *http.Request, name string) (*supervisor.Instance, bool) {
	inst, err := ws.cloud.Target(r.Context(), cloudWho(r), strings.TrimPrefix(name, cloud.Prefix))
	var be *cloud.BudgetError
	switch {
	case err == nil:
		return inst, true
	case errors.As(err, &be):
		http.Error(w, be.Msg, http.StatusTooManyRequests)
	case errors.Is(err, cloud.ErrNoAccess):
		http.Error(w, "the cloud model "+strings.TrimPrefix(name, cloud.Prefix)+" isn't available to you; pick another model", http.StatusNotFound)
	default:
		http.Error(w, err.Error(), http.StatusConflict)
	}
	return nil, false
}

// handleCloud: GET /api/cloud (everyone signed in: what they may see), and
// the admin's settings under /api/cloud/….
func (ws *WebServer) handleCloud(w http.ResponseWriter, r *http.Request) {
	if ws.cloud == nil {
		if r.Method == http.MethodGet && r.URL.Path == "/api/cloud" {
			httpx.WriteJSON(w, http.StatusOK, cloud.View{Models: []cloud.Model{}})
			return
		}
		http.Error(w, cloud.ErrOff.Error(), http.StatusNotFound)
		return
	}
	rest := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/api/cloud"), "/")
	if rest == "" {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		ws.writeCloud(w, r)
		return
	}
	if !auth.IsAdmin(r) {
		http.Error(w, "admins only", http.StatusForbidden)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	bad := func(err error) { http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest) }
	switch {
	case rest == "key" && r.Method == http.MethodPut:
		var req struct {
			Key string `json:"key"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			bad(err)
			return
		}
		if err := ws.cloud.Connect(r.Context(), req.Key, auth.UserOf(r).Name); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	case rest == "key" && r.Method == http.MethodDelete:
		if err := ws.cloud.Disconnect(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
	case rest == "refresh" && r.Method == http.MethodPost:
		if err := ws.cloud.Refresh(r.Context()); err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
	case rest == "models" && r.Method == http.MethodPut:
		var set map[string]bool
		if err := json.NewDecoder(r.Body).Decode(&set); err != nil {
			bad(err)
			return
		}
		if err := ws.cloud.SetModels(set); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	case rest == "budget" && r.Method == http.MethodPut:
		var req struct {
			Tokens     int64  `json:"limit_tokens"`
			Period     string `json:"limit_period"`
			UserTokens int64  `json:"user_tokens"`
			UserPeriod string `json:"user_period"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			bad(err)
			return
		}
		if err := ws.cloud.SetBudget(req.Tokens, req.Period, req.UserTokens, req.UserPeriod); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	case strings.HasPrefix(rest, "access/") && r.Method == http.MethodPut:
		id := strings.TrimPrefix(rest, "access/")
		if !chatIDRe.MatchString(id) || ws.users == nil {
			http.NotFound(w, r)
			return
		}
		u, err := ws.users.Get(id)
		if err != nil {
			http.Error(w, err.Error(), auth.UserErrStatus(err))
			return
		}
		var req struct {
			Enabled bool   `json:"enabled"`
			Tokens  *int64 `json:"limit_tokens"`
			Period  string `json:"limit_period"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			bad(err)
			return
		}
		if err := ws.cloud.SetAccess(u.ID, u.Name, req.Enabled, req.Tokens, req.Period); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
	case rest == "usage" && r.Method == http.MethodGet:
		rows, err := ws.cloud.Usage(r.URL.Query().Get("period"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"usage": rows})
		return
	default:
		http.NotFound(w, r)
		return
	}
	ws.writeCloud(w, r)
}

func (ws *WebServer) writeCloud(w http.ResponseWriter, r *http.Request) {
	v, err := ws.cloud.View(r.Context(), cloudWho(r))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}
