package app

import (
	"bytes"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// newUsersRig is a chat rig with accounts: the instance c replies "hi".
func newUsersRig(t *testing.T) *chatAPIRig {
	t.Helper()
	rig := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if body["stream"] != true {
			fakes.TitleReply(w, "A title")
			return
		}
		sse(w, delta("content", "hi"), finalChunk, "[DONE]")
	})
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	return rig
}

// browser is one browser: its own cookie jar.
type browser struct {
	t   *testing.T
	rig *chatAPIRig
	c   *http.Client
}

func (rig *chatAPIRig) browser(t *testing.T) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{t: t, rig: rig, c: &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

func (b *browser) do(method, path string, body any) (int, []byte) {
	b.t.Helper()
	resp, out := b.raw(method, path, body)
	return resp.StatusCode, out
}

func (b *browser) raw(method, path string, body any) (*http.Response, []byte) {
	b.t.Helper()
	var rd io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, b.rig.srv.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

func (b *browser) login(name, pw string) {
	b.t.Helper()
	if code, out := b.do("POST", "/api/auth/login", map[string]string{"name": name, "password": pw}); code != http.StatusOK {
		b.t.Fatalf("login %s: %d %s", name, code, out)
	}
}

func (b *browser) me() (accounts bool, u *auth.User) {
	b.t.Helper()
	code, out := b.do("GET", "/api/auth/me", nil)
	if code != http.StatusOK {
		b.t.Fatalf("me: %d %s", code, out)
	}
	var r struct {
		Accounts bool       `json:"accounts"`
		User     *auth.User `json:"user"`
	}
	json.Unmarshal(out, &r)
	return r.Accounts, r.User
}

func (b *browser) newChat() store.Chat {
	b.t.Helper()
	code, out := b.do("POST", "/api/chats", map[string]any{"instance": "c"})
	if code != http.StatusCreated {
		b.t.Fatalf("create chat: %d %s", code, out)
	}
	var c store.Chat
	json.Unmarshal(out, &c)
	return c
}

func (b *browser) chatIDs() []string {
	b.t.Helper()
	code, out := b.do("GET", "/api/chats", nil)
	if code != http.StatusOK {
		b.t.Fatalf("list chats: %d %s", code, out)
	}
	var list []store.Chat
	json.Unmarshal(out, &list)
	var ids []string
	for _, c := range list {
		ids = append(ids, c.ID)
	}
	return ids
}

func (b *browser) addUser(name, pw, role string) auth.User {
	b.t.Helper()
	code, out := b.do("POST", "/api/users", map[string]string{"name": name, "password": pw, "role": role})
	if code != http.StatusCreated {
		b.t.Fatalf("add %s: %d %s", name, code, out)
	}
	var u auth.User
	json.Unmarshal(out, &u)
	return u
}

// withAdminAndUser makes the first admin "root" (signed in on the returned
// admin browser) and a user "bob" (signed in on the other).
func withAdminAndUser(t *testing.T, rig *chatAPIRig) (admin, bob *browser, bobID string) {
	t.Helper()
	admin = rig.browser(t)
	admin.addUser("root", "root-password", auth.AccountAdmin)
	bobID = admin.addUser("bob", "bob-password", auth.AccountUser).ID
	bob = rig.browser(t)
	bob.login("bob", "bob-password")
	return admin, bob, bobID
}

func TestSetupUntilTheFirstAdmin(t *testing.T) {
	rig := newUsersRig(t)
	a, other := rig.browser(t), rig.browser(t)
	// A chat made with no account store, like one in a database from before
	// the setup screen existed: the first admin takes it.
	users := rig.ws.users
	rig.ws.users = nil
	early := a.newChat()
	rig.ws.users = users

	code, out := a.do("GET", "/api/auth/me", nil)
	var me struct {
		Accounts, Setup bool
		User            *auth.User
	}
	if json.Unmarshal(out, &me); code != http.StatusOK || me.Accounts || !me.Setup || me.User != nil {
		t.Fatalf("before setup the page asks for the admin account, and nobody is anyone: %d %s", code, out)
	}
	for _, p := range []string{"/api/config/instances", "/api/chats", "/api/status", "/api/settings", "/api/users"} {
		if code, _ := a.do("GET", p, nil); code != http.StatusUnauthorized {
			t.Errorf("GET %s before setup: %d", p, code)
		}
	}
	if code, _ := a.do("POST", "/api/instances/c/stop", nil); code != http.StatusUnauthorized {
		t.Errorf("stop before setup: %d", code)
	}
	if code, _ := a.do("PUT", "/api/settings", map[string]any{}); code != http.StatusUnauthorized {
		t.Errorf("change settings before setup: %d", code)
	}
	if code, out := a.do("POST", "/api/auth/login", map[string]string{"name": "root", "password": "root-password"}); code != http.StatusConflict {
		t.Errorf("sign in before setup: %d %s", code, out)
	}
	for _, p := range []string{"/", "/static/app.js"} {
		if code, _ := a.do("GET", p, nil); code != http.StatusOK {
			t.Errorf("GET %s before setup: %d", p, code)
		}
	}

	if code, out := a.do("POST", "/api/users", map[string]string{"name": "root", "password": "root-password", "role": auth.AccountUser}); code != http.StatusBadRequest || !strings.Contains(string(out), "first account must be an admin") {
		t.Fatalf("first account as a user: %d %s", code, out)
	}
	if code, out := a.do("POST", "/api/users", map[string]string{"name": "root", "password": "short", "role": auth.AccountAdmin}); code != http.StatusBadRequest {
		t.Fatalf("short password: %d %s", code, out)
	}
	resp, out := a.raw("POST", "/api/users", map[string]string{"name": "root", "password": "root-password", "role": auth.AccountAdmin})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("first admin: %d %s", resp.StatusCode, out)
	}
	var ck *http.Cookie
	for _, c := range resp.Cookies() {
		if c.Name == auth.SessionCookie {
			ck = c
		}
	}
	if ck == nil || !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode || ck.Path != "/" || ck.MaxAge <= 0 {
		t.Fatalf("session cookie: %+v", ck)
	}
	if strings.Contains(out2str(rig, "SELECT group_concat(id) FROM sessions"), ck.Value) {
		t.Error("the session table holds the token itself")
	}

	if acc, u := a.me(); !acc || u == nil || u.Name != "root" || u.Role != auth.AccountAdmin {
		t.Fatalf("the browser that made the first admin is signed in as it: %v %+v", acc, u)
	}
	if ids := a.chatIDs(); len(ids) != 1 || ids[0] != early.ID {
		t.Errorf("the first admin owns the chats made before: %v", ids)
	}

	if acc, u := other.me(); !acc || u != nil {
		t.Fatalf("another browser isn't signed in: %v %+v", acc, u)
	}
	for _, p := range []string{"/api/instances", "/api/chats", "/api/status", "/api/config/export", "/api/attachments/0123456789abcdef01"} {
		if code, _ := other.do("GET", p, nil); code != http.StatusUnauthorized {
			t.Errorf("GET %s without signing in: %d", p, code)
		}
	}
	if code, _ := other.do("POST", "/api/instances/c/stop", nil); code != http.StatusUnauthorized {
		t.Errorf("stop without signing in: %d", code)
	}
	for _, p := range []string{"/", "/static/app.js"} {
		if code, _ := other.do("GET", p, nil); code != http.StatusOK {
			t.Errorf("GET %s without signing in: %d", p, code)
		}
	}
	if code, out := other.do("GET", "/v1/models", nil); code != http.StatusOK {
		t.Errorf("/v1 keeps its own rules (API keys): %d %s", code, out)
	}
	if code, out := other.do("POST", "/api/users", map[string]string{"name": "eve", "password": "eve-password", "role": auth.AccountAdmin}); code != http.StatusUnauthorized {
		t.Errorf("adding an account without signing in: %d %s", code, out)
	}
}

func out2str(rig *chatAPIRig, q string) string {
	var s sql.NullString
	rig.ws.Chats.Store.Db.QueryRow(q).Scan(&s)
	return s.String
}

func TestAUserOnlyChats(t *testing.T) {
	rig := newUsersRig(t)
	_, bob, _ := withAdminAndUser(t, rig)
	if _, u := bob.me(); u == nil || u.Name != "bob" || u.Role != auth.AccountUser {
		t.Fatalf("bob: %+v", u)
	}
	for _, c := range []struct{ method, path string }{
		{"POST", "/api/instances/c/start"}, {"POST", "/api/instances/c/stop"}, {"POST", "/api/instances/c/restart"},
		{"GET", "/api/instances/c/logs"}, {"POST", "/api/instances/all/start"}, {"POST", "/api/instances/all/stop"},
		{"GET", "/api/dashboard"}, {"PUT", "/api/settings"}, {"GET", "/api/config/instances"}, {"POST", "/api/config/instances"},
		{"PUT", "/api/config/instances/c"}, {"DELETE", "/api/config/instances/c"}, {"GET", "/api/config/export"},
		{"POST", "/api/config/import"}, {"GET", "/api/models"}, {"DELETE", "/api/models"}, {"POST", "/api/models/download"},
		{"GET", "/api/models/quants"}, {"POST", "/api/models/download/stop"}, {"GET", "/api/users"}, {"POST", "/api/users"},
		{"DELETE", "/api/users/0123456789abcdef01"}, {"GET", "/api/chats/../instances/c/logs"}, {"POST", "/api/chats/../instances/c/stop"},
		{"POST", "/api/status"}, {"GET", "/nowhere"}, {"GET", "/api/gpus"},
	} {
		if code, out := bob.do(c.method, c.path, nil); code != http.StatusForbidden {
			t.Errorf("bob %s %s: %d %s", c.method, c.path, code, out)
		}
	}
	if s := rig.ws.Mgr.Get("c").State(); s != supervisor.StateRunning {
		t.Fatalf("c is %s after bob's attempts", s)
	}
	for _, p := range []string{"/api/instances", "/api/instances/c", "/api/metrics"} {
		if code, out := bob.do("GET", p, nil); code != http.StatusOK {
			t.Errorf("bob GET %s: %d %s", p, code, out)
		}
	}

	_, out := bob.do("GET", "/api/settings", nil)
	var set map[string]json.RawMessage
	json.Unmarshal(out, &set)
	if _, ok := set["chat"]; !ok || len(set) != 1 {
		t.Errorf("a user's settings are only the general chat ones: %s", out)
	}
	_, out = bob.do("GET", "/api/status", nil)
	var st map[string]json.RawMessage
	json.Unmarshal(out, &st)
	if string(st["addresses"]) != "[]" || st["public_api"] != nil || st["image_models"] == nil {
		t.Errorf("a user's status: %s", out)
	}

	c := bob.newChat()
	if code, out := bob.do("POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hello"}); code != http.StatusCreated {
		t.Fatalf("bob sends: %d %s", code, out)
	}
	fakes.WaitFor(t, 5*time.Second, "bob's reply", func() bool {
		var d chatDetail
		_, out := bob.do("GET", "/api/chats/"+c.ID, nil)
		json.Unmarshal(out, &d)
		return len(d.Messages) == 2 && d.Messages[1].Variants[0].Status == store.VariantDone && !rig.ws.Chats.Active(c.ID)
	})
	if code, out := bob.do("PATCH", "/api/chats/"+c.ID, map[string]any{"params": json.RawMessage(`{"temp":0.2}`)}); code != http.StatusOK {
		t.Errorf("bob changes his chat's settings: %d %s", code, out)
	}
}

