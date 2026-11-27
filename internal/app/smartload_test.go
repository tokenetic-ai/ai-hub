package app

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// goUseFrom is goUse for a request from src.
func (r *schedRig) goUseFrom(ctx context.Context, name, src string) (<-chan useResult, <-chan supervisor.LoadStatus) {
	res := make(chan useResult, 1)
	statuses := make(chan supervisor.LoadStatus, 1000)
	inst := r.mgr.Get(name)
	go func() {
		rel, w, err := r.mgr.Sched.Use(ctx, inst, src, func(s supervisor.LoadStatus) {
			select {
			case statuses <- s:
			default:
			}
		})
		res <- useResult{rel, w, err}
	}()
	return res, statuses
}

// setUsed moves name's last use, load and process start back to ago.
func (r *schedRig) setUsed(name string, ago time.Duration) {
	inst := r.mgr.Get(name)
	at := time.Now().Add(-ago)
	inst.Mu.Lock()
	if inst.RawStartedAt.After(at) {
		inst.RawStartedAt = at
	}
	inst.Mu.Unlock()
	r.mgr.Sched.Mu.Lock()
	defer r.mgr.Sched.Mu.Unlock()
	st := r.mgr.Sched.StateLocked(inst)
	st.LastUsed = at
	if !st.LoadedAt.IsZero() {
		st.LoadedAt = at
	}
}

func (r *schedRig) warm(name string) (string, string, error) {
	return r.mgr.Sched.Warm(context.Background(), r.mgr.Get(name))
}

func (r *schedRig) waitState(name string, want supervisor.InstanceState) {
	r.t.Helper()
	fakes.WaitFor(r.t, 10*time.Second, name+" "+string(want), func() bool { return r.state(name) == want })
}

func TestWarmLoadsWhenItFits(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "od", load: config.LoadOnDemand, needMB: 10000, extra: []string{"--fake-load-delay", "100ms"}},
		schedInst{name: "man", load: config.LoadManual, needMB: 1000})
	status, reason, err := r.warm("od")
	if err != nil || status != "warming" || reason != "" {
		t.Fatalf("warm: %q %q %v", status, reason, err)
	}
	if st := r.mgr.Status(r.mgr.Get("od")); !st.Warming || st.LoadPhase != supervisor.PhaseLoading {
		t.Errorf("status while warming: %+v", st)
	}
	r.waitState("od", supervisor.StateRunning)
	fakes.WaitFor(t, 5*time.Second, "the load event", func() bool { return len(r.events(supervisor.EvLoad)) == 1 })
	if ev := r.events(supervisor.EvLoad); !strings.Contains(ev[0].Msg, "ahead of use (picked in the chat)") {
		t.Errorf("event: %+v", ev)
	}
	u := r.use("od")
	if u.err != nil || u.waited != 0 {
		t.Errorf("a warmed model serves at once: %+v", u)
	}
	u.release()
	if s, _, err := r.warm("od"); s != "running" || err != nil {
		t.Errorf("warming a running model: %q %v", s, err)
	}
	if _, _, err := r.warm("man"); err == nil {
		t.Error("a manual model can't be warmed")
	}
	r.setOnDemand(func(c *config.OnDemandConf) { c.Enabled = false })
	if _, _, err := r.warm("od"); err == nil {
		t.Error("warming with load on request off")
	}
}

func TestWarmNeverUnloadsBusyOrRecentModels(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "a", load: config.LoadOnDemand, needMB: 20000},
		schedInst{name: "c", load: config.LoadOnDemand, needMB: 20000})
	r.setOnDemand(func(c *config.OnDemandConf) { c.WarmEvictAfter = config.Duration{Duration: 5 * time.Minute} })
	r.mustUse("a")()
	status, reason, err := r.warm("c")
	if err != nil || status != "skipped" || !strings.Contains(reason, "a is used") || !strings.Contains(reason, "loads when a message is sent") {
		t.Errorf("recently used: %q %q %v", status, reason, err)
	}
	relA := r.mustUse("a")
	r.setUsed("a", time.Hour)
	if status, reason, _ := r.warm("c"); status != "skipped" || !strings.Contains(reason, "a is busy (1 request)") {
		t.Errorf("busy: %q %q", status, reason)
	}
	relA()
	r.setUsed("a", time.Hour)
	if status, _, err := r.warm("c"); status != "warming" || err != nil {
		t.Fatalf("idle for an hour: %q %v", status, err)
	}
	r.waitState("c", supervisor.StateRunning)
	if r.state("a") != supervisor.StateStopped {
		t.Errorf("a: %s", r.state("a"))
	}
	for _, e := range r.events(supervisor.EvLoadFail) {
		t.Errorf("a skipped warm-up isn't a failure: %+v", e)
	}
}

