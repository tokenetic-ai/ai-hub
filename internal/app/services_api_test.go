//go:build unix

package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// stubDocker puts a docker on PATH that records its calls (and whether it
// got SEARXNG_SECRET) in the returned log, and answers as FAKE_STATE,
// FAKE_UP and FAKE_OUT say.
func stubDocker(t *testing.T) (log string) {
	t.Helper()
	dir := t.TempDir()
	log = filepath.Join(dir, "calls.log")
	script := `#!/bin/sh
echo "docker $* secret=${SEARXNG_SECRET:+set}" >> "` + log + `"
case "$1" in
inspect)
  case "$FAKE_STATE" in
  missing) echo "Error: No such object: x" >&2; exit 1;;
  down) echo "Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?" >&2; exit 1;;
  *) echo "$FAKE_STATE";;
  esac;;
compose)
  [ -n "$FAKE_OUT" ] && echo "$FAKE_OUT" >&2
  exit "${FAKE_UP:-0}";;
esac
`
	if err := fakes.WriteExec(filepath.Join(dir, "docker"), script); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_STATE", "missing")
	return log
}

type servicesView struct {
	Docker      bool                     `json:"docker"`
	DockerError string                   `json:"docker_error"`
	Services    map[string]serviceStatus `json:"services"`
}

func TestStartServicesWithDocker(t *testing.T) {
	calls := stubDocker(t)
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.ManagerPort = 8080
	rig.ws.Cfg.Mu.Unlock()
	secrets, err := config.LoadSecrets(rig.ws.Cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	rig.ws.secrets = secrets
	// Tika "answers" at a test server instead of 127.0.0.1:9998.
	tika := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("This is Tika Server")) }))
	defer tika.Close()
	oldURL := dockerServices["tika"].URL
	dockerServices["tika"].URL = tika.URL
	t.Cleanup(func() { dockerServices["tika"].URL = oldURL })

	view := func() servicesView {
		code, out := admin.do("GET", "/api/services", nil)
		var v servicesView
		if code != http.StatusOK || json.Unmarshal(out, &v) != nil {
			t.Fatalf("services: %d %s", code, out)
		}
		return v
	}
	if v := view(); !v.Docker || v.Services["tika"].State != "missing" || v.Services["searxng"].Label != "SearXNG" {
		t.Fatalf("before: %+v", v)
	}
	if code, _ := bob.do("POST", "/api/services/tika/start", nil); code != http.StatusForbidden {
		t.Errorf("a user started a service: %d", code)
	}
	if code, out := admin.do("POST", "/api/services/tika/start", nil); code != http.StatusAccepted {
		t.Fatalf("start: %d %s", code, out)
	}
	var job *serviceJob
	fakes.WaitFor(t, 5*time.Second, "tika started", func() bool { job = view().Services["tika"].Job; return job != nil && !job.Running })
	if job.Error != "" || !strings.Contains(job.Step, "Restart AI Hub") {
		t.Fatalf("job %+v", job)
	}
	if !rig.ws.Cfg.Tika.Enabled || rig.ws.Cfg.Tika.URL != tika.URL || !rig.ws.restartNeeded() {
		t.Errorf("tika not turned on: %+v", rig.ws.Cfg.Tika)
	}
	dir := rig.ws.servicesDir()
	for _, f := range []string{"docker-compose.yml", "searxng/settings.yml"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("%s not written: %v", f, err)
		}
	}
	log, _ := os.ReadFile(calls)
	if !strings.Contains(string(log), "docker compose -f "+filepath.Join(dir, "docker-compose.yml")+" -p ai-hub up -d tika secret=set") {
		t.Errorf("calls:\n%s", log)
	}
	if v, ok := secrets.Get(searxngSecretName); !ok || len(v) != 64 {
		t.Errorf("SearXNG's secret wasn't made: %q", v)
	}

	// Stopping.
	if code, _ := admin.do("POST", "/api/services/tika/stop", nil); code != http.StatusAccepted {
		t.Fatalf("stop: %d", code)
	}
	fakes.WaitFor(t, 5*time.Second, "tika stopped", func() bool { job = view().Services["tika"].Job; return job != nil && !job.Running })
	if job.Error != "" || job.Action != "stop" {
		t.Errorf("stop job %+v", job)
	}
	if log, _ := os.ReadFile(calls); !strings.Contains(string(log), "-p ai-hub stop tika") {
		t.Errorf("calls:\n%s", log)
	}

	// Docker refusing: a taken port, and Docker not running.
	t.Setenv("FAKE_UP", "1")
	t.Setenv("FAKE_OUT", "Error response from daemon: Bind for 127.0.0.1:8888 failed: port is already allocated")
	admin.do("POST", "/api/services/searxng/start", nil)
	fakes.WaitFor(t, 5*time.Second, "searxng failed", func() bool { job = view().Services["searxng"].Job; return job != nil && !job.Running })
	if !strings.Contains(job.Error, "port is taken") || rig.ws.Cfg.WebTools.Search.Enabled {
		t.Errorf("a taken port: %+v", job)
	}
	t.Setenv("FAKE_STATE", "down")
	if v := view(); !strings.Contains(v.DockerError, "Docker isn't running") {
		t.Errorf("docker down: %+v", v)
	}
	if code, _ := admin.do("POST", "/api/services/nope/start", nil); code != http.StatusNotFound {
		t.Errorf("an unknown service: %d", code)
	}
}
