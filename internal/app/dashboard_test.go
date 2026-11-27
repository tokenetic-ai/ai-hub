package app

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/funnel"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// dashRig is a v1Rig whose fake llama-server answers like the real one: usage
// and timings, streamed or not, or a 500 for "model":"fail" requests.
func newDashRig(t *testing.T) *v1Rig {
	t.Helper()
	return newV1Rig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if msgs, _ := body["messages"].([]any); len(msgs) > 0 {
			if m, _ := msgs[len(msgs)-1].(map[string]any); m["content"] == "fail please" {
				http.Error(w, "the model fell over", http.StatusInternalServerError)
				return
			}
		}
		if body["slow"] == true {
			time.Sleep(400 * time.Millisecond)
		}
		if body["stream"] == true {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hel\"}}]}\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(20 * time.Millisecond)
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"lo\"},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":6,\"prompt_tokens_details\":{\"cached_tokens\":8}},"+
				"\"timings\":{\"prompt_n\":12,\"prompt_per_second\":500,\"predicted_n\":6,\"predicted_ms\":200,\"predicted_per_second\":30}}\n\ndata: [DONE]\n\n")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"model": "c", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": "hi"}, "finish_reason": "stop"}},
			"usage": map[string]any{"prompt_tokens": 7, "completion_tokens": 3}, "timings": map[string]any{"predicted_ms": 100, "predicted_n": 3}})
	})
}

func getDash(t *testing.T, vr *v1Rig, rng string) dashResp {
	t.Helper()
	_, b := vr.do(t, "GET", "/api/dashboard?range="+rng, nil)
	var d dashResp
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("dashboard: %v: %s", err, b)
	}
	return d
}

func TestDashboardCountsEverySource(t *testing.T) {
	vr := newDashRig(t)
	setKeys(vr.ws, "sk-a")
	key := map[string]string{"Authorization": "Bearer sk-a"}
	chatSvc := `{"model":"c","messages":[{"role":"user","content":"hi"}]}`
	vr.req(t, "POST", "/v1/chat/completions", chatSvc, key)
	vr.req(t, "POST", "/v1/chat/completions", `{"model":"c","stream":true,"messages":[{"role":"user","content":"hi"}]}`, key)
	vr.req(t, "POST", "/v1/chat/completions", chatSvc, fromInternet("203.0.113.1", key))
	vr.req(t, "POST", "/v1/chat/completions", chatSvc, nil)                                                                    // rejected: no key
	vr.req(t, "POST", "/v1/chat/completions", `{"model":"c","messages":[{"role":"user","content":"fail please"}]}`, key)       // error
	vr.req(t, "GET", "/v1/models", "", key)                                                                                    // not model work
	vr.req(t, "POST", "/v1/embeddings", `{"model":"c","input":"x"}`, fromInternet("203.0.113.1", map[string]string{"X": "y"})) // rejected, internet

	c := vr.newChat(t, `{}`)
	vr.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hello"})
	vr.waitReply(t, c.ID)

	var d dashResp
	fakes.WaitFor(t, 3*time.Second, "the chat reply counted", func() bool { d = getDash(t, vr, "1h"); return d.Cards.Requests == 7 })
	cd := d.Cards
	if cd.Errors != 1 || cd.Rejected != 2 || cd.TokensIn != 7+12+7+12 || cd.TokensOut != 3+6+3+6 || cd.TokensCached != 8 {
		t.Errorf("cards: %+v", cd)
	}
	if cd.TokS <= 0 {
		t.Errorf("generation speed from the timings: %v", cd.TokS)
	}
	last := len(d.T) - 1
	if len(d.T) != 60 || d.Series.Requests[supervisor.SrcLAN][last] != 4 || d.Series.Requests[supervisor.SrcInternet][last] != 2 || d.Series.Requests[supervisor.SrcChat][last] != 1 ||
		d.Series.Errors[last] != 1 || d.Series.Rejected[last] != 2 {
		t.Errorf("series: %d points, %+v", len(d.T), d.Series)
	}
	if d.Latency.TTFTn != 2 || d.Latency.Durn != 4 {
		t.Errorf("latency counts streamed replies for TTFT and every finished one for duration: %+v", d.Latency)
	}
	var m *dashModel
	for i := range d.Models {
		if d.Models[i].Name == "c" {
			m = &d.Models[i]
		}
	}
	if m == nil || m.Requests != 5 || m.Errors != 1 || m.State != supervisor.StateRunning {
		t.Errorf("model row: %+v", m)
	}
	routes := map[string]dashEndpoint{}
	for _, e := range d.Endpoints {
		routes[e.Route] = e
	}
	if routes["chat"].Requests != 6 || routes["embeddings"].Rejected != 1 || len(routes) != 2 {
		t.Errorf("endpoints: %+v", d.Endpoints)
	}
	if d.API.Internet.Requests != 2 || d.API.Internet.Rejected != 1 || d.API.LAN.Requests != 4 || d.API.Keys != 1 {
		t.Errorf("api: %+v", d.API)
	}
	found := false
	for _, e := range d.Events {
		if e.Kind == supervisor.EvError && e.Model == "c" && strings.Contains(e.Msg, "500") && strings.Contains(e.Msg, "the model fell over") {
			found = true
		}
	}
	if !found {
		t.Errorf("the failed request is in the activity feed: %+v", d.Events)
	}
	<-vr.ws.refreshStorage()
	if s := getDash(t, vr, "1h").Storage; s == nil || s.Computing || !s.History || s.Chats != 1 || s.Messages < 2 || s.ChatDBBytes == 0 || s.CheckedAt == 0 {
		t.Errorf("storage: %+v", s)
	}
}