func TestWarmUpJoinedByARequestBecomesItsLoad(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "a", load: config.LoadOnDemand, needMB: 20000},
		schedInst{name: "c", load: config.LoadOnDemand, needMB: 20000})
	relA := r.mustUse("a")
	gate := make(chan struct{})
	r.mem.mu.Lock()
	r.mem.needGate = gate
	r.mem.mu.Unlock()
	warmed := make(chan string, 1)
	go func() {
		s, _, _ := r.warm("c")
		warmed <- s
	}()
	fakes.WaitFor(t, 5*time.Second, "the warm-up to start", func() bool { return r.odState("c").Op != nil })
	resC, statC := r.goUseFrom(context.Background(), "c", supervisor.SrcLAN)
	fakes.WaitFor(t, 5*time.Second, "the request to join", func() bool { return r.odState("c").Joining == 1 })
	r.mem.mu.Lock()
	r.mem.needGate = nil
	r.mem.mu.Unlock()
	close(gate)
	// a is busy: a warm-up alone would give up, but it carries a request now.
	waitStatus(t, statC, "waiting to unload a, busy (1 request)")
	relA()
	u := waitResult(t, resC, "c's request")
	if u.err != nil {
		t.Fatal(u.err)
	}
	u.release()
	if s := <-warmed; s != "warming" {
		t.Errorf("warm said %q", s)
	}
	ev := r.events(supervisor.EvLoad)
	if len(ev) != 2 || !strings.Contains(ev[0].Msg+ev[1].Msg, "loaded on request for an API request") || strings.Contains(ev[0].Msg+ev[1].Msg, "ahead of use") {
		t.Errorf("the warm-up became the API request's load: %+v", ev)
	}
}

func TestWarmEndpoint(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "od", load: config.LoadOnDemand, needMB: 10000},
		schedInst{name: "man", load: config.LoadManual, needMB: 1000})
	r.cfg.AllowedHosts = []string{"example.com"}
	ws := NewWebServer(r.mgr, r.cfg, hfcache.NewDownloadManager())
	post := func(name string) (int, map[string]string) {
		rec := httptest.NewRecorder()
		ws.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/instances/"+name+"/warm", nil))
		var out map[string]string
		json.Unmarshal(rec.Body.Bytes(), &out)
		return rec.Code, out
	}
	if code, out := post("man"); code != http.StatusConflict {
		t.Errorf("manual: %d %v", code, out)
	}
	if code, out := post("od"); code != http.StatusOK || (out["status"] != "warming" && out["status"] != "running") {
		t.Errorf("warm: %d %v", code, out)
	}
	if code, out := post("od"); code != http.StatusTooManyRequests {
		t.Errorf("a second warm-up within 10 s: %d %v", code, out)
	}
	rec := httptest.NewRecorder()
	ws.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/instances/od/warm", nil))
	if rec.Code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", rec.Code)
	}
	r.waitState("od", supervisor.StateRunning)
	if !auth.UserMay(http.MethodPost, "/api/instances/od/warm") || auth.UserMay(http.MethodGet, "/api/instances/od/warm") || auth.UserMay(http.MethodPost, "/api/instances/all/warm") {
		t.Error("userMay: users may warm a model (POST only)")
	}
	var l supervisor.WarmLimiter
	now := time.Now()
	if !l.Allow("u", now) || l.Allow("u", now.Add(time.Second)) || !l.Allow("v", now) || !l.Allow("u", now.Add(supervisor.WarmEvery)) {
		t.Error("limiter")
	}
}

