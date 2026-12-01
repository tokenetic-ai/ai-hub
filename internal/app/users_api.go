package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/funnel"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"rsc.io/qr"
)

// gate decides who a request is from and whether they may make it. Until the
// first account exists AI Hub is being set up: only the page and making that
// account (an admin) work, so nobody on the network is an admin by accident.
// After that the page and signing in are open, a user may only chat
// (userMay) and an admin may do everything. If the database couldn't be
// opened nobody can be checked, so only the page loads. Without an account
// store at all (only in tests) everyone is an admin.
func (ws *WebServer) gate(w http.ResponseWriter, r *http.Request) (*auth.User, bool) {
	p := r.URL.Path
	if ws.authErr != nil {
		if auth.AuthPublic(p) && !strings.HasPrefix(p, "/api/") {
			return auth.Anonymous, true
		}
		http.Error(w, "Signing in is unavailable: the chat database, which holds the accounts, couldn't be opened. The AI Hub log says why; fix it and restart AI Hub.", http.StatusServiceUnavailable)
		return nil, false
	}
	if ws.users == nil {
		return auth.OpenAdmin, true
	}
	if ws.setupPending() {
		if auth.AuthPublic(p) || (p == "/api/users" && r.Method == http.MethodPost) {
			return auth.Anonymous, true
		}
		http.Error(w, "AI Hub isn't set up yet: open it in a browser and create the admin account", http.StatusUnauthorized)
		return nil, false
	}
	// A connected app: its token, never the cookie, and only what a user may
	// do (chat), whatever the account's role.
	if bearer := auth.BearerToken(r); bearer != "" {
		u := ws.users.ClientSession(bearer)
		if u == nil {
			if auth.AuthPublic(p) {
				return auth.Anonymous, true
			}
			http.Error(w, "This app was disconnected from AI Hub (removed, or the account's password changed). Connect it again.", http.StatusUnauthorized)
			return nil, false
		}
		if !auth.AuthPublic(p) && !auth.UserMay(r.Method, p) && !ws.docsUserMay(p) {
			http.Error(w, "Apps connected to AI Hub can chat, not change its settings.", http.StatusForbidden)
			return nil, false
		}
		return u, true
	}
	token := auth.SessionToken(r)
	u, renewed := ws.users.Session(token)
	if u == nil {
		if auth.AuthPublic(p) {
			return auth.Anonymous, true
		}
		http.Error(w, "sign in first", http.StatusUnauthorized)
		return nil, false
	}
	if renewed {
		auth.SetSessionCookie(w, r, token)
	}
	if u.Role != auth.AccountAdmin && !auth.AuthPublic(p) && !auth.UserMay(r.Method, p) && !ws.docsUserMay(p) {
		http.Error(w, "only an admin can do this", http.StatusForbidden)
		return nil, false
	}
	return u, true
}

// setupPending is true while AI Hub has an account store but no account yet:
// the page then asks for the admin account and nothing else works.
func (ws *WebServer) setupPending() bool {
	return ws.users != nil && !ws.users.Enabled()
}

func (ws *WebServer) usersAvailable(w http.ResponseWriter) bool {
	if ws.users == nil {
		http.Error(w, "accounts are unavailable: they live in the chat database, which couldn't be opened (see the AI Hub log)", http.StatusServiceUnavailable)
		return false
	}
	return true
}

// handleAuthMe tells the page whether there are accounts, whether the admin
// account still has to be made (setup), and who is signed in.
func (ws *WebServer) handleAuthMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	resp := map[string]any{"accounts": ws.users.Enabled(), "setup": ws.setupPending(), "user": nil, "boot": ws.bootID}
	if u := auth.UserOf(r); u != auth.Anonymous {
		resp["user"] = u
		// The setup steps after the first account, for admins only.
		resp["wizard"] = auth.IsAdmin(r) && ws.wizardPending()
	}
	httpx.WriteJSON(w, http.StatusOK, resp)
}