func TestChatsArePrivate(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	mine := admin.newChat()
	img := base64.StdEncoding.EncodeToString(fakes.TinyPNG())
	if code, out := admin.do("POST", "/api/chats/"+mine.ID+"/messages", map[string]any{"content": "look",
		"attachments": []map[string]string{{"kind": "image", "name": "a.png", "mime": "image/png", "data": img}}}); code != http.StatusCreated {
		t.Fatalf("admin sends: %d %s", code, out)
	}
	var d chatDetail
	fakes.WaitFor(t, 5*time.Second, "admin's reply", func() bool {
		_, out := admin.do("GET", "/api/chats/"+mine.ID, nil)
		json.Unmarshal(out, &d)
		return len(d.Messages) == 2 && !rig.ws.Chats.Active(mine.ID)
	})
	att := d.Messages[0].Attachments[0].ID
	if code, _ := admin.do("GET", "/api/attachments/"+att, nil); code != http.StatusOK {
		t.Fatalf("admin's own attachment: %d", code)
	}
	msg := d.Messages[1].ID
	bobs := bob.newChat()

	if ids := bob.chatIDs(); len(ids) != 1 || ids[0] != bobs.ID {
		t.Errorf("bob's list: %v", ids)
	}
	if ids := admin.chatIDs(); len(ids) != 1 || ids[0] != mine.ID {
		t.Errorf("admin's list: %v", ids)
	}
	if code, out := bob.do("GET", "/api/chats?q=look", nil); code != http.StatusOK || strings.Contains(string(out), mine.ID) {
		t.Errorf("bob's search finds the admin's chat: %s", out)
	}
	for _, c := range []struct{ method, path string }{
		{"GET", "/api/chats/" + mine.ID}, {"PATCH", "/api/chats/" + mine.ID}, {"DELETE", "/api/chats/" + mine.ID},
		{"POST", "/api/chats/" + mine.ID + "/messages"}, {"GET", "/api/chats/" + mine.ID + "/events"},
		{"GET", "/api/chats/" + mine.ID + "/export"}, {"POST", "/api/chats/" + mine.ID + "/stop"},
		{"POST", "/api/chats/" + mine.ID + "/messages/" + msg + "/regenerate"}, {"POST", "/api/chats/" + mine.ID + "/messages/" + msg + "/speech"},
		{"GET", "/api/attachments/" + att},
	} {
		if code, out := bob.do(c.method, c.path, map[string]any{"content": "x", "title": "x"}); code != http.StatusNotFound {
			t.Errorf("bob %s %s: %d %s", c.method, c.path, code, out)
		}
	}
	if code, _ := admin.do("GET", "/api/chats/"+bobs.ID, nil); code != http.StatusNotFound {
		t.Errorf("an admin reads bob's chat: %d", code)
	}
	if code, _ := admin.do("GET", "/api/chats/"+mine.ID, nil); code != http.StatusOK {
		t.Errorf("the admin's chat after bob's tries: %d", code)
	}
}

