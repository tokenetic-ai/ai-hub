package app

import (
	"net/http"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
)

// TestV1WaitsForSetup: until the first admin exists AI Hub answers nothing
// but the setup page, /v1 included (its health check aside, for monitors).
func TestV1WaitsForSetup(t *testing.T) {
	rig := newUsersRig(t)
	b := rig.browser(t)
	for _, p := range []string{"/v1/models", "/v1/chat/completions", "/models"} {
		method := "GET"
		if strings.HasSuffix(p, "completions") {
			method = "POST"
		}
		code, out := b.do(method, p, map[string]any{"model": "c", "messages": []any{}})
		if code != http.StatusServiceUnavailable || !strings.Contains(string(out), "isn't set up yet") || !strings.Contains(string(out), `"error"`) {
			t.Errorf("%s %s during setup: %d %s", method, p, code, out)
		}
	}
	if code, out := b.do("GET", "/v1/health", nil); code != http.StatusOK {
		t.Errorf("health during setup: %d %s", code, out)
	}
	b.addUser("root", "root-password", auth.AccountAdmin)
	if code, out := rig.browser(t).do("GET", "/v1/models", nil); code != http.StatusOK {
		t.Errorf("/v1/models after setup: %d %s", code, out)
	}
}
