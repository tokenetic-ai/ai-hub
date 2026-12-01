package app

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/funnel"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// Connecting an app, such as the AI HUB browser extension, with a code:
//
//  1. The app asks for a code (POST /api/auth/device) and shows it, with a
//     link to this hub's /connect page.
//  2. The person opens that page, signs in if needed, sees which app is
//     asking and allows it (POST /api/auth/device/approve).
//  3. The app, asking every few seconds (POST /api/auth/device/token), gets
//     a token of its own for that account, once.
//
// The app never sees the password, codes last ten minutes, and the person
// can remove the app from the same page. Pending codes live in memory only:
// a restart forgets them, and the app asks for a new one.

const (
	pairTTL        = 10 * time.Minute
	pairInterval   = 2 // seconds between the app's polls
	pairPerAddress = 5
	pairMax        = 200
	// The code people type or check: no vowels (no words), no look-alikes.
	pairAlphabet = "BCDFGHJKLMNPQRSTVWXZ"
)

type pairState int

const (
	pairPending pairState = iota
	pairApproved
	pairDenied
)

type pairing struct {
	userCode   string // "BCDF-GHJK"
	deviceHash string // SHA-256 of the app's secret device code
	name       string // what the app calls itself: "Chrome on Mac"
	addr       string
	expires    time.Time
	state      pairState
	token      string // for the app, once approved; handed over once
	user       *auth.User
}

type pairStore struct {
	mu       sync.Mutex
	byCode   map[string]*pairing
	byDevice map[string]*pairing
}

func newPairStore() *pairStore {
	return &pairStore{byCode: map[string]*pairing{}, byDevice: map[string]*pairing{}}
}

// sweep drops expired codes. Call with mu held.
func (ps *pairStore) sweep(now time.Time) {
	for code, p := range ps.byCode {
		if now.After(p.expires) {
			delete(ps.byCode, code)
			delete(ps.byDevice, p.deviceHash)
		}
	}
}

func (ps *pairStore) drop(p *pairing) {
	delete(ps.byCode, p.userCode)
	delete(ps.byDevice, p.deviceHash)
}

func randomCode() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	out := make([]byte, 0, 9)
	for i, c := range b {
		if i == 4 {
			out = append(out, '-')
		}
		out = append(out, pairAlphabet[int(c)%len(pairAlphabet)])
	}
	return string(out)
}

// normalCode reads a code as people type it: any case, spaces or no dash.
func normalCode(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(s) {
		if strings.ContainsRune(pairAlphabet, r) {
			b.WriteRune(r)
		}
	}
	c := b.String()
	if len(c) != 8 {
		return ""
	}
	return c[:4] + "-" + c[4:]
}

// handleHello says what this hub is, before signing in: apps check it's an
// AI Hub, which version, and that it connects apps with a code.
func (ws *WebServer) handleHello(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"product":  "AI Hub",
		"edition":  "home",
		"version":  buildInfo.Version,
		"api":      1,
		"setup":    ws.setupPending(),
		"accounts": ws.users != nil && ws.users.Enabled(),
		"connect":  ws.users != nil,
	})
}