func TestCheapestEvictionSet(t *testing.T) {
	t.Run("the cheaper reload goes, not the older", func(t *testing.T) {
		r := newSchedRig(t, map[int]int64{0: 32000},
			schedInst{name: "a", load: config.LoadOnDemand, needMB: 12000},
			schedInst{name: "b", load: config.LoadOnDemand, needMB: 12000},
			schedInst{name: "c", load: config.LoadOnDemand, needMB: 20000})
		r.mem.loadMsBy = map[string]int64{"a": 60000, "b": 5000}
		r.mustUse("a")()
		r.mustUse("b")()
		r.setUsed("a", 2*time.Hour)
		r.setUsed("b", time.Hour)
		r.mustUse("c")()
		if r.state("a") != supervisor.StateRunning || r.state("b") != supervisor.StateStopped {
			t.Errorf("a %s b %s", r.state("a"), r.state("b"))
		}
	})
	t.Run("two cheap ones beat one dear one", func(t *testing.T) {
		r := newSchedRig(t, map[int]int64{0: 32000},
			schedInst{name: "a", load: config.LoadOnDemand, needMB: 8000},
			schedInst{name: "b", load: config.LoadOnDemand, needMB: 8000},
			schedInst{name: "big", load: config.LoadOnDemand, needMB: 16000},
			schedInst{name: "new", load: config.LoadOnDemand, needMB: 16000})
		r.mem.loadMsBy = map[string]int64{"a": 10000, "b": 10000, "big": 60000}
		for _, n := range []string{"big", "a", "b"} {
			r.mustUse(n)()
		}
		r.setUsed("big", 3*time.Hour)
		r.setUsed("a", time.Hour)
		r.setUsed("b", time.Hour)
		r.mustUse("new")()
		if r.state("big") != supervisor.StateRunning || r.state("a") != supervisor.StateStopped || r.state("b") != supervisor.StateStopped {
			t.Errorf("big %s a %s b %s", r.state("big"), r.state("a"), r.state("b"))
		}
	})
	t.Run("unknown costs: least recently used", func(t *testing.T) {
		r := newSchedRig(t, map[int]int64{0: 32000},
			schedInst{name: "a", load: config.LoadOnDemand, needMB: 12000},
			schedInst{name: "b", load: config.LoadOnDemand, needMB: 12000},
			schedInst{name: "c", load: config.LoadOnDemand, needMB: 20000})
		r.mustUse("a")()
		r.mustUse("b")()
		r.setUsed("a", 2*time.Hour)
		r.setUsed("b", time.Hour)
		r.mustUse("c")()
		if r.state("a") != supervisor.StateStopped || r.state("b") != supervisor.StateRunning {
			t.Errorf("a %s b %s", r.state("a"), r.state("b"))
		}
	})
}

// batchRig: a is loading (an admin started it) with request r1 waiting for
// it when c's load comes and holds it.
func batchRig(t *testing.T, window time.Duration) (*schedRig, <-chan useResult, <-chan useResult) {
	t.Helper()
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "a", load: config.LoadOnDemand, needMB: 20000, extra: []string{"--fake-load-delay", "300ms"}},
		schedInst{name: "c", load: config.LoadOnDemand, needMB: 20000})
	r.setOnDemand(func(c *config.OnDemandConf) { c.BatchWindow = config.Duration{Duration: window} })
	if err := r.mgr.StartInstance("a"); err != nil {
		t.Fatal(err)
	}
	res1, _ := r.goUse(context.Background(), "a")
	fakes.WaitFor(t, 5*time.Second, "r1 to wait for a", func() bool { return r.odState("a").Waiting == 1 })
	resC, statC := r.goUse(context.Background(), "c")
	waitStatus(t, statC, "waiting to unload a, loading")
	if r.odState("a").HeldBy == nil {
		t.Fatal("c's load must hold a")
	}
	return r, res1, resC
}

func TestBatchWindowServesWorkQueuedBeforeTheSwap(t *testing.T) {
	r, res1, resC := batchRig(t, 10*time.Second)
	// r2 comes after the hold: it queues behind the swap.
	ctx2, cancel2 := context.WithCancel(context.Background())
	defer cancel2()
	res2, _ := r.goUse(ctx2, "a")
	u1 := waitResult(t, res1, "r1, queued before the swap")
	if u1.err != nil {
		t.Fatal(u1.err)
	}
	notReturned(t, res2, "r2, after the hold")
	notReturned(t, resC, "c's load, while a serves r1")
	if r.state("a") != supervisor.StateRunning {
		t.Fatal("a must serve r1 first")
	}
	u1.release()
	uc := waitResult(t, resC, "c's request")
	if uc.err != nil {
		t.Fatal(uc.err)
	}
	if r.state("a") != supervisor.StateStopped {
		t.Errorf("a after the swap: %s", r.state("a"))
	}
	notReturned(t, res2, "r2, behind the swap")
	cancel2()
	uc.release()
}

