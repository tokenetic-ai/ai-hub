package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/catalog"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

const catRev = "0123456789abcdef0123456789abcdef01234567"

// catalogRig: signed-in accounts, the fake llama-server as the model program,
// a fake Hugging Face serving a tiny "model" and its vision projector, a
// two-model list (one that fits an 8 GB card, one that doesn't) and an 8 GB
// NVIDIA card.
func catalogRig(t *testing.T, extra ...string) (*chatAPIRig, *browser, *browser) {
	t.Helper()
	body, proj := "GGUF a tiny fake model", "GGUF a tiny vision projector"
	hf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/unsloth/tiny-GGUF/resolve/" + catRev + "/tiny-Q4_K_M.gguf":
			w.Write([]byte(body))
		case "/unsloth/tiny-GGUF/resolve/" + catRev + "/mmproj-F16.gguf":
			w.Write([]byte(proj))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(hf.Close)
	oldBase := hfcache.HfResolveBase
	hfcache.HfResolveBase = hf.URL
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	sum := func(s string) string { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
	file := func(path, sha string, size int) map[string]any {
		return map[string]any{"path": path, "sha256": sha, "size": size}
	}
	model := func(id, name string, f map[string]any) map[string]any {
		return map[string]any{"id": id, "repo": "unsloth/" + id + "-GGUF", "rev": catRev, "name": name, "family": name, "maker": "Qwen",
			"license": "apache-2.0", "downloads": 100000, "created": "2026-11-01", "params_b": 0.1, "context_length": 4096,
			"block_count": 2, "attention_head_count_kv": 1, "attention_key_length": 64, "attention_value_length": 64, "recurrent_state_bytes": 0,
			"variants": []any{map[string]any{"bits": "4-bit", "quant": "Q4_K_M", "size_bytes": f["size"], "files": []any{f}}}}
	}
	tiny := model("tiny", "Tiny", file("tiny-Q4_K_M.gguf", sum(body), len(body)))
	tiny["vision"], tiny["projector"] = true, file("mmproj-F16.gguf", sum(proj), len(proj))
	huge := model("huge", "Huge", file("huge-Q4_K_M.gguf", strings.Repeat("ab", 32), 200<<30))
	cj, _ := json.Marshal(map[string]any{"source": map[string]any{"provider": "Unsloth", "url": "https://huggingface.co/unsloth", "fetched": "2026-11-30"},
		"models": []any{tiny, huge}})
	oldLoad, oldHW, oldWait := loadCatalog, hostHardware, catalogStartWait
	loadCatalog = func() (*catalog.Catalog, error) { return catalog.Parse(cj) }
	hostHardware = func(*WebServer) catalog.Hardware {
		return catalog.Hardware{Backend: "cuda", GPUs: []catalog.GPU{{Index: 0, Name: "NVIDIA RTX 4060", MemMB: 8 << 10}}, RAMMB: 32 << 10, Arch: "amd64"}
	}
	catalogStartWait = 10 * time.Second
	t.Cleanup(func() {
		hfcache.HfResolveBase, loadCatalog, hostHardware, catalogStartWait = oldBase, oldLoad, oldHW, oldWait
	})

	rig := newChatAPIRigWith(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {}, func(cfg *config.Config) {
		cfg.ServerBin = fakes.FakeServerBin(t)
		cfg.RestartDelay = config.Duration{Duration: 50 * time.Millisecond}
		cfg.MaxRestarts = 1
		cfg.HealthCheckInterval = config.Duration{Duration: 50 * time.Millisecond}
		cfg.ExtraArgs = extra
	})
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	// The models it starts stop with the test, so the next one's ports are
	// free (it starts from the same ones).
	t.Cleanup(rig.ws.Mgr.Shutdown)
	admin, bob, _ := withAdminAndUser(t, rig)
	return rig, admin, bob
}

func waitJob(t *testing.T, rig *chatAPIRig) hfcache.DownloadStatus {
	t.Helper()
	var st hfcache.DownloadStatus
	fakes.WaitFor(t, 15*time.Second, "the setup to finish", func() bool {
		st = rig.ws.dlm.GetStatus()
		return st.Status != "" && st.Status != "downloading"
	})
	return st
}

// TestCatalogList: the admin sees this machine, the pick and every model,
// each quantization with what fits; users can't see it.
func TestCatalogList(t *testing.T) {
	_, admin, bob := catalogRig(t)
	code, out := admin.do("GET", "/api/catalog", nil)
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	var got struct {
		Hardware struct {
			Class      string  `json:"class"`
			CapacityGB float64 `json:"capacity_gb"`
		}
		Picks  []catalogModel
		Models []catalogModel
		Source map[string]string
	}
	json.Unmarshal(out, &got)
	if got.Hardware.Class != "discrete" || got.Hardware.CapacityGB != 8 || got.Source["provider"] != "Unsloth" {
		t.Errorf("hardware %+v, source %v", got.Hardware, got.Source)
	}
	if len(got.Picks) != 1 || got.Picks[0].ID != "tiny" || got.Picks[0].Best != "Q4_K_M" || !strings.Contains(got.Picks[0].Reason, "8 GB graphics card") ||
		!got.Picks[0].Commercial || !got.Picks[0].Vision || got.Picks[0].URL != "https://huggingface.co/unsloth/tiny-GGUF" {
		t.Errorf("picks %+v", got.Picks)
	}
	if len(got.Models) != 2 {
		t.Fatalf("models %+v", got.Models)
	}
	tv := got.Models[0].Variants[0]
	if !tv.Fits || tv.Context != 4096 || tv.Downloaded || tv.Instance != "" {
		t.Errorf("tiny %+v", tv)
	}
	if got.Models[1].Best != "" || got.Models[1].Variants[0].Fits {
		t.Errorf("huge %+v", got.Models[1])
	}
	if code, _ := bob.do("GET", "/api/catalog", nil); code != http.StatusForbidden {
		t.Errorf("a user sees the catalog: %d", code)
	}
	if code, _ := bob.do("POST", "/api/catalog/install", map[string]string{"id": "tiny"}); code != http.StatusForbidden {
		t.Errorf("a user installs a model: %d", code)
	}
}

// TestCatalogInstall: one click downloads the model and its vision
// projector (pinned, checked) and makes it an Always-on "assistant" that
// starts with the global extra args and --mmproj; a second one gets the next free name; a model that
// doesn't fit, or a quantization it hasn't, is refused before any download.
func TestCatalogInstall(t *testing.T) {
	rig, admin, _ := catalogRig(t, "-fa", "on")
	if code, out := admin.do("POST", "/api/catalog/install", map[string]string{"id": "huge"}); code != http.StatusConflict || !strings.Contains(string(out), "doesn't fit") {
		t.Errorf("huge: %d %s", code, out)
	}
	if code, out := admin.do("POST", "/api/catalog/install", map[string]string{"id": "tiny", "quant": "Q8_0"}); code != http.StatusNotFound {
		t.Errorf("no such quant: %d %s", code, out)
	}
	code, out := admin.do("POST", "/api/catalog/install", map[string]string{"id": "tiny", "quant": "Q4_K_M"})
	if code != http.StatusAccepted {
		t.Fatalf("%d %s", code, out)
	}
	if st := waitJob(t, rig); st.Status != "done" {
		t.Fatalf("setup: %+v", st)
	}
	ic, ok := findInstanceConf(rig.ws.Cfg.GetInstances(), "assistant")
	if !ok {
		t.Fatal("no assistant instance")
	}
	if ic.Label != "Assistant" || ic.LoadModeOrDefault() != config.LoadAlways || ic.ContextLength == nil || *ic.ContextLength != 4096 ||
		!strings.Contains(ic.Model, "snapshots/"+catRev+"/tiny-Q4_K_M.gguf") || ic.Jinja == nil || !*ic.Jinja || len(ic.GPUIDs) != 1 || ic.GPUIDs[0] != 0 {
		t.Errorf("instance %+v", ic)
	}
	if ic.ExtraArgs == nil || len(*ic.ExtraArgs) != 4 || (*ic.ExtraArgs)[0] != "-fa" || (*ic.ExtraArgs)[2] != "--mmproj" || !strings.HasSuffix((*ic.ExtraArgs)[3], "snapshots/"+catRev+"/mmproj-F16.gguf") {
		t.Errorf("extra args %v (the global ones, then the projector)", ic.ExtraArgs)
	}
	if inst := rig.ws.Mgr.Get("assistant"); inst == nil || inst.State() != supervisor.StateRunning {
		t.Error("the assistant isn't running")
	}
	var list struct{ Models []catalogModel }
	_, out = admin.do("GET", "/api/catalog", nil)
	json.Unmarshal(out, &list)
	if v := list.Models[0].Variants[0]; !v.Downloaded || v.Instance != "assistant" || list.Models[0].Instance != "assistant" {
		t.Errorf("after install: %+v", list.Models[0])
	}
	// Again, with no quant: the one offered first; the file is there; the
	// name and port are the next free ones.
	if code, out := admin.do("POST", "/api/catalog/install", map[string]string{"id": "tiny"}); code != http.StatusAccepted {
		t.Fatalf("%d %s", code, out)
	}
	waitJob(t, rig)
	ic2, ok := findInstanceConf(rig.ws.Cfg.GetInstances(), "assistant-2")
	if !ok || ic2.Label != "Tiny" || ic2.Port == ic.Port {
		t.Errorf("second: %+v (first port %d)", ic2, ic.Port)
	}
	if code, _ := admin.do("POST", "/api/catalog/install", map[string]string{"id": "nope"}); code != http.StatusNotFound {
		t.Errorf("unknown model: %d", code)
	}
}

// TestCatalogTooOldLlamaServer: a model the llama-server doesn't know says
// to update llama.cpp.
func TestCatalogTooOldLlamaServer(t *testing.T) {
	rig, admin, _ := catalogRig(t, "--fake-mode", "unknown-arch")
	if code, out := admin.do("POST", "/api/catalog/install", map[string]string{"id": "tiny"}); code != http.StatusAccepted {
		t.Fatalf("%d %s", code, out)
	}
	st := waitJob(t, rig)
	if st.Status != "failed" || !strings.Contains(strings.Join(st.Logs, "\n"), "update llama.cpp") {
		t.Errorf("status %+v", st)
	}
}

func TestFreePortAndName(t *testing.T) {
	rig, _, _ := catalogRig(t)
	// A port another program listens on is skipped.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busy := ln.Addr().(*net.TCPAddr).Port
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.Instances = append(rig.ws.Cfg.Instances, config.InstanceConf{Name: "z", Model: "/m.gguf", Port: busy - 1, GPUIDs: []int{0}})
	rig.ws.Cfg.Mu.Unlock()
	if p := rig.ws.freePort(); p == busy || p == busy-1 || p < busy {
		t.Errorf("port %d (busy %d)", p, busy)
	}
	if n := rig.ws.freeInstanceName("c"); n != "c-2" {
		t.Errorf("name %q", n)
	}

}
