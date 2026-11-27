package app

import (
	"net/http"
	"strings"
	"testing"
)

// TestHostChangeAsksForThePassword: Settings' listen address lets other
// machines use the models directly when it isn't this machine, so that
// change asks for the password (the page's save retries with it).
func TestHostChangeAsksForThePassword(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	if code, out := admin.do("PUT", "/api/settings", map[string]any{"host": "0.0.0.0"}); code != http.StatusPreconditionRequired || !strings.Contains(string(out), "without signing in") {
		t.Fatalf("without the password: %d %s", code, out)
	}
	if code, out := admin.do("PUT", "/api/settings", map[string]any{"host": "0.0.0.0", "password": "root-password"}); code != http.StatusOK || rig.ws.Cfg.GetSettings().Host != "0.0.0.0" {
		t.Fatalf("with it: %d %s", code, out)
	}
	if code, out := admin.do("PUT", "/api/settings", map[string]any{"host": "127.0.0.1"}); code != http.StatusOK {
		t.Errorf("back to this machine: %d %s", code, out)
	}
}