func TestBatchWindowEnds(t *testing.T) {
	r, res1, resC := batchRig(t, time.Nanosecond)
	// The window is over by the time a is up: r1 queues behind the swap too.
	uc := waitResult(t, resC, "c's request")
	if uc.err != nil {
		t.Fatal(uc.err)
	}
	notReturned(t, res1, "r1 after the window")
	if r.state("a") != supervisor.StateStopped {
		t.Errorf("a: %s", r.state("a"))
	}
	uc.release()
	u1 := waitResult(t, res1, "r1, which loads a again")
	if u1.err != nil {
		t.Fatal(u1.err)
	}
	u1.release()
}

func TestWaitingLoadsByPriority(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "a", load: config.LoadOnDemand, needMB: 1000})
	s := r.mgr.Sched
	inst := r.mgr.Get("a")
	s.Mu.Lock()
	s.SemHeld = true
	s.Mu.Unlock()
	var mu sync.Mutex
	var order []string
	var wg sync.WaitGroup
	ctxs := map[string]context.CancelCauseFunc{}
	for i, c := range []struct{ name, src string }{{"internet", supervisor.SrcInternet}, {"warm", supervisor.SrcWarm}, {"chat1", supervisor.SrcChat}, {"lan", supervisor.SrcLAN}, {"chat2", supervisor.SrcChat}, {"gone", supervisor.SrcChat}} {
		ctx, cancel := context.WithCancelCause(context.Background())
		ctxs[c.name] = cancel
		op := &supervisor.LoadOp{Inst: inst, Src: c.src, Prio: supervisor.SrcPrio(c.src), Seq: uint64(i + 1), Ctx: ctx, Cancel: cancel}
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := s.Acquire(op); err != nil {
				return
			}
			mu.Lock()
			order = append(order, c.name)
			mu.Unlock()
		}()
		fakes.WaitFor(t, 5*time.Second, c.name+" queued", func() bool {
			s.Mu.Lock()
			defer s.Mu.Unlock()
			return len(s.SemQ) == i+1
		})
	}
	ctxs["gone"](supervisor.ErrNoWaiters)
	fakes.WaitFor(t, 5*time.Second, "the cancelled one to leave", func() bool {
		s.Mu.Lock()
		defer s.Mu.Unlock()
		return len(s.SemQ) == 5
	})
	for range 5 {
		mu.Lock()
		n := len(order)
		mu.Unlock()
		s.ReleaseSem()
		fakes.WaitFor(t, 5*time.Second, "the next grant", func() bool {
			mu.Lock()
			defer mu.Unlock()
			return len(order) == n+1
		})
	}
	wg.Wait()
	if got := strings.Join(order, " "); got != "chat1 chat2 lan internet warm" {
		t.Errorf("granted in order %q", got)
	}
	s.ReleaseSem()
	if s.SemHeld {
		t.Error("the last release frees it")
	}
}

func TestChatLoadTakesOverAnAPIHold(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "a", load: config.LoadOnDemand, needMB: 20000},
		schedInst{name: "b", load: config.LoadOnDemand, needMB: 20000},
		schedInst{name: "c", load: config.LoadOnDemand, needMB: 20000})
	relA := r.mustUse("a")
	resB, statB := r.goUseFrom(context.Background(), "b", supervisor.SrcInternet)
	waitStatus(t, statB, "waiting to unload a, busy (1 request)")
	resC, statC := r.goUseFrom(context.Background(), "c", supervisor.SrcChat)
	waitStatus(t, statC, "waiting to unload a, busy (1 request)")
	fakes.WaitFor(t, 5*time.Second, "c's load to hold a", func() bool {
		st := r.odState("a")
		return st.HeldBy != nil && st.HeldBy.Inst.Conf.Name == "c"
	})
	relA()
	uc := waitResult(t, resC, "the chat's request")
	if uc.err != nil {
		t.Fatal(uc.err)
	}
	notReturned(t, resB, "the internet request")
	if r.state("c") != supervisor.StateRunning || r.state("b") == supervisor.StateRunning {
		t.Errorf("c %s b %s", r.state("c"), r.state("b"))
	}
	uc.release()
	ub := waitResult(t, resB, "the internet request")
	if ub.err != nil {
		t.Fatal(ub.err)
	}
	ub.release()
}

