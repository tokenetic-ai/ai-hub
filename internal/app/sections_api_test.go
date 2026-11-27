package app

import (
	"bytes"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

type sectionsView struct {
	Sections      map[string]json.RawMessage `json:"sections"`
	Secrets       []string                   `json:"secrets"`
	Programs      map[string]string          `json:"programs"`
	Presets       map[string][]config.PresetInfo
	RestartNeeded bool `json:"restart_needed"`
}

func (b *browser) sections() sectionsView {
	b.t.Helper()
	code, out := b.do("GET", "/api/config/sections", nil)
	if code != http.StatusOK {
		b.t.Fatalf("sections: %d %s", code, out)
	}
	var v sectionsView
	if err := json.Unmarshal(out, &v); err != nil {
		b.t.Fatal(err)
	}
	return v
}

// TestSettingsSectionsAPI: an admin reads and changes the add-ons, programs
// and network in the page; a sensitive change needs their password again; a
// user can't touch any of it.
func TestSettingsSectionsAPI(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.ManagerPort = 8080 // a config that loads, as every real one does
	rig.ws.Cfg.Mu.Unlock()
	rig.ws.bootSections = rig.ws.Cfg.SectionsSig() // as run does once started

	v := admin.sections()
	for _, name := range config.SectionNames() {
		if _, ok := v.Sections[name]; !ok {
			t.Errorf("section %s missing", name)
		}
	}
	if len(v.Presets["image_generation"]) == 0 || len(v.Presets["text_to_speech"]) == 0 || len(v.Presets["image_reader"]) == 0 {
		t.Errorf("presets: %v", v.Presets)
	}
	if _, ok := v.Programs["llama-server"]; !ok || v.RestartNeeded {
		t.Errorf("programs %v, restart needed %v", v.Programs, v.RestartNeeded)
	}
	for _, c := range []struct{ method, path string }{{"GET", "/api/config/sections"}, {"PUT", "/api/config/sections/tika"}, {"PUT", "/api/config/secrets"}, {"POST", "/api/restart"}} {
		if code, _ := bob.do(c.method, c.path, map[string]any{"value": map[string]any{}}); code != http.StatusForbidden {
			t.Errorf("a user %s %s: %d", c.method, c.path, code)
		}
	}

	// An ordinary section saves at once and asks for a restart.
	code, out := admin.do("PUT", "/api/config/sections/tika", map[string]any{"value": map[string]any{"enabled": true, "url": "http://127.0.0.1:9998"}})
	if code != http.StatusOK || !strings.Contains(string(out), `"restart_needed":true`) {
		t.Fatalf("tika: %d %s", code, out)
	}
	if !rig.ws.Cfg.Tika.Enabled || !admin.sections().RestartNeeded {
		t.Error("tika not saved, or no restart asked for")
	}
	var st ServerStatus
	_, out = admin.do("GET", "/api/status", nil)
	json.Unmarshal(out, &st)
	if !st.RestartNeeded {
		t.Error("the status doesn't say a restart is needed")
	}
	if code, out := admin.do("PUT", "/api/config/sections/tika", map[string]any{"value": map[string]any{"enabled": true, "url": "nope"}}); code != http.StatusBadRequest {
		t.Errorf("an invalid section: %d %s", code, out)
	}

	// A sensitive one needs the password.
	prog := filepath.Join(t.TempDir(), "llama-server")
	if err := fakes.WriteExec(prog, "#!/bin/sh\n"); err != nil {
		t.Fatal(err)
	}
	change := map[string]any{"value": map[string]any{"server_bin": prog, "model_dirs": []string{}}}
	code, out = admin.do("PUT", "/api/config/sections/programs", change)
	if code != http.StatusPreconditionRequired || !strings.Contains(string(out), "password") || rig.ws.Cfg.ServerBin == prog {
		t.Fatalf("no password: %d %s", code, out)
	}
	change["password"] = "wrong-password"
	if code, _ := admin.do("PUT", "/api/config/sections/programs", change); code != http.StatusForbidden || rig.ws.Cfg.ServerBin == prog {
		t.Fatalf("a wrong password: %d", code)
	}
	change["password"] = "root-password"
	if code, out := admin.do("PUT", "/api/config/sections/programs", change); code != http.StatusOK || rig.ws.Cfg.ServerBin != prog {
		t.Fatalf("the right password: %d %s", code, out)
	}

	// Secrets: names only, never values.
	if code, out := admin.do("PUT", "/api/config/secrets", map[string]string{"name": "GITHUB_TOKEN", "value": "gh-123"}); code != http.StatusServiceUnavailable {
		t.Logf("secrets without a store: %d %s", code, out) // the rig has no secrets file yet
	}
	s, err := config.LoadSecrets(rig.ws.Cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	rig.ws.secrets = s
	if code, out := admin.do("PUT", "/api/config/secrets", map[string]string{"name": "GITHUB_TOKEN", "value": "gh-123"}); code != http.StatusOK || strings.Contains(string(out), "gh-123") {
		t.Fatalf("set a secret: %d %s", code, out)
	}
	_, out = admin.do("GET", "/api/config/sections", nil)
	if strings.Contains(string(out), "gh-123") || !strings.Contains(string(out), "GITHUB_TOKEN") {
		t.Errorf("sections show a secret's value, or not its name: %s", out)
	}
}

// TestImportAsksForThePassword: an import that makes AI Hub run another
// program needs the admin's password, as Settings does.
func TestImportAsksForThePassword(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	prog := filepath.Join(t.TempDir(), "llama-server")
	if err := fakes.WriteExec(prog, "#!/bin/sh\n"); err != nil {
		t.Fatal(err)
	}
	file := "server_bin: " + prog + "\n"
	post := func(password string) (int, string) {
		var body bytes.Buffer
		mw := multipart.NewWriter(&body)
		fw, _ := mw.CreateFormFile("file", "config.yaml")
		io.WriteString(fw, file)
		if password != "" {
			mw.WriteField("password", password)
		}
		mw.Close()
		req, _ := http.NewRequest("POST", rig.srv.URL+"/api/config/import", &body)
		req.Header.Set("Content-Type", mw.FormDataContentType())
		resp, err := admin.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		out, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(out)
	}
	if code, out := post(""); code != http.StatusPreconditionRequired || !strings.Contains(out, "programs") {
		t.Fatalf("without the password: %d %s", code, out)
	}
	if code, out := post("root-password"); code != http.StatusOK || rig.ws.Cfg.ServerBin != prog {
		t.Fatalf("with it: %d %s", code, out)
	}
}

// TestRestartFromSettings: POST /api/restart answers first, then restarts;
// /api/auth/me carries the boot id the page waits to see change.
func TestRestartFromSettings(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	if code, _ := admin.do("POST", "/api/restart", nil); code != http.StatusNotImplemented {
		t.Errorf("without a way to restart: %d", code)
	}
	restarted := make(chan struct{}, 1)
	rig.ws.restart = func() { restarted <- struct{}{} }
	old := restartDelay
	restartDelay = 10 * time.Millisecond
	t.Cleanup(func() { restartDelay = old })
	if code, out := admin.do("POST", "/api/restart", nil); code != http.StatusAccepted {
		t.Fatalf("restart: %d %s", code, out)
	}
	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		t.Fatal("never restarted")
	}
	_, out := admin.do("GET", "/api/auth/me", nil)
	var me struct {
		Boot string     `json:"boot"`
		User *auth.User `json:"user"`
	}
	json.Unmarshal(out, &me)
	if len(me.Boot) != 16 || me.Boot != rig.ws.bootID {
		t.Errorf("boot id: %q", me.Boot)
	}
}

// TestStatusSaysWhichBuild: Settings, About shows the build an admin runs.
func TestStatusSaysWhichBuild(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	var st ServerStatus
	_, out := admin.do("GET", "/api/status", nil)
	json.Unmarshal(out, &st)
	if st.Build == nil || !strings.HasPrefix(st.Build.Go, "go") || st.Build.Version == "" {
		t.Errorf("admin status build: %+v", st.Build)
	}
	st = ServerStatus{}
	_, out = bob.do("GET", "/api/status", nil)
	json.Unmarshal(out, &st)
	if st.Build != nil {
		t.Errorf("a user sees the build: %+v", st.Build)
	}
}
