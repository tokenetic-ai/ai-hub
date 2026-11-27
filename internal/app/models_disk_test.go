package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
)

func TestModelsAPIReportsDisks(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("LLAMA_CACHE", "")
	t.Setenv("HF_HUB_CACHE", filepath.Join(home, "hub"))
	dir := filepath.Join(home, "models")
	os.MkdirAll(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "m-Q4_K_M.gguf"), make([]byte, 2<<20), 0o644)

	ws, cfg := newTestServer(t)
	cfg.ModelDirs = []string{dir}
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/models", nil))
	var got struct {
		Models []hfcache.CachedModel `json:"models"`
		Disks  []hfcache.DiskUsage   `json:"disks"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(rr.Body.String())
	}
	if len(got.Disks) != 1 || !got.Disks[0].Downloads || got.Disks[0].ModelsMB != 2 {
		t.Fatalf("disks %+v", got.Disks)
	}
	if len(got.Models) != 1 || got.Models[0].Disk != 0 {
		t.Errorf("models %+v", got.Models)
	}
}