func (ws *WebServer) handleAuthLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !ws.usersAvailable(w) {
		return
	}
	if !ws.users.Enabled() {
		http.Error(w, "AI Hub isn't set up yet: create the admin account first", http.StatusConflict)
		return
	}
	var req struct {
		Name     string `json:"name"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	ip := funnel.ClientIP(r)
	done, blocked := ws.users.Attempt(ip, time.Now())
	if blocked {
		http.Error(w, "Too many wrong passwords from this address. Try again in a few minutes.", http.StatusTooManyRequests)
		return
	}
	u, err := ws.users.Login(req.Name, req.Password)
	done(errors.Is(err, auth.ErrBadLogin))
	if errors.Is(err, auth.ErrBadLogin) {
		log.Printf("[auth] failed sign-in as %s from %s", auth.LogName(req.Name), ip)
		http.Error(w, "Wrong name or password.", http.StatusUnauthorized)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	token, err := ws.users.NewSession(u.ID)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	auth.SetSessionCookie(w, r, token)
	log.Printf("[auth] %s signed in from %s", auth.LogName(u.Name), ip)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"user": u})
}

func (ws *WebServer) handleAuthLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if b := auth.BearerToken(r); b != "" && ws.users != nil {
		// A connected app signing itself out: it is removed.
		ws.users.RemoveClientToken(b)
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
		return
	}
	if t := auth.SessionToken(r); t != "" && ws.users != nil {
		ws.users.EndSession(t)
	}
	auth.ClearSessionCookie(w, r)
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleAuthPassword changes the signed-in account's own password, which
// signs it out on every other device.
func (ws *WebServer) handleAuthPassword(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !ws.usersAvailable(w) {
		return
	}
	u := auth.UserOf(r)
	if u.ID == "" {
		http.Error(w, "there are no accounts yet", http.StatusConflict)
		return
	}
	var req struct {
		Current  string `json:"current"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	done, blocked := ws.users.Attempt(funnel.ClientIP(r), time.Now())
	if blocked {
		http.Error(w, "Too many wrong passwords from this address. Try again in a few minutes.", http.StatusTooManyRequests)
		return
	}
	ok := ws.users.Verify(u.ID, req.Current)
	done(!ok)
	if !ok {
		http.Error(w, "Your current password is wrong.", http.StatusForbidden)
		return
	}
	if _, err := ws.users.Update(u.ID, auth.UserPatch{Password: &req.Password}, auth.TokenID(auth.SessionToken(r))); err != nil {
		http.Error(w, err.Error(), auth.UserErrStatus(err))
		return
	}
	log.Printf("[auth] %s changed their password", auth.LogName(u.Name))
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// adminPassword is the signed-in admin's own password, sent with an account
// change that needs it ("password" is the account's new one there).
type adminPassword struct {
	AdminPassword string `json:"admin_password"`
}

// handleUsers lists accounts (GET) and adds one (POST). The first account is
// the admin made on the setup screen (the only call gate lets through then),
// and it signs this browser in as it. Any other admin can do everything, so
// making one needs the admin's password again: a stolen session can't make
// an admin of its own. A plain user needs none (the easy way to invite).
func (ws *WebServer) handleUsers(w http.ResponseWriter, r *http.Request) {
	if !ws.usersAvailable(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := ws.users.List()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var req struct {
			Name     string `json:"name"`
			Password string `json:"password"`
			Role     string `json:"role"`
			adminPassword
		}
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if req.Role == auth.AccountAdmin && ws.users.Enabled() {
			// Say what's wrong with the account before asking for anything.
			if _, err := auth.CleanUserName(req.Name); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if err := auth.CheckNewPassword(req.Password); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if !ws.confirmChange(w, r, "it makes a new admin", req.AdminPassword) {
				return
			}
		}
		// Nobody is signed in only on the setup page: that call makes the
		// first admin and nothing else, so setup pages sent at once can't
		// each make one.
		var u auth.User
		var first bool
		var err error
		if auth.UserOf(r).ID == "" {
			u, err = ws.users.CreateFirst(req.Name, req.Password, req.Role)
			first = err == nil
		} else {
			u, first, err = ws.users.Create(req.Name, req.Password, req.Role)
		}
		if err != nil {
			http.Error(w, err.Error(), auth.UserErrStatus(err))
			return
		}
		if first {
			_, _ = ws.users.Db.Exec(`UPDATE users SET last_login = ? WHERE id = ?`, store.NowMs(), u.ID)
			token, err := ws.users.NewSession(u.ID)
			if err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			auth.SetSessionCookie(w, r, token)
			ws.setWizard("pending")
			ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("first account %s added: everyone signs in from now on", u.Name))
			log.Printf("[auth] first account %s added; signing in is required from now on", auth.LogName(u.Name))
		} else {
			ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("account %s added (%s)", u.Name, u.Role))
		}
		httpx.WriteJSON(w, http.StatusCreated, u)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleUser changes (PATCH) or removes (DELETE) /api/users/{id}. An admin
// can't change their own role or remove themselves, so there is always an
// admin; their own password they change with the current one. Changing a
// role, setting someone else's password and removing an admin need the
// admin's password again, like making one.
func (ws *WebServer) handleUser(w http.ResponseWriter, r *http.Request) {
	if !ws.usersAvailable(w) {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/users/")
	if !chatIDRe.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	self := auth.UserOf(r).ID == id
	switch r.Method {
	case http.MethodPatch:
		var req struct {
			auth.UserPatch
			adminPassword
		}
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		p := req.UserPatch
		if self && p.Role != nil && *p.Role != auth.AccountAdmin {
			http.Error(w, "you can't take away your own admin role; another admin can", http.StatusConflict)
			return
		}
		if self && p.Password != nil {
			http.Error(w, "change your own password from your account menu, with your current one", http.StatusConflict)
			return
		}
		before, err := ws.users.Get(id)
		if err != nil {
			http.Error(w, err.Error(), auth.UserErrStatus(err))
			return
		}
		if p.Role != nil && *p.Role != auth.AccountAdmin && *p.Role != auth.AccountUser {
			http.Error(w, "role must be admin or user", http.StatusBadRequest)
			return
		}
		if p.Password != nil {
			if err := auth.CheckNewPassword(*p.Password); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
		}
		// A new role, or someone else's password to sign in with, could
		// give a stolen session an admin of its own.
		reason := ""
		switch {
		case p.Role != nil && *p.Role != before.Role:
			reason = "it changes who is an admin"
		case p.Password != nil:
			reason = "it sets a new password for " + before.Name
		}
		if !ws.confirmChange(w, r, reason, req.AdminPassword) {
			return
		}
		u, err := ws.users.Update(id, p, "")
		if err != nil {
			http.Error(w, err.Error(), auth.UserErrStatus(err))
			return
		}
		switch {
		case p.Password != nil:
			ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("password of %s reset", u.Name))
		case u.Role != before.Role:
			ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("%s is now %s", u.Name, map[string]string{auth.AccountAdmin: "an admin", auth.AccountUser: "a user"}[u.Role]))
		case u.Name != before.Name:
			ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("account %s renamed to %s", before.Name, u.Name))
		}
		httpx.WriteJSON(w, http.StatusOK, u)
	case http.MethodDelete:
		if self {
			http.Error(w, "you can't remove your own account; another admin can", http.StatusConflict)
			return
		}
		u, err := ws.users.Get(id)
		if err != nil {
			http.Error(w, err.Error(), auth.UserErrStatus(err))
			return
		}
		if u.Role == auth.AccountAdmin {
			var req adminPassword
			r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil && !errors.Is(err, io.EOF) {
				http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
				return
			}
			if !ws.confirmChange(w, r, "it removes an admin", req.AdminPassword) {
				return
			}
		}
		// Sign them out first, so nothing new starts while their replies stop.
		if err := ws.users.SignOutEverywhere(id); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if ws.Chats != nil {
			ids, _ := ws.Chats.Store.ChatIDsOf(id)
			for _, c := range ids {
				ws.Chats.Stop(c)
			}
		}
		if err := ws.users.Remove(id); err != nil {
			http.Error(w, err.Error(), auth.UserErrStatus(err))
			return
		}
		if ws.docs != nil {
			ws.docs.Sweep()
		}
		ws.Mgr.Events.Add(supervisor.EvConfig, "", fmt.Sprintf("account %s removed", u.Name))
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleQR draws text (the address to share) as a QR code, for Settings >
// Users: family members scan it with a phone camera to open AI Hub. Admins
// only (gate), and short text only.
func (ws *WebServer) handleQR(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	text := r.URL.Query().Get("text")
	if text == "" || len(text) > 512 {
		http.Error(w, "text must be 1 to 512 bytes", http.StatusBadRequest)
		return
	}
	code, err := qr.Encode(text, qr.M)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	code.Scale = 8
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write(code.PNG())
}
