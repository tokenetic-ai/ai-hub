package app

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// readOnlyConfigDir makes saves fail (the atomic write needs a temp file in the
// config directory) and restores permissions afterwards.
func readOnlyConfigDir(t *testing.T, path string) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(dir, 0o700) })
}

// TestDeleteEndpointKeepsInstanceWhenSaveFails: the handler used to stop the
// process before the config delete, which could then fail.
func TestDeleteEndpointKeepsInstanceWhenSaveFails(t *testing.T) {
	rig := newFakeRig(t, "healthy", "a")
	ws := newFakeWebServer(t, rig)
	if err := ws.Mgr.StartInstance("a"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 2*time.Second, "running process", func() bool { return ws.Mgr.Get("a").CurrentPid() != 0 })
	pid := ws.Mgr.Get("a").CurrentPid()
	readOnlyConfigDir(t, rig.cfg.Path)

	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/api/config/instances/a", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("got %d, want 500", rr.Code)
	}
	if inst := ws.Mgr.Get("a"); inst == nil || inst.CurrentPid() != pid {
		t.Fatal("instance was stopped although its deletion could not be saved")
	}
}

func TestSettingsEndpointReportsHandEditConflict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("server_bin: /bin/true\nallowed_hosts: [example.com]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	ws := NewWebServer(supervisor.NewManager(cfg), cfg, hfcache.NewDownloadManager())
	if err := os.WriteFile(path, []byte("server_bin: /bin/true\nngl: 1\nallowed_hosts: [example.com]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"ngl":5}`)))
	if rr.Code != http.StatusConflict {
		t.Fatalf("got %d, want 409; body=%s", rr.Code, rr.Body.String())
	}
}
