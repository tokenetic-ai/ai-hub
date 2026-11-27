package app

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// TestAPIKeysMaskedAndConfirmed: a new /v1 key needs the admin's password;
// Settings and the export show keys shortened; sending them back as shown,
// or importing the export, keeps them whole.
func TestAPIKeysMaskedAndConfirmed(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.ManagerPort = 8080 // a config that loads, as every real one does
	rig.ws.Cfg.Mu.Unlock()
	const key = "sk-lm-0123456789abcdef0123"

	add := map[string]any{"api_keys": []map[string]any{{"name": "phone", "key": key, "rpm": 60}}}
	if code, out := admin.do("PUT", "/api/settings", add); code != http.StatusPreconditionRequired || !strings.Contains(string(out), "API key") {
		t.Fatalf("a new key without the password: %d %s", code, out)
	}
	add["password"] = "root-password"
	code, out := admin.do("PUT", "/api/settings", add)
	if code != http.StatusOK || strings.Contains(string(out), key) {
		t.Fatalf("with it: %d %s", code, out)
	}

	_, out = admin.do("GET", "/api/settings", nil)
	if strings.Contains(string(out), key) {
		t.Fatalf("settings show the whole key: %s", out)
	}
	var s config.Settings
	json.Unmarshal(out, &s)
	shown := *s.APIKeys
	if len(shown) != 1 || shown[0].Key != "sk-…0123" || shown[0].ID == "" || len(s.APIUsage) != 1 {
		t.Fatalf("shown: %+v usage %+v", shown, s.APIUsage)
	}
	shown[0].RPM = 30
	if code, out := admin.do("PUT", "/api/settings", map[string]any{"api_keys": shown}); code != http.StatusOK {
		t.Fatalf("sent back as shown: %d %s", code, out)
	}
	if k := rig.ws.ApiKeyList(); len(k) != 1 || k[0].Key != key || k[0].RPM != 30 {
		t.Fatalf("after the round trip: %+v", k)
	}

	_, exported := admin.do("GET", "/api/config/export", nil)
	if strings.Contains(string(exported), key) || !strings.Contains(string(exported), "sk-…0123") {
		t.Fatalf("export:\n%s", exported)
	}
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "config.yaml")
	fw.Write(exported)
	mw.Close()
	req, _ := http.NewRequest("POST", rig.srv.URL+"/api/config/import", &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	resp, err := admin.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("import of the export: %d %s", resp.StatusCode, b)
	}
	if k := rig.ws.ApiKeyList(); len(k) != 1 || k[0].Key != key {
		t.Fatalf("after the import: %+v", k)
	}
	if file, _ := os.ReadFile(rig.ws.Cfg.Path); !strings.Contains(string(file), key) {
		t.Errorf("the file lost the key:\n%s", file)
	}
}
