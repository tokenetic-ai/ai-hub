package hfcache

import (
	"os"
	"path/filepath"
	"testing"
)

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

func mustWriteFile(t *testing.T, p string, size int) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
}
