package app

import (
	"bytes"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/cookiejar"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// writeRunConfig writes a config with one auto_start fake instance.
func writeRunConfig(t *testing.T, managerPort int) (path string, rig *fakeRig) {
	t.Helper()
	hermeticCaches(t) // run() sweeps the HF cache on start
	rig = newFakeRig(t, "healthy", "boot")
	body := fmt.Sprintf(`server_bin: %s
manager_port: %d
gpu_backend: metal
host: 127.0.0.1
restart_delay: 50ms
instances:
  - name: boot
    model: /dev/null
    port: %d
    gpu_ids: [0]
    auto_start: true
    extra_args: ["--fake-mode", "healthy", "--fake-pid-dir", %q]
`, rig.cfg.ServerBin, managerPort, rig.cfg.Instances[0].Port, rig.pidDir)
	path = filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path, rig
}

// setUpAdmin does what the setup screen does on a freshly started AI Hub:
// makes the admin account. It returns a client signed in as it.
func setUpAdmin(t *testing.T, port string) *http.Client {
	t.Helper()
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar}
	resp, err := c.Post("http://127.0.0.1:"+port+"/api/users", "application/json",
		bytes.NewReader([]byte(`{"name":"root","password":"root-password","role":"admin"}`)))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("make the admin account: %d", resp.StatusCode)
	}
	return c
}

// TestRunFailsBeforeSpawningWhenPortTaken (P2): instances were started before
// the port was bound, so a taken port made main exit with auto_start
// llama-servers still running (and, outside systemd, orphaned).
func TestRunFailsBeforeSpawningWhenPortTaken(t *testing.T) {
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	path, rig := writeRunConfig(t, ln.Addr().(*net.TCPAddr).Port)

	if err := run(path, make(chan os.Signal, 1), nil); err == nil {
		t.Fatal("run succeeded on a taken port")
	}
	time.Sleep(200 * time.Millisecond)
	if live := rig.livePids(t); len(live) != 0 {
		t.Fatalf("llama-server spawned despite the bind failure: %v", live)
	}
}

// TestRunShutsDownCleanlyOnSignal drives the real entrypoint: boot starts the
// auto_start instance, a signal stops HTTP first, then every child.
func TestRunShutsDownCleanlyOnSignal(t *testing.T) {
	path, rig := writeRunConfig(t, fakes.FreePort(t))
	stop := make(chan os.Signal, 1)
	addrCh := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- run(path, stop, func(a string) { addrCh <- a }) }()

	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("run never became ready")
	}
	_, port, _ := net.SplitHostPort(addr)
	resp, err := http.Get("http://127.0.0.1:" + port + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("status before the admin account exists = %d", resp.StatusCode)
	}
	admin := setUpAdmin(t, port)
	resp, err = admin.Get("http://127.0.0.1:" + port + "/api/status")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	fakes.WaitFor(t, 3*time.Second, "auto_start instance", func() bool { return len(rig.livePids(t)) == 1 })

	stop <- syscall.SIGTERM
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after the signal")
	}
	if live := rig.livePids(t); len(live) != 0 {
		t.Fatalf("children alive after shutdown: %v", live)
	}
	if _, err := http.Get("http://127.0.0.1:" + port + "/api/status"); err == nil {
		t.Fatal("HTTP still served after shutdown")
	}
}

// TestRunRestartsWhenAskedFromSettings drives the real entrypoint: an admin's
// POST /api/restart stops every child and run returns errRestart, which Main
// answers by starting AI Hub again.
func TestRunRestartsWhenAskedFromSettings(t *testing.T) {
	path, rig := writeRunConfig(t, fakes.FreePort(t))
	stop := make(chan os.Signal, 1)
	addrCh := make(chan string, 1)
	done := make(chan error, 1)
	go func() { done <- run(path, stop, func(a string) { addrCh <- a }) }()
	var addr string
	select {
	case addr = <-addrCh:
	case err := <-done:
		t.Fatalf("run exited early: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("run never became ready")
	}
	_, port, _ := net.SplitHostPort(addr)
	admin := setUpAdmin(t, port)
	fakes.WaitFor(t, 3*time.Second, "auto_start instance", func() bool { return len(rig.livePids(t)) == 1 })
	resp, err := admin.Post("http://127.0.0.1:"+port+"/api/restart", "application/json", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("restart: %d", resp.StatusCode)
	}
	select {
	case err := <-done:
		if !errors.Is(err, errRestart) {
			t.Fatalf("run returned %v, want errRestart", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after the restart")
	}
	if live := rig.livePids(t); len(live) != 0 {
		t.Fatalf("children alive after the restart's shutdown: %v", live)
	}
}
