package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
)

// TestAccountChangesNeedThePassword: making an admin, changing a role,
// setting another person's password and removing an admin all need the
// signed-in admin's password again (admin_password), so a stolen session
// can't make itself an admin of its own. The setup screen's first admin and
// a plain user need none.
func TestAccountChangesNeedThePassword(t *testing.T) {
	rig := newUsersRig(t)
	// withAdminAndUser makes the first admin on the setup screen and a plain
	// user, both without admin_password.
	admin, _, bobID := withAdminAndUser(t, rig)

	// asks sends body, then with a wrong and the right admin password, and
	// wants 428, 403 and then ok.
	asks := func(what, method, path string, body map[string]any, ok int) []byte {
		t.Helper()
		if code, out := admin.do(method, path, body); code != http.StatusPreconditionRequired || !strings.Contains(string(out), "password") {
			t.Fatalf("%s without the password: %d %s", what, code, out)
		}
		body["admin_password"] = "wrong-password"
		if code, out := admin.do(method, path, body); code != http.StatusForbidden {
			t.Fatalf("%s with a wrong password: %d %s", what, code, out)
		}
		body["admin_password"] = "root-password"
		code, out := admin.do(method, path, body)
		if code != ok {
			t.Fatalf("%s with the password: %d %s", what, code, out)
		}
		return out
	}

	out := asks("a new admin", "POST", "/api/users", map[string]any{"name": "eve", "password": "eve-password", "role": auth.AccountAdmin}, http.StatusCreated)
	var eve auth.User
	json.Unmarshal(out, &eve)
	if eve.Role != auth.AccountAdmin {
		t.Fatalf("eve: %+v", eve)
	}
	asks("bob made an admin", "PATCH", "/api/users/"+bobID, map[string]any{"role": auth.AccountAdmin}, http.StatusOK)
	asks("bob made a user again", "PATCH", "/api/users/"+bobID, map[string]any{"role": auth.AccountUser}, http.StatusOK)
	asks("bob's password reset", "PATCH", "/api/users/"+bobID, map[string]any{"password": "bob-new-password"}, http.StatusOK)
	rig.browser(t).login("bob", "bob-new-password")
	asks("eve removed", "DELETE", "/api/users/"+eve.ID, map[string]any{}, http.StatusOK)

	// What isn't about admin rights needs no password: a plain user, the
	// same role again, a new name, and removing a plain user.
	code, out := admin.do("POST", "/api/users", map[string]any{"name": "ann", "password": "ann-password", "role": auth.AccountUser})
	if code != http.StatusCreated {
		t.Fatalf("a plain user: %d %s", code, out)
	}
	var ann auth.User
	json.Unmarshal(out, &ann)
	if code, out := admin.do("PATCH", "/api/users/"+bobID, map[string]any{"role": auth.AccountUser, "name": "bobby"}); code != http.StatusOK {
		t.Errorf("the same role and a new name: %d %s", code, out)
	}
	if code, out := admin.do("DELETE", "/api/users/"+bobID, nil); code != http.StatusOK {
		t.Errorf("removing a plain user: %d %s", code, out)
	}

	// A request that's wrong anyway says so before asking for the password.
	for _, c := range []struct {
		method, path string
		body         map[string]any
	}{
		{"POST", "/api/users", map[string]any{"name": "x y z!", "password": "long-enough-1", "role": auth.AccountAdmin}},
		{"POST", "/api/users", map[string]any{"name": "zed", "password": "short", "role": auth.AccountAdmin}},
		{"PATCH", "/api/users/" + ann.ID, map[string]any{"role": "owner"}},
	} {
		if code, out := admin.do(c.method, c.path, c.body); code == http.StatusPreconditionRequired || code < 400 {
			t.Errorf("%s %s %v: %d %s", c.method, c.path, c.body, code, out)
		}
	}
}