func TestHomeModels(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "home", load: config.LoadOnDemand, needMB: 20000, preload: true},
		schedInst{name: "other", load: config.LoadOnDemand, needMB: 20000})
	r.setOnDemand(func(c *config.OnDemandConf) {
		c.IdleUnload = config.Duration{Duration: time.Minute}
		c.PreloadAfter = config.Duration{Duration: 5 * time.Minute}
	})
	r.mgr.Sched.PreloadAtBoot()
	r.waitState("home", supervisor.StateRunning)
	fakes.WaitFor(t, 5*time.Second, "the load event", func() bool { return len(r.events(supervisor.EvLoad)) == 1 })
	if ev := r.events(supervisor.EvLoad); !strings.Contains(ev[0].Msg, "as a home model") {
		t.Errorf("event: %+v", ev)
	}
	st := r.mgr.Status(r.mgr.Get("home"))
	if !st.Preload || st.UnloadInSec != nil {
		t.Errorf("a home model never idles out: %+v", st)
	}
	r.mgr.Sched.CheckIdle(time.Now().Add(10 * time.Hour))
	if r.state("home") != supervisor.StateRunning {
		t.Fatal("the idle unloader stopped a home model")
	}
	// It can still be evicted.
	r.setUsed("home", time.Hour)
	r.mustUse("other")()
	if r.state("home") != supervisor.StateStopped {
		t.Fatalf("home after other loaded: %s", r.state("home"))
	}
	// Not back while other was used within preload_after.
	r.mgr.Sched.CheckIdle(time.Now())
	if st := r.odState("home"); st.Op != nil {
		t.Error("a home model came back while its GPU was busy")
	}
	// Once the GPU has been free of other work for preload_after, it comes
	// back (other, idle that long, makes room).
	r.setOnDemand(func(c *config.OnDemandConf) { c.IdleUnload = config.Duration{} })
	r.setUsed("other", time.Hour)
	r.mgr.Sched.CheckIdle(time.Now().Add(6 * time.Minute))
	r.waitState("home", supervisor.StateRunning)
	r.waitState("other", supervisor.StateStopped)
	if ev := r.events(supervisor.EvEvict); len(ev) != 2 || ev[0].Model != "other" || !strings.Contains(ev[0].Msg, "make room for home") {
		t.Errorf("evictions: %+v", ev)
	}
	// An admin's stop keeps it down.
	if err := r.mgr.StopInstance("home"); err != nil {
		t.Fatal(err)
	}
	r.mgr.Sched.CheckIdle(time.Now().Add(time.Hour))
	if st := r.odState("home"); st.Op != nil || !st.AdminStopped {
		t.Errorf("after an admin's stop: %+v", st)
	}
	if err := config.ValidateInstance(config.InstanceConf{Name: "h", Model: "/m.gguf", Port: 1, GPUIDs: []int{0}, Load: config.LoadManual, Preload: true}); err == nil {
		t.Error("preload needs load: on_demand")
	}
}

// imageODRig: two on-request image models (fake sd-servers, files from a
// fake HuggingFace) and an on-request chat model on GPU 0 (32 GB), where
// the two image models don't fit together.
func imageODRig(t *testing.T) (*schedRig, *imagegen.ImageGen) {
	t.Helper()
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	files := map[string][]byte{"o/a/resolve/r1/a.gguf": []byte("model a"), "o/b/resolve/r2/b.gguf": []byte("model b"), "o/vae/resolve/r3/vae.safetensors": []byte("vae")}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Write(b)
	}))
	t.Cleanup(srv.Close)
	old := hfcache.HfResolveBase
	hfcache.HfResolveBase = srv.URL
	t.Cleanup(func() { hfcache.HfResolveBase = old })
	f := func(flag, repo, rev, p string) config.ImageFile {
		b := files[repo+"/resolve/"+rev+"/"+p]
		return config.ImageFile{Flag: flag, Repo: repo, Rev: rev, Path: p, Size: int64(len(b)), SHA256: sha(b)}
	}
	vae := f("--vae", "o/vae", "r3", "vae.safetensors")
	for key, model := range map[string]config.ImageFile{"test-a": f("--diffusion-model", "o/a", "r1", "a.gguf"), "test-b": f("--diffusion-model", "o/b", "r2", "b.gguf")} {
		config.ImagePresets[key] = config.ImagePreset{Label: key, Ref: key, License: "test", Files: []config.ImageFile{model, vae}, Steps: 2, CFG: 1, Sampler: "euler", Align: 16, Edit: config.EditYes}
		t.Cleanup(func() { delete(config.ImagePresets, key) })
	}
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "chat", load: config.LoadOnDemand, needMB: 10000})
	r.cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: fakes.FakeServerBin(t), Models: []config.ImageModelConf{
		{Model: "test-a", Port: fakes.FreePort(t), Load: config.LoadOnDemand}, {Model: "test-b", Port: fakes.FreePort(t), Load: config.LoadOnDemand}}}
	r.cfg.AllowedHosts = []string{"example.com"}
	if err := r.cfg.ImageGeneration.Check(); err != nil {
		t.Fatal(err)
	}
	for _, e := range r.cfg.ImageGeneration.Entries() {
		if err := r.mgr.AddInstance(e.InstanceConf()); err != nil {
			t.Fatal(err)
		}
	}
	r.mem.needs["test-a"] = map[int]int64{0: 20000}
	r.mem.needs["test-b"] = map[int]int64{0: 20000}
	g := imagegen.NewImageGen(r.cfg.ImageGeneration, r.mgr)
	t.Cleanup(g.Close)
	return r, g
}

