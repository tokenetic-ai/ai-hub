package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/cookiejar"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
)

const extOrigin = "chrome-extension://abcdefghijklmnopabcdefghijklmnop"

// appReq is a request from a connected app: no cookies, its own Origin, and
// its token when it has one.
func appReq(t *testing.T, rig *chatAPIRig, method, path, token string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		j, _ := json.Marshal(body)
		rd = bytes.NewReader(j)
	}
	req, _ := http.NewRequest(method, rig.srv.URL+path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", extOrigin)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, out
}

type deviceStart struct {
	DeviceCode      string `json:"device_code"`
	UserCode        string `json:"user_code"`
	VerificationURL string `json:"verification_url"`
	Interval        int    `json:"interval"`
}

func startDevice(t *testing.T, rig *chatAPIRig, name string) deviceStart {
	t.Helper()
	code, out := appReq(t, rig, "POST", "/api/auth/device", "", map[string]string{"name": name})
	if code != http.StatusOK {
		t.Fatalf("device: %d %s", code, out)
	}
	var d deviceStart
	json.Unmarshal(out, &d)
	if d.DeviceCode == "" || len(d.UserCode) != 9 || !strings.HasSuffix(d.VerificationURL, "/connect?code="+d.UserCode) {
		t.Fatalf("device start: %+v", d)
	}
	return d
}

type tokenReply struct {
	Status string     `json:"status"`
	Token  string     `json:"token"`
	User   *auth.User `json:"user"`
}

func pollToken(t *testing.T, rig *chatAPIRig, device string) tokenReply {
	t.Helper()
	code, out := appReq(t, rig, "POST", "/api/auth/device/token", "", map[string]string{"device_code": device})
	if code != http.StatusOK {
		t.Fatalf("token: %d %s", code, out)
	}
	var r tokenReply
	json.Unmarshal(out, &r)
	return r
}

// connectApp connects an app to b's account and returns its token.
func connectApp(t *testing.T, rig *chatAPIRig, b *browser, name string) string {
	t.Helper()
	d := startDevice(t, rig, name)
	if code, out := b.do("POST", "/api/auth/device/approve", map[string]any{"code": strings.ToLower(strings.ReplaceAll(d.UserCode, "-", " ")), "allow": true}); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, out)
	}
	r := pollToken(t, rig, d.DeviceCode)
	if r.Status != "ok" || !strings.HasPrefix(r.Token, auth.ClientTokenPrefix) {
		t.Fatalf("token after approval: %+v", r)
	}
	return r.Token
}

func TestHelloIsPublic(t *testing.T) {
	rig := newUsersRig(t)
	withAdminAndUser(t, rig)
	code, out := appReq(t, rig, "GET", "/api/hello", "", nil)
	if code != http.StatusOK || !strings.Contains(string(out), `"product":"AI Hub"`) || !strings.Contains(string(out), `"connect":true`) {
		t.Fatalf("hello: %d %s", code, out)
	}
}

func TestAnAppConnectsWithACode(t *testing.T) {
	rig := newUsersRig(t)
	_, bob, _ := withAdminAndUser(t, rig)

	d := startDevice(t, rig, "Chrome on Mac\x07 with a very long name that goes on and on and on and on and on and on and on")
	if r := pollToken(t, rig, d.DeviceCode); r.Status != "pending" {
		t.Fatalf("before approval: %+v", r)
	}
	// The page shows which app asks, to the signed-in person only.
	if code, _ := appReq(t, rig, "GET", "/api/auth/device?code="+d.UserCode, "", nil); code != http.StatusUnauthorized {
		t.Fatalf("info without signing in: %d", code)
	}
	code, out := bob.do("GET", "/api/auth/device?code="+d.UserCode, nil)
	if code != http.StatusOK || !strings.Contains(string(out), "Chrome on Mac with") || strings.Contains(string(out), "\x07") {
		t.Fatalf("info: %d %s", code, out)
	}
	if code, out := bob.do("POST", "/api/auth/device/approve", map[string]any{"code": d.UserCode, "allow": true}); code != http.StatusOK {
		t.Fatalf("approve: %d %s", code, out)
	}
	r := pollToken(t, rig, d.DeviceCode)
	if r.Status != "ok" || r.User == nil || r.User.Name != "bob" {
		t.Fatalf("token: %+v", r)
	}
	// Handed over once.
	if again := pollToken(t, rig, d.DeviceCode); again.Status != "expired" || again.Token != "" {
		t.Fatalf("second poll: %+v", again)
	}

	// The token works from the app's own origin, for chatting.
	if code, out := appReq(t, rig, "POST", "/api/chats", r.Token, map[string]any{"instance": "c"}); code != http.StatusCreated {
		t.Fatalf("app makes a chat: %d %s", code, out)
	}
	if code, out := appReq(t, rig, "GET", "/api/chats", r.Token, nil); code != http.StatusOK || !strings.Contains(string(out), `"id"`) {
		t.Fatalf("app lists chats: %d %s", code, out)
	}
	if ids := bob.chatIDs(); len(ids) != 1 {
		t.Fatalf("the app's chat is bob's: %v", ids)
	}
	// A wrong token is refused, not taken for nobody.
	if code, _ := appReq(t, rig, "GET", "/api/chats", auth.ClientTokenPrefix+"nope", nil); code != http.StatusUnauthorized {
		t.Fatalf("wrong token: %d", code)
	}

	// The cookie still needs the page's own origin.
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	login, _ := http.NewRequest("POST", rig.srv.URL+"/api/auth/login", strings.NewReader(`{"name":"bob","password":"bob-password"}`))
	if resp, err := c.Do(login); err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("login: %v %v", err, resp)
	}
	forged, _ := http.NewRequest("POST", rig.srv.URL+"/api/chats", strings.NewReader(`{"instance":"c"}`))
	forged.Header.Set("Origin", extOrigin)
	if resp, err := c.Do(forged); err != nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("cookie from another origin: %v %v", err, resp.StatusCode)
	}

	// Bob sees the app and removes it; its token stops working.
	code, out = bob.do("GET", "/api/auth/clients", nil)
	var list []auth.Client
	json.Unmarshal(out, &list)
	if code != http.StatusOK || len(list) != 1 || !strings.HasPrefix(list[0].Name, "Chrome on Mac") {
		t.Fatalf("clients: %d %s", code, out)
	}
	if code, out := bob.do("DELETE", "/api/auth/clients/"+list[0].ID, nil); code != http.StatusOK {
		t.Fatalf("remove: %d %s", code, out)
	}
	if code, _ := appReq(t, rig, "GET", "/api/chats", r.Token, nil); code != http.StatusUnauthorized {
		t.Fatalf("removed app: %d", code)
	}
}