func TestWrongPasswordsAreLimited(t *testing.T) {
	rig := newUsersRig(t)
	withAdminAndUser(t, rig)
	b := rig.browser(t)
	for i := 0; i < auth.LoginFailLimit; i++ {
		name := "bob"
		if i%2 == 1 {
			name = "nobody" // a name that doesn't exist counts the same
		}
		if code, out := b.do("POST", "/api/auth/login", map[string]string{"name": name, "password": "guess"}); code != http.StatusUnauthorized || !strings.Contains(string(out), "Wrong name or password") {
			t.Fatalf("wrong password %d: %d %s", i, code, out)
		}
	}
	if code, _ := b.do("POST", "/api/auth/login", map[string]string{"name": "bob", "password": "bob-password"}); code != http.StatusTooManyRequests {
		t.Fatalf("after %d wrong passwords: %d", auth.LoginFailLimit, code)
	}
}

func TestNamesAreCaseInsensitive(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	if code, out := admin.do("POST", "/api/users", map[string]string{"name": "BOB", "password": "other-password", "role": auth.AccountUser}); code != http.StatusConflict {
		t.Errorf("a second bob: %d %s", code, out)
	}
	rig.browser(t).login(" Bob ", "bob-password")
	for _, bad := range []string{"", "a b", "-x", strings.Repeat("a", 65), "<b>"} {
		if code, _ := admin.do("POST", "/api/users", map[string]string{"name": bad, "password": "a-password", "role": auth.AccountUser}); code != http.StatusBadRequest {
			t.Errorf("name %q: %d", bad, code)
		}
	}
	if code, _ := admin.do("POST", "/api/users", map[string]string{"name": "Ана", "password": "a-password", "role": auth.AccountUser}); code != http.StatusCreated {
		t.Errorf("a Cyrillic name: %d", code)
	}
}

