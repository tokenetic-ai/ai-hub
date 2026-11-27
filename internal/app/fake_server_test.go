package app

import (
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

func TestMain(m *testing.M) {
	fakes.ServeIfFake()
	if dir := os.Getenv(uiRigEnv); dir != "" {
		runUIRig(dir)
		os.Exit(0)
	}
	if os.Getenv(toolsRigEnv) != "" {
		runToolsRig()
		os.Exit(0)
	}
	auth.Pbkdf2Iter = 1000 // passwords hash in microseconds, not a fifth of a second
	cleanup := fakes.Setup()
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type fakeRig struct {
	cfg    *config.Config
	pidDir string
}

// newFakeRig builds a Config with one instance per name, each running the fake
// server in the given mode on its own free port.
func newFakeRig(t *testing.T, mode string, names ...string) *fakeRig {
	t.Helper()
	dir := t.TempDir()
	pidDir := filepath.Join(dir, "pids")
	if err := os.Mkdir(pidDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ServerBin:           fakes.FakeServerBin(t),
		RestartDelay:        config.Duration{Duration: 50 * time.Millisecond},
		MaxRestarts:         5,
		HealthCheckInterval: config.Duration{Duration: 30 * time.Second},
		HealthCheckTimeout:  config.Duration{Duration: time.Second},
		GPUBackend:          "metal",
		Host:                "127.0.0.1",
		NGL:                 1,
		ContextLength:       128,
		Path:                filepath.Join(dir, "config.yaml"),
	}
	for _, name := range names {
		extra := []string{"--fake-mode", mode, "--fake-pid-dir", pidDir}
		cfg.Instances = append(cfg.Instances, config.InstanceConf{
			Name: name, Model: "/dev/null", Port: fakes.FreePort(t), GPUIDs: []int{0}, ExtraArgs: &extra,
		})
	}
	return &fakeRig{cfg: cfg, pidDir: pidDir}
}

// livePids returns the fake servers that have been started and not yet reaped.
func (r *fakeRig) livePids(t *testing.T) []int {
	t.Helper()
	entries, err := os.ReadDir(r.pidDir)
	if err != nil {
		t.Fatal(err)
	}
	var live []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if syscall.Kill(pid, 0) == nil {
			live = append(live, pid)
		}
	}
	return live
}