func TestImageModelsLoadOnRequest(t *testing.T) {
	r, g := imageODRig(t)
	g.Boot()
	fakes.WaitFor(t, 10*time.Second, "the files", func() bool {
		st := g.Status()
		return st[0].Download == nil && st[1].Download == nil && st[0].Error == "" && st[1].Error == ""
	})
	if r.state("test-a") != supervisor.StateStopped || r.state("test-b") != supervisor.StateStopped {
		t.Fatalf("on-request image models must not start at boot: %s %s", r.state("test-a"), r.state("test-b"))
	}
	if st := g.Status()[0]; st.Load != config.LoadOnDemand {
		t.Errorf("status: %+v", st)
	}
	if !r.mgr.Sched.Usable(r.mgr.Get("test-a")) {
		t.Fatal("a sleeping image model is usable")
	}
	r.mustUse("chat")()
	r.mustUse("test-a")()
	if r.state("chat") != supervisor.StateRunning || r.state("test-a") != supervisor.StateRunning {
		t.Fatalf("chat %s test-a %s", r.state("chat"), r.state("test-a"))
	}
	// test-b needs test-a's room; the chat model is never unloaded for an
	// image model (nor the other way round).
	r.mustUse("test-b")()
	if r.state("test-a") != supervisor.StateStopped || r.state("test-b") != supervisor.StateRunning || r.state("chat") != supervisor.StateRunning {
		t.Errorf("after test-b: test-a %s test-b %s chat %s", r.state("test-a"), r.state("test-b"), r.state("chat"))
	}
	if ev := r.events(supervisor.EvEvict); len(ev) != 1 || ev[0].Model != "test-a" {
		t.Errorf("evictions: %+v", ev)
	}

	// /v1/images/edits wakes a sleeping image model and holds it.
	ws := NewWebServer(r.mgr, r.cfg, hfcache.NewDownloadManager())
	ws.ImageGen.Close()
	ws.ImageGen = g
	body, ct := imageEditBody(t, "test-a")
	req := httptest.NewRequest(http.MethodPost, "/v1/images/edits", body)
	req.Header.Set("Content-Type", ct)
	rec := httptest.NewRecorder()
	ws.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "b64_json") {
		t.Fatalf("edit: %d %s", rec.Code, rec.Body)
	}
	if r.state("test-a") != supervisor.StateRunning || r.state("test-b") != supervisor.StateStopped {
		t.Errorf("after the edit: test-a %s test-b %s", r.state("test-a"), r.state("test-b"))
	}
	if st := r.odState("test-a"); st.Inflight != 0 {
		t.Errorf("the edit didn't release test-a: %+v", st)
	}
}

func imageEditBody(t *testing.T, model string) (*bytes.Buffer, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("model", model)
	_ = mw.WriteField("prompt", "make it blue")
	_ = mw.WriteField("response_format", "b64_json")
	fw, _ := mw.CreateFormFile("image[]", "a.png")
	_, _ = fw.Write(fakes.TinyPNG())
	_ = mw.Close()
	return &buf, mw.FormDataContentType()
}
