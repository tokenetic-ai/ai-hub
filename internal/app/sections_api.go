package app

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/funnel"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// Settings' sections: the parts of config.yaml an admin used to edit on the
// server (add-ons, the network, MCP servers, the programs AI Hub runs), now
// edited in the page. They apply after a restart, which the page offers. A
// change that makes AI Hub run another program or lets more of the network
// in asks for the admin's password again. All of /api/config is admin-only
// (gate).

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// restartNeeded is true when a section or a secret changed since AI Hub
// started, so a restart has something to apply.
func (ws *WebServer) restartNeeded() bool {
	return ws.secretsChanged.Load() || ws.Cfg.SectionsSig() != ws.bootSections
}

func (ws *WebServer) secretNames() []string {
	if ws.secrets == nil {
		return []string{}
	}
	return ws.secrets.Names()
}

// handleSections is every section, the secrets' names (never their values),
// the programs found on this machine and the built-in models to pick from.
func (ws *WebServer) handleSections(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"sections":       ws.Cfg.Sections(),
		"secrets":        ws.secretNames(),
		"programs":       config.DetectPrograms(),
		"presets":        config.SectionPresets(),
		"restart_needed": ws.restartNeeded(),
		"can_restart":    ws.restart != nil,
	})
}

// confirmPassword checks the signed-in admin's password for a sensitive
// change, with the same limit on wrong guesses as signing in. Without
// accounts (only in tests) there is nothing to check.
func (ws *WebServer) confirmPassword(w http.ResponseWriter, r *http.Request, password string) bool {
	u := auth.UserOf(r)
	if ws.users == nil || u.ID == "" {
		return true
	}
	done, blocked := ws.users.Attempt(funnel.ClientIP(r), time.Now())
	if blocked {
		http.Error(w, "Too many wrong passwords from this address. Try again in a few minutes.", http.StatusTooManyRequests)
		return false
	}
	ok := ws.users.Verify(u.ID, password)
	done(!ok)
	if !ok {
		log.Printf("[auth] %s gave a wrong password to confirm a settings change", auth.LogName(u.Name))
		http.Error(w, "Wrong password.", http.StatusForbidden)
		return false
	}
	return true
}

// needPassword answers 428: the page asks for the admin's password and sends
// the change again with it.
func needPassword(w http.ResponseWriter, reason string) {
	http.Error(w, "Confirm with your password: "+reason+".", http.StatusPreconditionRequired)
}

// passwordField is the admin's password sent with a change that needs it.
type passwordField struct {
	Password string `json:"password"`
}

// confirmChange makes a sensitive change wait for the admin's password: 428
// with why when none was sent, a check when one was. reason "" is a change
// that needs none. False means it answered.
func (ws *WebServer) confirmChange(w http.ResponseWriter, r *http.Request, reason, password string) bool {
	if reason == "" || ws.users == nil {
		return true
	}
	if password == "" {
		needPassword(w, reason)
		return false
	}
	return ws.confirmPassword(w, r, password)
}

// confirmArgs lets an instance's extra_args go from old to n (nil: a new
// instance, or one on the global ones) only with the admin's password, like
// every other place that sets extra arguments. False means it answered.
func (ws *WebServer) confirmArgs(w http.ResponseWriter, r *http.Request, old, n *[]string, password string) bool {
	reason := ""
	if config.InstanceArgsChanged(old, n) {
		reason = "it changes the extra arguments AI Hub starts this model with"
	}
	return ws.confirmChange(w, r, reason, password)
}

// handleSection saves one section (PUT /api/config/sections/{name}):
// {"value": the section, "password": "..." for a sensitive change}.
func (ws *WebServer) handleSection(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name := strings.TrimPrefix(r.URL.Path, "/api/config/sections/")
	var req struct {
		Value    json.RawMessage `json:"value"`
		Password string          `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req.Value) == 0 {
		http.Error(w, "send {\"value\": the section}", http.StatusBadRequest)
		return
	}
	// Without an account store (only in tests) there is no password to ask.
	confirmed := ws.users == nil
	if req.Password != "" && !confirmed {
		if !ws.confirmPassword(w, r, req.Password) {
			return
		}
		confirmed = true
	}
	reason, err := ws.Cfg.SetSection(name, req.Value, confirmed)
	switch {
	case errors.Is(err, config.ErrUnknownSection):
		http.NotFound(w, r)
		return
	case errors.Is(err, config.ErrConfirmNeeded):
		needPassword(w, reason)
		return
	case err != nil:
		http.Error(w, err.Error(), configErrStatus(err, http.StatusBadRequest))
		return
	}
	who := auth.UserOf(r).Name
	msg := fmt.Sprintf("settings: %s changed (applies after a restart)", name)
	if who != "" {
		msg = fmt.Sprintf("settings: %s changed by %s (applies after a restart)", name, who)
	}
	ws.Mgr.Events.Add(supervisor.EvConfig, "", msg)
	log.Print(msg)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"restart_needed": ws.restartNeeded()})
}

// handleSecrets lists the secrets' names (GET) or sets one (PUT {"name",
// "value"}; an empty value removes it). Values are never sent back.
func (ws *WebServer) handleSecrets(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"secrets": ws.secretNames()})
	case http.MethodPut:
		if ws.secrets == nil {
			http.Error(w, "secrets are unavailable: AI Hub couldn't read secrets.json (see its log)", http.StatusServiceUnavailable)
			return
		}
		var req struct {
			Name  string `json:"name"`
			Value string `json:"value"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		req.Name = strings.TrimSpace(req.Name)
		if err := ws.secrets.Set(req.Name, req.Value); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		ws.secretsChanged.Store(true)
		verb := "set"
		if req.Value == "" {
			verb = "removed"
		}
		ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("settings: secret %s %s (applies after a restart)", req.Name, verb))
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"secrets": ws.secretNames(), "restart_needed": ws.restartNeeded()})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// restartDelay lets the answer to POST /api/restart reach the page before
// AI Hub stops serving.
var restartDelay = 300 * time.Millisecond

// handleRestart restarts AI Hub (POST /api/restart): it stops the models,
// stops serving and starts again with the same arguments, so changed
// sections apply. The page waits for the new AI Hub (its boot id in
// /api/auth/me changes) and reloads.
func (ws *WebServer) handleRestart(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ws.restart == nil {
		http.Error(w, "AI Hub can't restart itself here; restart it on the server", http.StatusNotImplemented)
		return
	}
	msg := "restart asked for"
	if who := auth.UserOf(r).Name; who != "" {
		msg += " by " + who
	}
	ws.Mgr.Events.Add(supervisor.EvManager, "", msg)
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{"status": "restarting", "boot": ws.bootID, "port": ws.Cfg.Sections()["network"].(config.NetworkSection).ManagerPort})
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
	go func() {
		time.Sleep(restartDelay)
		ws.restart()
	}()
}