// handleDevice: POST asks for a code (an app, not signed in); GET shows the
// signed-in person which app a code belongs to.
func (ws *WebServer) handleDevice(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodPost:
		ws.deviceStart(w, r)
	case http.MethodGet:
		ws.deviceInfo(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (ws *WebServer) deviceStart(w http.ResponseWriter, r *http.Request) {
	if !ws.usersAvailable(w) {
		return
	}
	if !ws.users.Enabled() {
		http.Error(w, "AI Hub isn't set up yet: open it in a browser and create the admin account first", http.StatusConflict)
		return
	}
	var req struct {
		Name string `json:"name"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	device := base64.RawURLEncoding.EncodeToString(secret)
	addr := funnel.ClientIP(r)
	now := time.Now()
	ps := ws.pairs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.sweep(now)
	n := 0
	for _, p := range ps.byCode {
		if p.addr == addr {
			n++
		}
	}
	if n >= pairPerAddress || len(ps.byCode) >= pairMax {
		http.Error(w, "Too many apps are waiting to be connected from this address. Wait a few minutes.", http.StatusTooManyRequests)
		return
	}
	code := randomCode()
	for ps.byCode[code] != nil {
		code = randomCode()
	}
	p := &pairing{userCode: code, deviceHash: auth.TokenID(device), name: auth.CleanClientName(req.Name), addr: addr, expires: now.Add(pairTTL)}
	ps.byCode[code] = p
	ps.byDevice[p.deviceHash] = p
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"device_code":      device,
		"user_code":        code,
		"verification_url": scheme + "://" + r.Host + "/connect?code=" + code,
		"expires_in":       int(pairTTL / time.Second),
		"interval":         pairInterval,
	})
}

func (ws *WebServer) deviceInfo(w http.ResponseWriter, r *http.Request) {
	if auth.UserOf(r) == auth.Anonymous {
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return
	}
	code := normalCode(r.URL.Query().Get("code"))
	ps := ws.pairs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.sweep(time.Now())
	p := ps.byCode[code]
	if code == "" || p == nil || p.state != pairPending {
		http.Error(w, "This code isn't waiting to be approved: it may have expired. Ask the app for a new one.", http.StatusNotFound)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"name": p.name, "code": p.userCode, "expires_in": int(time.Until(p.expires) / time.Second)})
}

// handleDeviceApprove: the signed-in person allows (or refuses) an app.
// Only from the page itself: an app connected with a code can't connect
// others.
func (ws *WebServer) handleDeviceApprove(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	u := auth.UserOf(r)
	if u == auth.Anonymous || u.ID == "" || auth.BearerToken(r) != "" {
		http.Error(w, "Sign in on AI Hub's page to connect an app.", http.StatusForbidden)
		return
	}
	var req struct {
		Code  string `json:"code"`
		Allow bool   `json:"allow"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	code := normalCode(req.Code)
	ps := ws.pairs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.sweep(time.Now())
	p := ps.byCode[code]
	if code == "" || p == nil || p.state != pairPending {
		http.Error(w, "This code isn't waiting to be approved: it may have expired. Ask the app for a new one.", http.StatusNotFound)
		return
	}
	if !req.Allow {
		p.state = pairDenied
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "denied", "name": p.name})
		return
	}
	token, c, err := ws.users.NewClient(u.ID, p.name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	p.state, p.token = pairApproved, token
	p.user = &auth.User{ID: u.ID, Name: u.Name, Role: u.Role}
	log.Printf("[auth] %s connected the app %q", auth.LogName(u.Name), c.Name)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "approved", "name": p.name, "client": c})
}

// handleDeviceToken: the app asks whether its code was approved. The token
// is handed over once; after that, or a refusal, the code is gone.
func (ws *WebServer) handleDeviceToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		DeviceCode string `json:"device_code"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.DeviceCode == "" || len(req.DeviceCode) > 128 {
		http.Error(w, "device_code is missing", http.StatusBadRequest)
		return
	}
	ps := ws.pairs
	ps.mu.Lock()
	defer ps.mu.Unlock()
	ps.sweep(time.Now())
	p := ps.byDevice[auth.TokenID(req.DeviceCode)]
	switch {
	case p == nil:
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "expired"})
	case p.state == pairDenied:
		ps.drop(p)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "denied"})
	case p.state == pairApproved:
		ps.drop(p)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "token": p.token, "user": p.user})
	default:
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "pending", "interval": pairInterval})
	}
}

// handleClients lists the apps connected to the signed-in account.
func (ws *WebServer) handleClients(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !ws.usersAvailable(w) {
		return
	}
	u := auth.UserOf(r)
	if u.ID == "" {
		httpx.WriteJSON(w, http.StatusOK, []auth.Client{})
		return
	}
	list, err := ws.users.Clients(u.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, list)
}

// handleClient removes one of the signed-in account's apps.
func (ws *WebServer) handleClient(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !ws.usersAvailable(w) {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/auth/clients/")
	u := auth.UserOf(r)
	if err := ws.users.RemoveClient(u.ID, id); err != nil {
		if auth.IsClientNotFound(err) {
			http.Error(w, "That app isn't connected.", http.StatusNotFound)
			return
		}
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleConnectPage is the page where people approve an app's code (and see
// and remove their connected apps).
func (ws *WebServer) handleConnectPage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	page, err := staticFS.ReadFile("static/connect.html")
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Security-Policy", pageCSP(r.Host))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(strings.ReplaceAll(string(page), "{{V}}", assetVersion)))
}
