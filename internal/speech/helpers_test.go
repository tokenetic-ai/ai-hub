package speech

import (
	"crypto/sha256"
	"encoding/hex"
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

const longReply = "The first sentence is short. The second one says a little more about the topic. " +
	"A third sentence follows, so the first part fills up. Here is a fourth sentence with some more words in it. " +
	"The fifth sentence keeps going, because a real answer is often long. Sentence six adds yet another idea to the reply. " +
	"Seven is here too, with a number like 3.14 inside it. The eighth sentence is nearly the last one. " +
	"And the ninth one ends the paragraph. A tenth sentence makes sure there are several parts to play."