func TestPasswordChangesEndOtherSessions(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, bobID := withAdminAndUser(t, rig)
	bob2 := rig.browser(t)
	bob2.login("bob", "bob-password")

	if code, _ := bob.do("POST", "/api/auth/password", map[string]string{"current": "nope", "password": "bob-new-password"}); code != http.StatusForbidden {
		t.Fatalf("wrong current password: %d", code)
	}
	if code, out := bob.do("POST", "/api/auth/password", map[string]string{"current": "bob-password", "password": "bob-new-password"}); code != http.StatusOK {
		t.Fatalf("change password: %d %s", code, out)
	}
	if _, u := bob.me(); u == nil {
		t.Error("the browser that changed the password was signed out")
	}
	if _, u := bob2.me(); u != nil {
		t.Error("bob's other browser is still signed in")
	}
	if code, _ := rig.browser(t).do("POST", "/api/auth/login", map[string]string{"name": "bob", "password": "bob-password"}); code != http.StatusUnauthorized {
		t.Errorf("old password: %d", code)
	}

	pw := "reset-by-admin"
	if code, out := admin.do("PATCH", "/api/users/"+bobID, map[string]any{"password": pw, "admin_password": "root-password"}); code != http.StatusOK {
		t.Fatalf("admin resets bob's password: %d %s", code, out)
	}
	if _, u := bob.me(); u != nil {
		t.Error("a reset password leaves bob signed in")
	}
	rig.browser(t).login("bob", pw)
}

