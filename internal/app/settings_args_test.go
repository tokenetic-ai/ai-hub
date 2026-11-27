package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

// TestSettingsSaveKeepsArgsWithSpaces is the P1 #14 regression: the UI showed
// extra_args joined by spaces and saved them split on whitespace, so an
// unrelated settings save turned '{"enable_thinking": false}' into two broken
// arguments.
func TestSettingsSaveKeepsArgsWithSpaces(t *testing.T) {
	ws, cfg := newTestServer(t)
	cfg.ExtraArgs = []string{"--chat-template-kwargs", `{"enable_thinking": false}`, "-np", "1"}

	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	var s map[string]any
	if err := json.Unmarshal(rr.Body.Bytes(), &s); err != nil {
		t.Fatal(err)
	}
	line, _ := s["extra_args_line"].(string)

	// What the UI sends back after the user changes only ngl.
	body, _ := json.Marshal(map[string]any{"ngl": 50, "context_length": 2048, "extra_args_line": line})
	rr = httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(string(body))))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	if want := []string{"--chat-template-kwargs", `{"enable_thinking": false}`, "-np", "1"}; !reflect.DeepEqual(cfg.ExtraArgs, want) {
		t.Fatalf("extra_args after save = %q, want %q", cfg.ExtraArgs, want)
	}
}

func TestSettingsRejectsUnbalancedQuotes(t *testing.T) {
	ws, cfg := newTestServer(t)
	cfg.ExtraArgs = []string{"-np", "1"}
	body := `{"ngl":50,"context_length":2048,"extra_args_line":"--foo 'unterminated"}`
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("got %d, want 400", rr.Code)
	}
	if !reflect.DeepEqual(cfg.ExtraArgs, []string{"-np", "1"}) {
		t.Fatalf("extra_args changed by a rejected save: %q", cfg.ExtraArgs)
	}
}

func TestSettingsStillAcceptsExtraArgsArray(t *testing.T) {
	ws, cfg := newTestServer(t)
	body := `{"ngl":50,"context_length":2048,"extra_args":["--a b","c"]}`
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)))
	if rr.Code != http.StatusOK || !reflect.DeepEqual(cfg.ExtraArgs, []string{"--a b", "c"}) {
		t.Fatalf("got %d, extra_args %q", rr.Code, cfg.ExtraArgs)
	}
}
