package enhancer

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func newTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		ServerBin:           "/bin/true",
		ManagerPort:         0,
		RestartDelay:        config.Duration{Duration: 1 * time.Second},
		MaxRestarts:         1,
		HealthCheckInterval: config.Duration{Duration: 1 * time.Second},
		GPUBackend:          "vulkan",
		Host:                "127.0.0.1",
		NGL:                 99,
		ContextLength:       2048,
		AllowedHosts:        []string{"example.com"}, // httptest.NewRequest's default Host
		Path:                path,
	}
	if err := os.WriteFile(path, []byte("server_bin: /bin/true\n"), 0640); err != nil {
		t.Fatal(err)
	}
	return cfg
}