func TestDashboardRanges(t *testing.T) {
	vr := newDashRig(t)
	vr.req(t, "POST", "/v1/chat/completions", `{"model":"c","messages":[]}`, nil)
	for rng, n := range map[string]int{"1h": 60, "24h": 96, "7d": 168, "30d": 120, "all": 90, "bogus": 96} {
		d := getDash(t, vr, rng)
		if len(d.T) != n || d.Cards.Requests != 1 || d.Since == 0 {
			t.Errorf("%s: %d points (want %d), %d requests, since %d", rng, len(d.T), n, d.Cards.Requests, d.Since)
		}
		if d.T[len(d.T)-1] > d.Now || d.Now-d.T[len(d.T)-1] >= d.Step {
			t.Errorf("%s: the last bucket holds now", rng)
		}
	}
}

func TestDashboardInFlight(t *testing.T) {
	vr := newDashRig(t)
	done := make(chan struct{})
	go func() {
		vr.req(t, "POST", "/v1/chat/completions", `{"model":"c","slow":true,"messages":[]}`, nil)
		close(done)
	}()
	fakes.WaitFor(t, 2*time.Second, "one request in flight", func() bool { return getDash(t, vr, "1h").Cards.InFlight == 1 })
	<-done
	if d := getDash(t, vr, "1h"); d.Cards.InFlight != 0 {
		t.Errorf("in flight after it finished: %d", d.Cards.InFlight)
	}
}

// TestDashboardNeverWaitsForStorage: the storage scan (seconds on a model
// cache of hundreds of GB) runs in the background. Requests get the last
// summary, or one marked computing before the first, and one scan runs at a
// time; a request in flight shows while a scan runs.
func TestDashboardNeverWaitsForStorage(t *testing.T) {
	vr := newDashRig(t)
	gate := make(chan struct{})
	t.Cleanup(func() { close(gate) })
	var scans atomic.Int32
	vr.ws.storage.mu.Lock()
	vr.ws.storage.scan = func() *dashStorage {
		n := scans.Add(1)
		select {
		case <-gate:
		case <-time.After(20 * time.Second):
		}
		return &dashStorage{Disks: []hfcache.DiskUsage{}, ModelFiles: int(n)}
	}
	vr.ws.storage.mu.Unlock()
	timed := func(now time.Time) *dashStorage {
		t.Helper()
		start := time.Now()
		d := vr.ws.dashboard("1h", now)
		if el := time.Since(start); el > 3*time.Second {
			t.Fatalf("the dashboard waited %v for the storage scan", el)
		}
		return d.Storage
	}

	if s := timed(time.Now()); s == nil || !s.Computing || s.Disks == nil {
		t.Errorf("before the first scan: %+v", s)
	}
	start := time.Now()
	if s := getDash(t, vr, "1h").Storage; s == nil || !s.Computing || time.Since(start) > 3*time.Second {
		t.Errorf("GET /api/dashboard took %v: %+v", time.Since(start), s)
	}

	done := make(chan struct{})
	go func() {
		vr.req(t, "POST", "/v1/chat/completions", `{"model":"c","slow":true,"messages":[]}`, nil)
		close(done)
	}()
	fakes.WaitFor(t, 2*time.Second, "one request in flight", func() bool { return getDash(t, vr, "1h").Cards.InFlight == 1 })
	<-done

	gate <- struct{}{}
	fakes.WaitFor(t, 2*time.Second, "the first summary", func() bool { s := timed(time.Now()); return !s.Computing && s.ModelFiles == 1 })
	if n := scans.Load(); n != 1 {
		t.Errorf("%d scans; one runs at a time", n)
	}

	later := time.Now().Add(storageTTL + time.Second)
	if s := timed(later); s.Computing || s.ModelFiles != 1 {
		t.Errorf("a stale summary is served while the next scan runs: %+v", s)
	}
	fakes.WaitFor(t, 2*time.Second, "the next scan", func() bool { return scans.Load() == 2 })
	timed(later)
	if n := scans.Load(); n != 2 {
		t.Errorf("%d scans; one runs at a time", n)
	}
	gate <- struct{}{}
	fakes.WaitFor(t, 2*time.Second, "the new summary", func() bool { return timed(time.Now()).ModelFiles == 2 })
}

