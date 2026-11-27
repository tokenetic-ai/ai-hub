package imagegen

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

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

func sha(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func widePNG(w, h int) []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, w, h)))
	return b.Bytes()
}
