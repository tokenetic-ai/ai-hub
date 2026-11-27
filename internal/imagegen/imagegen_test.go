package imagegen

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// testPreset serves three small files from a fake HuggingFace and registers
// a preset for them; corrupt names a file whose hash won't match.
func testPreset(t *testing.T, corrupt string) (config.ImagePreset, *int) {
	t.Helper()
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	files := map[string][]byte{"o/diff/resolve/r1/d.gguf": []byte("diffusion"), "o/vae/resolve/r2/sub/v.safetensors": []byte("vae!"), "o/te/resolve/r3/t.gguf": []byte("text encoder")}
	var mu sync.Mutex
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		hits++
		mu.Unlock()
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	old := hfcache.HfResolveBase
	hfcache.HfResolveBase = srv.URL
	t.Cleanup(func() { hfcache.HfResolveBase = old })
	f := func(flag, repo, rev, p string) config.ImageFile {
		b := files[repo+"/resolve/"+rev+"/"+p]
		sum := sha(b)
		if p == corrupt {
			sum = sha([]byte("something else"))
		}
		return config.ImageFile{Flag: flag, Repo: repo, Rev: rev, Path: p, Size: int64(len(b)), SHA256: sum}
	}
	p := config.ImagePreset{Label: "Test Model", Ref: "o/diff:Q8_0", Steps: 2, CFG: 1, Sampler: "euler", Files: []config.ImageFile{
		f("--diffusion-model", "o/diff", "r1", "d.gguf"), f("--vae", "o/vae", "r2", "sub/v.safetensors"), f("--llm", "o/te", "r3", "t.gguf")}}
	config.ImagePresets["test"] = p
	t.Cleanup(func() { delete(config.ImagePresets, "test") })
	oldPoll := supervisor.StartingPollInterval
	supervisor.StartingPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { supervisor.StartingPollInterval = oldPoll })
	return p, &hits
}

func TestImageGenDownloadsChecksAndStarts(t *testing.T) {
	p, hits := testPreset(t, "")
	cfg := newFakeRig(t, "healthy").cfg
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: fakes.FakeServerBin(t), Model: "test", Port: fakes.FreePort(t)}
	mgr := supervisor.NewManager(cfg)
	t.Cleanup(mgr.Shutdown)
	g := NewImageGen(cfg.ImageGeneration, mgr)
	t.Cleanup(g.Close)
	g.Boot()
	inst := mgr.Get(config.ImageGenName)
	fakes.WaitFor(t, 10*time.Second, "image-gen to download and run", func() bool { return inst.State() == supervisor.StateRunning })
	for _, f := range p.Files {
		local, ok := f.LocalPath()
		if !ok || !strings.Contains(local, filepath.Join("snapshots", f.Rev)) {
			t.Errorf("%s not in the hub cache at its commit: %q", f.Path, local)
		}
		if _, err := os.Stat(local + ".incomplete"); !os.IsNotExist(err) {
			t.Errorf("%s left its temp file behind", f.Path)
		}
	}
	if logs := strings.Join(inst.Logs(), "\n"); !strings.Contains(logs, "fetched d.gguf") || !strings.Contains(logs, "fetched t.gguf") {
		t.Errorf("the download isn't in image-gen's log:\n%s", logs)
	}
	if st := g.Status()[0]; st.State != supervisor.StateRunning || st.Model != "Test Model" || st.Download != nil {
		t.Errorf("status: %+v", st)
	}
	if g.Fetch(config.ImageGenName) || *hits != 3 {
		t.Errorf("files already on disk were fetched again (%d requests)", *hits)
	}
}

func TestImageGenRejectsACorruptDownload(t *testing.T) {
	p, _ := testPreset(t, "sub/v.safetensors")
	cfg := newFakeRig(t, "healthy").cfg
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: fakes.FakeServerBin(t), Model: "test", Port: fakes.FreePort(t)}
	mgr := supervisor.NewManager(cfg)
	t.Cleanup(mgr.Shutdown)
	g := NewImageGen(cfg.ImageGeneration, mgr)
	t.Cleanup(g.Close)
	g.Boot()
	fakes.WaitFor(t, 5*time.Second, "the download to fail", func() bool { return strings.Contains(g.Status()[0].Error, "corrupt") })
	if st := g.Status()[0]; st.State != supervisor.StateStopped || !strings.Contains(st.Error, "v.safetensors") {
		t.Errorf("status after a bad file: %+v", st)
	}
	if _, ok := p.Files[1].LocalPath(); ok {
		t.Error("a file with the wrong hash was kept")
	}
	if _, ok := p.Files[0].LocalPath(); !ok {
		t.Error("the good file before it should be kept")
	}
	if !g.Fetch(config.ImageGenName) {
		t.Error("starting image-gen again must retry the download")
	}
}