// TestStorageCountsEachFileOnce: two revisions linking one blob and a repo
// hard-linking another's file are one file on disk, in the totals, the
// disks and the page-cache figure.
func TestStorageCountsEachFileOnce(t *testing.T) {
	hub := filepath.Join(t.TempDir(), "hub")
	t.Setenv("HF_HUB_CACHE", hub)
	blob := func(repo, name string, mb int) string {
		p := filepath.Join(hub, repo, "blobs", name)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		os.Truncate(p, int64(mb)<<20)
		return p
	}
	var names []string
	link := func(repo, rev, file, target string) {
		p := filepath.Join(hub, repo, "snapshots", rev, file)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.Symlink(target, p); err != nil {
			t.Fatal(err)
		}
		names = append(names, p)
	}
	x := blob("models--a--x", "b1", 3)
	link("models--a--x", "r1", "x-Q4_K_M.gguf", x)
	link("models--a--x", "r2", "x-Q4_K_M.gguf", x)
	h := filepath.Join(hub, "models--b--y", "blobs", "h")
	os.MkdirAll(filepath.Dir(h), 0o755)
	if err := os.Link(x, h); err != nil {
		t.Fatal(err)
	}
	link("models--b--y", "r1", "y-Q8_0.gguf", h)
	link("models--c--z", "r1", "z-Q4_K_M-00001-of-00002.gguf", blob("models--c--z", "p1", 1))
	link("models--c--z", "r1", "z-Q4_K_M-00002-of-00002.gguf", blob("models--c--z", "p2", 1))

	ws, _ := newTestServer(t)
	res := map[string]int64{}
	for _, n := range names {
		res[n] = supervisor.Mib
	}
	ws.Mgr.Ram = supervisor.NewRAMCache(ws.Mgr, &fakeRAM{res: res})
	s := ws.scanStorage()
	if s.ModelsInRAMMB == nil {
		t.Fatal("no page-cache figure")
	}
	if s.ModelFiles != 2 || s.ModelsMB != 5 || *s.ModelsInRAMMB != 3 {
		t.Errorf("x (3 MB, three names) and z (two parts of 1 MB): %d files, %d MB, %d MB in RAM", s.ModelFiles, s.ModelsMB, *s.ModelsInRAMMB)
	}
	if len(s.Disks) != 1 || s.Disks[0].ModelsMB != 5 {
		t.Errorf("disks %+v", s.Disks)
	}
}

