package app

import (
	"encoding/json"
	"net/http"
	"testing"
)

func meWizard(t *testing.T, b *browser) bool {
	t.Helper()
	_, out := b.do("GET", "/api/auth/me", nil)
	var me struct {
		Wizard bool `json:"wizard"`
	}
	json.Unmarshal(out, &me)
	return me.Wizard
}

// TestWizardAfterFirstAccount: the first admin account gets the setup
// steps; users never do; finishing (or skipping) ends them; Run again brings
// them back.
func TestWizardAfterFirstAccount(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	if !meWizard(t, admin) {
		t.Fatal("the first admin doesn't get the setup steps")
	}
	if meWizard(t, bob) {
		t.Error("a user gets the setup steps")
	}
	if code, _ := bob.do("POST", "/api/setup/wizard", map[string]bool{"done": true}); code != http.StatusForbidden {
		t.Errorf("a user ended the setup steps: %d", code)
	}
	if code, out := admin.do("POST", "/api/setup/wizard", map[string]bool{"done": true}); code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	if meWizard(t, admin) {
		t.Error("still pending after done")
	}
	admin.do("POST", "/api/setup/wizard", map[string]bool{"done": false})
	if !meWizard(t, admin) {
		t.Error("Run again didn't bring them back")
	}
}

// TestWizardNotForOlderInstalls: an AI Hub set up before the setup steps
// existed (accounts, no mark) never shows them.
func TestWizardNotForOlderInstalls(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	if _, err := rig.ws.Chats.Store.Db.Exec(`DELETE FROM hub_state`); err != nil {
		t.Fatal(err)
	}
	if meWizard(t, admin) {
		t.Error("an older install gets the setup steps")
	}
}