func TestFitImageSize(t *testing.T) {
	for _, tc := range []struct{ w, h, area, align, ww, wh int }{
		{200, 100, 1024 * 1024, 16, 1456, 720},
		{100, 200, 1024 * 1024, 32, 736, 1440},
		{640, 480, 768 * 768, 16, 880, 672},
		{4000, 100, 1024 * 1024, 16, 2048, 256}, // clamped to 256..2048
	} {
		w, h, ok := FitImageSize(widePNG(tc.w, tc.h), tc.area, tc.align)
		if !ok || w != tc.ww || h != tc.wh {
			t.Errorf("%dx%d at %d px: %dx%d, want %dx%d", tc.w, tc.h, tc.area, w, h, tc.ww, tc.wh)
		}
	}
	if _, _, ok := FitImageSize([]byte("not an image"), 1<<20, 16); ok {
		t.Error("an unreadable picture must keep the chosen size")
	}
}

func TestImageGenSharedFileDownloadsOnce(t *testing.T) {
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	files := map[string][]byte{"o/a/resolve/r1/a.gguf": []byte("model a"), "o/b/resolve/r2/b.gguf": []byte("model b"),
		"o/vae/resolve/r3/vae.safetensors": []byte("shared vae"), "o/te/resolve/r4/te.gguf": []byte("shared te")}
	var mu sync.Mutex
	hits := map[string]int{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	old := hfcache.HfResolveBase
	hfcache.HfResolveBase = srv.URL
	t.Cleanup(func() { hfcache.HfResolveBase = old })
	oldPoll := supervisor.StartingPollInterval
	supervisor.StartingPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { supervisor.StartingPollInterval = oldPoll })
	f := func(flag, repo, rev, p string) config.ImageFile {
		b := files[repo+"/resolve/"+rev+"/"+p]
		return config.ImageFile{Flag: flag, Repo: repo, Rev: rev, Path: p, Size: int64(len(b)), SHA256: sha(b)}
	}
	vae, te := f("--vae", "o/vae", "r3", "vae.safetensors"), f("--llm", "o/te", "r4", "te.gguf")
	for key, model := range map[string]config.ImageFile{"test-a": f("--diffusion-model", "o/a", "r1", "a.gguf"), "test-b": f("--diffusion-model", "o/b", "r2", "b.gguf")} {
		config.ImagePresets[key] = config.ImagePreset{Label: key, Ref: key, License: "test", Files: []config.ImageFile{model, vae, te}, Steps: 2, CFG: 1, Sampler: "euler", Align: 16, Edit: config.EditYes}
		t.Cleanup(func() { delete(config.ImagePresets, key) })
	}
	cfg := newFakeRig(t, "healthy").cfg
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: fakes.FakeServerBin(t), Models: []config.ImageModelConf{
		{Model: "test-a", Port: fakes.FreePort(t)}, {Model: "test-b", Port: fakes.FreePort(t)}}}
	mgr := supervisor.NewManager(cfg)
	t.Cleanup(mgr.Shutdown)
	g := NewImageGen(cfg.ImageGeneration, mgr)
	t.Cleanup(g.Close)
	g.Boot()
	fakes.WaitFor(t, 10*time.Second, "both image models to run", func() bool {
		return mgr.Get("test-a").State() == supervisor.StateRunning && mgr.Get("test-b").State() == supervisor.StateRunning
	})
	mu.Lock()
	defer mu.Unlock()
	for p, n := range hits {
		if n != 1 {
			t.Errorf("%s fetched %d times", p, n)
		}
	}
	if len(hits) != 4 {
		t.Errorf("fetched %v", hits)
	}
}