func TestDashboardSamplerKeepsGPUHistory(t *testing.T) {
	ws, _ := newTestServer(t)
	calls := 0
	ws.sampler.readGPUs = func(string) ([]gpu.GPUStat, string) {
		calls++
		return []gpu.GPUStat{
			{Index: 0, Name: "MI50", UtilPct: float64(10 * calls), MemUsedMB: int64(1000 * calls), MemTotalMB: 32768, TempC: float64(40 + calls), PowerW: 100},
			{Index: 1, Name: "MI50", UtilPct: 0, MemUsedMB: 10, MemTotalMB: 32768, TempC: 30, PowerW: 20},
		}, ""
	}
	now := time.Now()
	calls = -1
	ws.sampler.sample(now.Add(-25 * time.Hour)) // dropped once a day has passed
	calls = 0
	ws.sampler.sample(now.Add(-30 * time.Minute))
	ws.sampler.sample(now.Add(-2 * time.Minute))
	ws.sampler.sample(now)
	g := ws.sampler.gauges("1h", now)
	if len(g.T) != 60 || len(g.GPUs) != 2 {
		t.Fatalf("gauges: %d points, %d GPUs", len(g.T), len(g.GPUs))
	}
	g0 := g.GPUs[0]
	last := len(g.T) - 1
	if g0.Now.UtilPct != 30 || g0.Util[last] != 30 || g0.MemMB[last] != 3000 || g0.PeakTemp != 43 || !math.IsNaN(g0.Util[last-1]) || g0.Util[last-30] != 10 {
		t.Errorf("GPU 0: now %+v, last %v, peak %v, at -30m %v", g0.Now, g0.Util[last], g0.PeakTemp, g0.Util[last-30])
	}
	if g.InFlight[last] != 0 {
		t.Errorf("in flight sampled: %v", g.InFlight[last])
	}
	day := ws.sampler.gauges("7d", now)
	if len(day.T) != 96 || day.Step != 900 {
		t.Errorf("longer ranges show the sampled day: %d points of %ds", len(day.T), day.Step)
	}
	ws.sampler.mu.Lock()
	n := len(ws.sampler.minutes)
	ws.sampler.mu.Unlock()
	if n != 3 {
		t.Errorf("minutes kept: %d (a sample from 25 h ago is dropped)", n)
	}
	b, _ := json.Marshal(g0.Util)
	if !strings.Contains(string(b), "null") {
		t.Errorf("gaps are null in JSON: %s", b)
	}

	ws.sampler.readGPUs = func(string) ([]gpu.GPUStat, string) { return nil, "rocm-smi not found" }
	ws.sampler.sample(now)
	if g := ws.sampler.gauges("1h", now); g.GPUError != "rocm-smi not found" {
		t.Errorf("GPU error: %q", g.GPUError)
	}
}

func TestDashboardNotesFunnelChanges(t *testing.T) {
	ws, _ := newTestServer(t)
	ws.funnel = funnel.NewFunnel(config.PublicAPIConf{TailscaleFunnel: true}, 8080, func() bool { return true })
	ws.sampler.readGPUs = func(string) ([]gpu.GPUStat, string) { return nil, "" }
	ws.funnel.Set(func(s *funnel.FunnelStatus) { s.State, s.URL = funnel.FunnelOn, "https://x.ts.net/v1" })
	ws.sampler.sample(time.Now())
	ws.sampler.sample(time.Now())
	ws.funnel.Set(func(s *funnel.FunnelStatus) { s.State, s.Error = funnel.FunnelError, "Access denied" })
	ws.sampler.sample(time.Now())
	var got []string
	for _, e := range ws.Mgr.Events.Recent(10) {
		if e.Kind == supervisor.EvFunnel {
			got = append(got, e.Msg)
		}
	}
	if len(got) != 2 || !strings.Contains(got[0], "Access denied") || !strings.Contains(got[1], "https://x.ts.net/v1") {
		t.Errorf("funnel events (newest first): %q", got)
	}
}

func TestDashboardNamesTheModelOfARefusedRequest(t *testing.T) {
	vr := newDashRig(t)
	inst := vr.ws.Mgr.Get("c")
	inst.Mu.Lock()
	inst.RawState = supervisor.StateStarting
	inst.Mu.Unlock()
	resp, b := vr.req(t, "POST", "/v1/chat/completions", `{"model":"c","messages":[]}`, nil)
	wantAPIError(t, "while loading", resp, b, http.StatusServiceUnavailable, "model_not_ready")
	d := getDash(t, vr, "1h")
	if len(d.Events) == 0 || d.Events[0].Kind != supervisor.EvError || d.Events[0].Model != "c" {
		t.Errorf("the error names its model: %+v", d.Events)
	}
	for _, m := range d.Models {
		if m.Name == "c" && m.Errors != 1 {
			t.Errorf("model row: %+v", m)
		}
	}
}