func TestAnAppOnlyChatsEvenForAnAdmin(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	token := connectApp(t, rig, admin, "Admin's Chrome")
	for _, p := range []string{"/api/users", "/api/config/instances", "/api/config/secrets"} {
		if code, _ := appReq(t, rig, "GET", p, token, nil); code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", p, code)
		}
	}
	if code, _ := appReq(t, rig, "GET", "/api/instances", token, nil); code != http.StatusOK {
		t.Errorf("/api/instances: %d", code)
	}
	// An app can't connect other apps.
	d := startDevice(t, rig, "Another app")
	if code, _ := appReq(t, rig, "POST", "/api/auth/device/approve", token, map[string]any{"code": d.UserCode, "allow": true}); code != http.StatusForbidden {
		t.Errorf("an app approving: %d", code)
	}
	// It signs itself out by removing itself.
	if code, _ := appReq(t, rig, "POST", "/api/auth/logout", token, nil); code != http.StatusOK {
		t.Fatalf("app logout: %d", code)
	}
	if code, _ := appReq(t, rig, "GET", "/api/chats", token, nil); code != http.StatusUnauthorized {
		t.Fatalf("after logout: %d", code)
	}
}

func TestRefusedCodesAndLimits(t *testing.T) {
	rig := newUsersRig(t)
	_, bob, _ := withAdminAndUser(t, rig)
	d := startDevice(t, rig, "Unwanted")
	if code, out := bob.do("POST", "/api/auth/device/approve", map[string]any{"code": d.UserCode, "allow": false}); code != http.StatusOK {
		t.Fatalf("deny: %d %s", code, out)
	}
	if r := pollToken(t, rig, d.DeviceCode); r.Status != "denied" || r.Token != "" {
		t.Fatalf("after refusal: %+v", r)
	}
	if code, _ := bob.do("POST", "/api/auth/device/approve", map[string]any{"code": "BBBB-BBBB", "allow": true}); code != http.StatusNotFound {
		t.Fatalf("unknown code: %d", code)
	}
	for i := 0; i < pairPerAddress; i++ {
		startDevice(t, rig, "Spam")
	}
	if code, _ := appReq(t, rig, "POST", "/api/auth/device", "", map[string]string{"name": "One too many"}); code != http.StatusTooManyRequests {
		t.Fatalf("over the limit: %d", code)
	}
}

func TestPasswordChangeDisconnectsApps(t *testing.T) {
	rig := newUsersRig(t)
	_, bob, _ := withAdminAndUser(t, rig)
	token := connectApp(t, rig, bob, "Bob's Chrome")
	if code, out := bob.do("POST", "/api/auth/password", map[string]string{"current": "bob-password", "password": "bob-new-password"}); code != http.StatusOK {
		t.Fatalf("password: %d %s", code, out)
	}
	if code, _ := appReq(t, rig, "GET", "/api/chats", token, nil); code != http.StatusUnauthorized {
		t.Fatalf("app after a password change: %d", code)
	}
}

func TestNoCodesBeforeSetup(t *testing.T) {
	rig := newUsersRig(t)
	if code, _ := appReq(t, rig, "POST", "/api/auth/device", "", map[string]string{"name": "x"}); code != http.StatusConflict {
		t.Fatalf("device before setup: %d", code)
	}
}

func TestCodesReadAsTyped(t *testing.T) {
	for in, want := range map[string]string{"bcdf-ghjk": "BCDF-GHJK", " BCDF GHJK ": "BCDF-GHJK", "BCDFGHJK": "BCDF-GHJK", "BCDF-GHJ": "", "AEIO-UBCD": ""} {
		if got := normalCode(in); got != want {
			t.Errorf("normalCode(%q) = %q, want %q", in, got, want)
		}
	}
	for i := 0; i < 50; i++ {
		if c := randomCode(); normalCode(c) != c {
			t.Fatalf("randomCode %q isn't normal", c)
		}
	}
}
