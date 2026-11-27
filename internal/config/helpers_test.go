package config

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func fp(v float64) *float64 { return &v }

func ip(v int) *int { return &v }

func writeConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(body), 0640); err != nil {
		t.Fatal(err)
	}
	return path
}

const validBase = "server_bin: /usr/bin/true\n"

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

func writeFile(t *testing.T, p, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func placeFile(t *testing.T, f ImageFile, rev string, size int64) {
	t.Helper()
	p := filepath.Join(f.SnapshotDir(rev), filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := fh.Truncate(size); err != nil {
		t.Fatal(err)
	}
	fh.Close()
}

// loraRig is an image model with built-in LoRAs in a temporary hub cache and
// a LoRA folder of its own.
func loraRig(t *testing.T, model string, builtins ...string) (ImageEntry, string) {
	t.Helper()
	hub := filepath.Join(t.TempDir(), "hub")
	t.Setenv("HF_HUB_CACHE", hub)
	dir := filepath.Join(t.TempDir(), "loras")
	c := ImageGenConf{Enabled: true, ServerBin: "/bin/true", Models: []ImageModelConf{{Model: model, LoraDir: dir, LoRAs: builtins}}}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	return c.Entries()[0], dir
}

func decodeAndValidate(s string) (*Config, error) {
	cfg, err := DecodeConfig([]byte(s))
	if err != nil {
		return nil, err
	}
	return cfg, cfg.Validate()
}

// hermeticCaches points every cache location the scanners read at empty temp
// dirs, so tests never see (or delete from) the developer's real caches.
func hermeticCaches(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("HF_HOME", filepath.Join(home, "hf"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, "xdg"))
	t.Setenv("HUGGINGFACE_HUB_CACHE", "")
	t.Setenv("HF_HUB_CACHE", "")
	t.Setenv("LLAMA_CACHE", "")
	return home
}

func keyStrings(keys []APIKey) []string {
	out := []string{}
	for _, k := range keys {
		out = append(out, k.Key)
	}
	return out
}

func intp(n int) *int { return &n }

func newTestConfig(t *testing.T) *Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := &Config{
		ServerBin:           "/bin/true",
		ManagerPort:         0,
		RestartDelay:        Duration{1 * time.Second},
		MaxRestarts:         1,
		HealthCheckInterval: Duration{1 * time.Second},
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