func TestRolesAndRemoval(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, bobID := withAdminAndUser(t, rig)
	_, root := admin.me()
	if code, _ := admin.do("PATCH", "/api/users/"+root.ID, map[string]any{"role": auth.AccountUser}); code != http.StatusConflict {
		t.Errorf("an admin demotes themselves: %d", code)
	}
	if code, _ := admin.do("PATCH", "/api/users/"+root.ID, map[string]any{"password": "new-root-password"}); code != http.StatusConflict {
		t.Errorf("an admin resets their own password without the current one: %d", code)
	}
	if code, _ := admin.do("DELETE", "/api/users/"+root.ID, nil); code != http.StatusConflict {
		t.Errorf("an admin removes themselves: %d", code)
	}

	if code, out := admin.do("PATCH", "/api/users/"+bobID, map[string]any{"role": auth.AccountAdmin, "admin_password": "root-password"}); code != http.StatusOK {
		t.Fatalf("make bob an admin: %d %s", code, out)
	}
	if code, _ := bob.do("GET", "/api/config/instances", nil); code != http.StatusOK {
		t.Errorf("bob as an admin, same session: %d", code)
	}
	if code, out := bob.do("PATCH", "/api/users/"+root.ID, map[string]any{"role": auth.AccountUser, "admin_password": "bob-password"}); code != http.StatusOK {
		t.Fatalf("bob demotes root: %d %s", code, out)
	}
	if code, _ := admin.do("GET", "/api/config/instances", nil); code != http.StatusForbidden {
		t.Errorf("root as a user: %d", code)
	}
	if code, _ := bob.do("PATCH", "/api/users/"+root.ID, map[string]any{"role": auth.AccountAdmin, "admin_password": "bob-password"}); code != http.StatusOK {
		t.Fatal("bob makes root an admin again")
	}

	c := bob.newChat()
	if code, out := admin.do("DELETE", "/api/users/"+bobID, map[string]any{"admin_password": "root-password"}); code != http.StatusOK {
		t.Fatalf("remove bob: %d %s", code, out)
	}
	if _, u := bob.me(); u != nil {
		t.Error("a removed account is still signed in")
	}
	if code, _ := rig.browser(t).do("POST", "/api/auth/login", map[string]string{"name": "bob", "password": "bob-password"}); code != http.StatusUnauthorized {
		t.Errorf("a removed account signs in: %d", code)
	}
	if _, err := rig.ws.Chats.Store.GetChat(c.ID); !errors.Is(err, store.ErrChatNotFound) {
		t.Errorf("bob's chat outlives him: %v", err)
	}
	_, out := admin.do("GET", "/api/users", nil)
	var list []auth.User
	json.Unmarshal(out, &list)
	if len(list) != 1 || list[0].Name != "root" {
		t.Errorf("accounts: %s", out)
	}
	if !strings.Contains(eventsText(rig), "account bob removed") {
		t.Errorf("activity feed: %s", eventsText(rig))
	}
}

func eventsText(rig *chatAPIRig) string {
	var b strings.Builder
	for _, e := range rig.ws.Mgr.Events.Recent(100) {
		b.WriteString(e.Msg + "\n")
	}
	return b.String()
}

func TestSignOut(t *testing.T) {
	rig := newUsersRig(t)
	_, bob, _ := withAdminAndUser(t, rig)
	u, _ := http.NewRequest("GET", rig.srv.URL, nil)
	var token string
	for _, c := range bob.c.Jar.Cookies(u.URL) {
		if c.Name == auth.SessionCookie {
			token = c.Value
		}
	}
	if token == "" {
		t.Fatal("no session cookie")
	}
	if code, _ := bob.do("POST", "/api/auth/logout", nil); code != http.StatusOK {
		t.Fatal("logout")
	}
	if _, u := bob.me(); u != nil {
		t.Error("still signed in after signing out")
	}
	req, _ := http.NewRequest("GET", rig.srv.URL+"/api/instances", nil)
	req.AddCookie(&http.Cookie{Name: auth.SessionCookie, Value: token})
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("the old token after signing out: %d", resp.StatusCode)
	}
}

