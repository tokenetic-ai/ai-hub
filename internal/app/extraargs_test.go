package app

import (
	"bytes"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"testing"
)

// TestExtraArgsNeedThePassword: every route that sets a program's extra
// arguments (Settings, the instance editor, its VRAM check, a section and an
// import) asks for the admin's password (428) and refuses the blocked flags.
func TestExtraArgsNeedThePassword(t *testing.T) {
	rig := newUsersRig(t)
	admin, _, _ := withAdminAndUser(t, rig)
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.ManagerPort = 8080 // a config that loads, as every real one does
	rig.ws.Cfg.Mu.Unlock()

	// asks sends body, then with a wrong and the right password, and wants
	// 428, 403 and then ok.
	asks := func(what, method, path string, body map[string]any, ok int) {
		t.Helper()
		if code, out := admin.do(method, path, body); code != http.StatusPreconditionRequired || !strings.Contains(string(out), "extra arguments") {
			t.Fatalf("%s without the password: %d %s", what, code, out)
		}
		body["password"] = "wrong-password"
		if code, out := admin.do(method, path, body); code != http.StatusForbidden {
			t.Fatalf("%s with a wrong password: %d %s", what, code, out)
		}
		body["password"] = "root-password"
		if code, out := admin.do(method, path, body); code != ok {
			t.Fatalf("%s with the password: %d %s", what, code, out)
		}
		delete(body, "password")
	}

	// Settings: the global extra arguments.
	asks("settings", "PUT", "/api/settings", map[string]any{"extra_args_line": "-np 1"}, http.StatusOK)
	if got := strings.Join(*rig.ws.Cfg.GetSettings().ExtraArgs, " "); got != "-np 1" {
		t.Errorf("settings extra_args = %q", got)
	}
	if code, out := admin.do("PUT", "/api/settings", map[string]any{"extra_args_line": "-np 1", "ngl": 50}); code != http.StatusOK {
		t.Errorf("unchanged arguments need no password: %d %s", code, out)
	}
	if code, out := admin.do("PUT", "/api/settings", map[string]any{"extra_args_line": "--tools all", "password": "root-password"}); code != http.StatusBadRequest || !strings.Contains(string(out), "run commands") {
		t.Errorf("a blocked flag in settings: %d %s", code, out)
	}

	// The instance editor: a new instance with its own arguments, then a
	// change to them. An edit that leaves them out keeps them, without a
	// password.
	inst := map[string]any{"name": "n", "model": "/m.gguf", "port": 9050, "gpu_ids": []int{0}, "extra_args": []string{"-np", "2"}}
	asks("a new instance", "POST", "/api/config/instances", inst, http.StatusOK)
	inst["extra_args"] = []string{"-np", "3"}
	asks("an instance edit", "PUT", "/api/config/instances/n", inst, http.StatusOK)
	if code, out := admin.do("PUT", "/api/config/instances/n", map[string]any{"name": "n", "label": "N", "model": "/m.gguf", "port": 9050, "gpu_ids": []int{0}}); code != http.StatusOK {
		t.Errorf("an edit without extra_args: %d %s", code, out)
	}
	if ic, _ := findInstanceConf(rig.ws.Cfg.GetInstances(), "n"); ic.ExtraArgs == nil || strings.Join(*ic.ExtraArgs, " ") != "-np 3" {
		t.Errorf("instance extra_args = %v", ic.ExtraArgs)
	}
	inst["extra_args"] = []string{"--path", "/"}
	inst["password"] = "root-password"
	if code, out := admin.do("PUT", "/api/config/instances/n", inst); code != http.StatusBadRequest || !strings.Contains(string(out), "--path") {
		t.Errorf("a blocked flag in an instance: %d %s", code, out)
	}
	// The VRAM check runs llama-server with the draft's arguments: only the
	// saved ones go without a password, and blocked ones never.
	check := map[string]any{"name": "n", "model": "/m.gguf", "port": 9050, "gpu_ids": []int{0}, "extra_args": []string{"--log-file", "/tmp/x"}, "password": "root-password"}
	if code, out := admin.do("POST", "/api/config/instances/check?instance=n", check); code != http.StatusBadRequest || !strings.Contains(string(out), "--log-file") {
		t.Errorf("a blocked flag in the VRAM check: %d %s", code, out)
	}
	delete(check, "password")
	check["extra_args"] = []string{"-np", "8"}
	if code, out := admin.do("POST", "/api/config/instances/check?instance=n", check); code != http.StatusPreconditionRequired {
		t.Errorf("new arguments in the VRAM check: %d %s", code, out)
	}
	check["extra_args"] = []string{"-np", "3"}
	if code, out := admin.do("POST", "/api/config/instances/check?instance=n", check); code != http.StatusOK {
		t.Errorf("the saved arguments in the VRAM check: %d %s", code, out)
	}
	delete(check, "extra_args")
	if code, out := admin.do("POST", "/api/config/instances/check", check); code != http.StatusOK {
		t.Errorf("a new draft on the global arguments: %d %s", code, out)
	}

	// A section.
	asks("a section", "PUT", "/api/config/sections/image_recognition", map[string]any{"value": map[string]any{"enabled": false, "extra_args": []string{"-np", "1"}}}, http.StatusOK)

	// An import.
	importFile := func(file, password string) (int, string) {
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
	file := "server_bin: /bin/true\nextra_args: [-np, '4']\n"
	if code, out := importFile(file, ""); code != http.StatusPreconditionRequired || !strings.Contains(out, "extra arguments") {
		t.Fatalf("an import without the password: %d %s", code, out)
	}
	if code, out := importFile(file, "root-password"); code != http.StatusOK || strings.Join(*rig.ws.Cfg.GetSettings().ExtraArgs, " ") != "-np 4" {
		t.Fatalf("an import with it: %d %s", code, out)
	}
	// A blocked flag is refused before any password is asked for.
	if code, out := importFile("server_bin: /bin/true\nextra_args: [--tools, all]\n", ""); code != http.StatusBadRequest || !strings.Contains(out, "run commands") {
		t.Errorf("an import with a blocked flag: %d %s", code, out)
	}
}
