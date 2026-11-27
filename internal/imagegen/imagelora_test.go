package imagegen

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

// fakeHF serves files by "repo/resolve/rev/path" in place of HuggingFace.
func fakeHF(t *testing.T, files map[string][]byte) func(flag, repo, rev, p string) config.ImageFile {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := files[strings.TrimPrefix(r.URL.Path, "/")]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(srv.Close)
	old := hfcache.HfResolveBase
	hfcache.HfResolveBase = srv.URL
	t.Cleanup(func() { hfcache.HfResolveBase = old })
	return func(flag, repo, rev, p string) config.ImageFile {
		b := files[repo+"/resolve/"+rev+"/"+p]
		return config.ImageFile{Flag: flag, Repo: repo, Rev: rev, Path: p, Size: int64(len(b)), SHA256: sha(b)}
	}
}

func TestImageGenDownloadsAndStagesLoRAs(t *testing.T) {
	t.Setenv("HF_HUB_CACHE", filepath.Join(t.TempDir(), "hub"))
	f := fakeHF(t, map[string][]byte{"o/d/resolve/r1/d.gguf": []byte("diffusion"), "o/v/resolve/r2/v.safetensors": []byte("vae"),
		"o/t/resolve/r3/t.gguf": []byte("text encoder"), "o/lora/resolve/r9/style.safetensors": []byte("a style lora")})
	config.ImagePresets["test"] = config.ImagePreset{Label: "Test", Ref: "o/d:Q8_0", License: "test", Steps: 2, CFG: 1, Sampler: "euler", Align: 16, Edit: config.EditYes,
		Files: []config.ImageFile{f("--diffusion-model", "o/d", "r1", "d.gguf"), f("--vae", "o/v", "r2", "v.safetensors"), f("--llm", "o/t", "r3", "t.gguf")}}
	config.ImageLoRAs["test-style"] = config.ImageLoRA{Label: "Test style", Fits: []string{"test"}, Weight: 0.8, License: "test", File: f("", "o/lora", "r9", "style.safetensors")}
	t.Cleanup(func() { delete(config.ImagePresets, "test"); delete(config.ImageLoRAs, "test-style") })
	oldPoll := supervisor.StartingPollInterval
	supervisor.StartingPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { supervisor.StartingPollInterval = oldPoll })
	dir := filepath.Join(t.TempDir(), "loras")
	cfg := newFakeRig(t, "healthy").cfg
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: fakes.FakeServerBin(t), Model: "test", Port: fakes.FreePort(t), LoraDir: dir, LoRAs: []string{"test-style"}}
	mgr := supervisor.NewManager(cfg)
	t.Cleanup(mgr.Shutdown)
	g := NewImageGen(cfg.ImageGeneration, mgr)
	t.Cleanup(g.Close)
	g.Boot()
	inst := mgr.Get(config.ImageGenName)
	fakes.WaitFor(t, 10*time.Second, "image-gen to download, stage and run", func() bool { return inst.State() == supervisor.StateRunning })
	if got, err := os.ReadFile(filepath.Join(dir, config.LoraSubdir, config.ImageGenName, "test-style.safetensors")); err != nil || string(got) != "a style lora" {
		t.Errorf("staged LoRA: %q %v", got, err)
	}
	if logs := strings.Join(inst.Logs(), "\n"); !strings.Contains(logs, "fetched style.safetensors") || !strings.Contains(logs, "LoRA folder "+dir+" is ready") {
		t.Errorf("log:\n%s", logs)
	}
	st := g.Status()[0]
	if st.LoraDir != dir || len(st.LoRAs) != 1 || st.LoRAs[0].Name != "Test style" || st.LoRAs[0].Weight != 0.8 {
		t.Errorf("status: %+v", st)
	}
	if g.Fetch(config.ImageGenName) {
		t.Error("a ready model must start without another download")
	}
}