func TestSessionsExpireAndRenew(t *testing.T) {
	rig := newUsersRig(t)
	_, bob, bobID := withAdminAndUser(t, rig)
	db := rig.ws.Chats.Store.Db
	soon := time.Now().Add(auth.SessionTTL - auth.SessionRenewAfter - time.Hour).UnixMilli()
	db.Exec(`UPDATE sessions SET expires_at = ? WHERE user_id = ?`, soon, bobID)
	resp, _ := bob.raw("GET", "/api/instances", nil)
	renewed := false
	for _, c := range resp.Cookies() {
		renewed = renewed || (c.Name == auth.SessionCookie && c.MaxAge > 0)
	}
	var exp int64
	db.QueryRow(`SELECT expires_at FROM sessions WHERE user_id = ?`, bobID).Scan(&exp)
	if !renewed || exp <= soon {
		t.Errorf("a session in use is extended: cookie again %v, expires %d (was %d)", renewed, exp, soon)
	}
	db.Exec(`UPDATE sessions SET expires_at = ? WHERE user_id = ?`, time.Now().Add(-time.Minute).UnixMilli(), bobID)
	if code, _ := bob.do("GET", "/api/instances", nil); code != http.StatusUnauthorized {
		t.Errorf("an expired session: %d", code)
	}
}

func TestUnopenedDatabaseLocksTheDashboard(t *testing.T) {
	rig := newUsersRig(t)
	rig.ws.authErr = errors.New("disk on fire")
	b := rig.browser(t)
	if code, _ := b.do("GET", "/", nil); code != http.StatusOK {
		t.Errorf("the page: %d", code)
	}
	for _, p := range []string{"/api/auth/me", "/api/instances", "/api/settings"} {
		if code, out := b.do("GET", p, nil); code != http.StatusServiceUnavailable || !strings.Contains(string(out), "couldn't be opened") || strings.Contains(string(out), "disk on fire") {
			t.Errorf("GET %s: %d %s", p, code, out)
		}
	}
}

func TestFoldersFollowAccounts(t *testing.T) {
	rig := newUsersRig(t)
	a := rig.browser(t)
	// Made with no account store, like a folder in a database from before the
	// setup screen existed: the first admin takes it.
	users := rig.ws.users
	rig.ws.users = nil
	early := folderAPI(a.do).mkFolder(t, "Before accounts")
	c := a.newChat()
	if code, out := a.do("PATCH", "/api/chats/"+c.ID, map[string]any{"folder_id": early.ID}); code != http.StatusOK {
		t.Fatalf("file the chat: %d %s", code, out)
	}
	rig.ws.users = users
	admin, bob, bobID := withAdminAndUser(t, rig)
	if l := folderAPI(admin.do).folders(t); len(l) != 1 || l[0].ID != early.ID || l[0].Chats != 1 {
		t.Errorf("the first admin takes the folders made before: %+v", l)
	}
	if l := folderAPI(bob.do).folders(t); len(l) != 0 {
		t.Errorf("bob sees folders: %+v", l)
	}
	bobs := folderAPI(bob.do).mkFolder(t, "Bob's")
	if code, out := admin.do("DELETE", "/api/users/"+bobID, nil); code != http.StatusOK {
		t.Fatalf("remove bob: %d %s", code, out)
	}
	if _, err := rig.ws.Chats.Store.FolderOwner(bobs.ID); !errors.Is(err, store.ErrFolderNotFound) {
		t.Errorf("bob's folder outlives him: %v", err)
	}
	if l := folderAPI(admin.do).folders(t); len(l) != 1 {
		t.Errorf("root's folders after removing bob: %+v", l)
	}
}

// TestInviteQRCode: Settings > Users shows the address to share as a QR
// code. Only admins make them.
func TestInviteQRCode(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	resp, out := admin.raw("GET", "/api/qr?text="+url.QueryEscape("http://192.168.8.157:8080/"), nil)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "image/png" || !bytes.HasPrefix(out, []byte("\x89PNG")) {
		t.Fatalf("admin: %d %s %.20q", resp.StatusCode, resp.Header.Get("Content-Type"), out)
	}
	if code, _ := bob.do("GET", "/api/qr?text=x", nil); code != http.StatusForbidden {
		t.Errorf("a user made a QR code: %d", code)
	}
	for _, q := range []string{"", "?text=", "?text=" + strings.Repeat("a", 513)} {
		if code, _ := admin.do("GET", "/api/qr"+q, nil); code != http.StatusBadRequest {
			t.Errorf("%.20q: %d", q, code)
		}
	}
}
