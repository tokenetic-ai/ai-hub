package app

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// fakeVRAM stands in for m.vram in the scheduler's tests: GPUs with total
// MiB, other programs' use, and what each instance needs, which it uses
// while it holds VRAM (reserved while starting).
type fakeVRAM struct {
	mgr *supervisor.Manager

	mu      sync.Mutex
	total   map[int]int64
	other   map[int]int64
	needs   map[string]map[int]int64
	margin  int64
	loadETA int64
	// loadMsBy overrides loadETA per instance (reload costs).
	loadMsBy map[string]int64
	// needGate, if set, holds every need() until it is closed.
	needGate chan struct{}
}

func (f *fakeVRAM) Need(_ context.Context, inst *supervisor.Instance) map[int]int64 {
	f.mu.Lock()
	gate := f.needGate
	f.mu.Unlock()
	if gate != nil {
		<-gate
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	n := f.needs[inst.Conf.Name]
	if n == nil {
		return nil
	}
	out := map[int]int64{}
	for g, mb := range n {
		out[g] = mb
	}
	return out
}

func (f *fakeVRAM) View(bool) supervisor.FitView {
	f.mu.Lock()
	defer f.mu.Unlock()
	s := &supervisor.VramSnapshot{Gpus: map[int]*supervisor.GpuLedger{}, Margin: f.margin, PerProc: true}
	for g, tot := range f.total {
		s.Gpus[g] = &supervisor.GpuLedger{Index: g, TotalMB: tot, MarginMB: f.margin, Ours: []supervisor.GpuShare{}, PerProcess: true}
		s.Order = append(s.Order, g)
	}
	sort.Ints(s.Order)
	for _, inst := range f.mgr.Instances() {
		st := inst.State()
		if !supervisor.HoldsVRAM(st) {
			continue
		}
		for g, mb := range f.needs[inst.Conf.Name] {
			l := s.Gpus[g]
			if l == nil {
				continue
			}
			if st == supervisor.StateRunning || st == supervisor.StateUnhealthy {
				l.Ours = append(l.Ours, supervisor.GpuShare{Instance: inst.Conf.Name, MB: mb})
				l.UsedMB += mb
			} else {
				l.Ours = append(l.Ours, supervisor.GpuShare{Instance: inst.Conf.Name, ReservedMB: mb})
				l.ReservedMB += mb
			}
		}
	}
	for g, l := range s.Gpus {
		l.OtherMB = f.other[g]
		l.UsedMB += f.other[g]
		l.FreeMB = max(0, l.TotalMB-l.UsedMB)
	}
	return s
}

func (f *fakeVRAM) Gone(names []string) bool {
	for _, n := range names {
		if inst := f.mgr.Get(n); inst != nil && supervisor.HoldsVRAM(inst.State()) {
			return false
		}
	}
	return true
}

func (f *fakeVRAM) LoadMs(inst *supervisor.Instance) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	if v, ok := f.loadMsBy[inst.Conf.Name]; ok {
		return v
	}
	return f.loadETA
}

// shortSchedTimes makes health checks, progress ticks and room waits fast.
func shortSchedTimes(t *testing.T) {
	t.Helper()
	oldPoll, oldTick, oldRoomPoll, oldRoomWait, oldIdle := supervisor.StartingPollInterval, supervisor.UseTick, supervisor.RoomPoll, supervisor.RoomWait, supervisor.IdleCheckEvery
	supervisor.StartingPollInterval, supervisor.UseTick, supervisor.RoomPoll, supervisor.RoomWait, supervisor.IdleCheckEvery = 10*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond, 2*time.Second, time.Hour
	t.Cleanup(func() {
		supervisor.StartingPollInterval, supervisor.UseTick, supervisor.RoomPoll, supervisor.RoomWait, supervisor.IdleCheckEvery = oldPoll, oldTick, oldRoomPoll, oldRoomWait, oldIdle
	})
}

type schedInst struct {
	name, load string
	gpus       []int
	needMB     int64
	extra      []string
	idle       *config.Duration
	preload    bool
}

type schedRig struct {
	t      *testing.T
	cfg    *config.Config
	mgr    *supervisor.Manager
	mem    *fakeVRAM
	pidDir string
}

// newSchedRig runs fake llama-servers (the test binary) under a Manager
// with load on request on, keep_min 0, idle unload off, and a fakeVRAM with
// the given GPU sizes (MiB) and no margin.
func newSchedRig(t *testing.T, gpus map[int]int64, insts ...schedInst) *schedRig {
	t.Helper()
	shortSchedTimes(t)
	rig := newFakeRig(t, "healthy")
	rig.cfg.OnDemand = config.OnDemandConf{Enabled: true, LoadTimeout: config.Duration{Duration: 20 * time.Second}, MaxWaiting: 64}
	mem := &fakeVRAM{total: gpus, other: map[int]int64{}, needs: map[string]map[int]int64{}}
	for _, si := range insts {
		dir := filepath.Join(rig.pidDir, si.name)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		extra := append([]string{"--fake-pid-dir", dir}, si.extra...)
		g := si.gpus
		if g == nil {
			g = []int{0}
		}
		rig.cfg.Instances = append(rig.cfg.Instances, config.InstanceConf{Name: si.name, Model: "/dev/null", Port: fakes.FreePort(t), GPUIDs: g, Load: si.load, ExtraArgs: &extra, IdleUnload: si.idle, Preload: si.preload})
		if si.needMB > 0 {
			n := map[int]int64{}
			for _, gi := range g {
				n[gi] = si.needMB / int64(len(g))
			}
			mem.needs[si.name] = n
		}
	}
	mgr := supervisor.NewManager(rig.cfg)
	t.Cleanup(mgr.Shutdown)
	mem.mgr = mgr
	mgr.Sched.Mem = mem
	return &schedRig{t: t, cfg: rig.cfg, mgr: mgr, mem: mem, pidDir: rig.pidDir}
}

// starts is how many processes the instance has started.
func (r *schedRig) starts(name string) int {
	ents, _ := os.ReadDir(filepath.Join(r.pidDir, name))
	n := 0
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".term") {
			n++
		}
	}
	return n
}

func (r *schedRig) state(name string) supervisor.InstanceState { return r.mgr.Get(name).State() }

func (r *schedRig) setOnDemand(fn func(*config.OnDemandConf)) {
	r.cfg.Mu.Lock()
	fn(&r.cfg.OnDemand)
	r.cfg.Mu.Unlock()
}

type useResult struct {
	release func()
	waited  time.Duration
	err     error
}

// goUse runs Use in the background; statuses gets every progress report.
func (r *schedRig) goUse(ctx context.Context, name string) (<-chan useResult, <-chan supervisor.LoadStatus) {
	res := make(chan useResult, 1)
	statuses := make(chan supervisor.LoadStatus, 1000)
	inst := r.mgr.Get(name)
	go func() {
		rel, w, err := r.mgr.Sched.Use(ctx, inst, supervisor.SrcChat, func(s supervisor.LoadStatus) {
			select {
			case statuses <- s:
			default:
			}
		})
		res <- useResult{rel, w, err}
	}()
	return res, statuses
}

func (r *schedRig) use(name string) useResult {
	r.t.Helper()
	res, _ := r.goUse(context.Background(), name)
	select {
	case u := <-res:
		return u
	case <-time.After(15 * time.Second):
		r.t.Fatalf("Use(%s) didn't return", name)
		return useResult{}
	}
}

func (r *schedRig) mustUse(name string) func() {
	r.t.Helper()
	u := r.use(name)
	if u.err != nil {
		r.t.Fatalf("Use(%s): %v", name, u.err)
	}
	return u.release
}

func waitResult(t *testing.T, ch <-chan useResult, what string) useResult {
	t.Helper()
	select {
	case u := <-ch:
		return u
	case <-time.After(15 * time.Second):
		t.Fatalf("%s didn't return", what)
		return useResult{}
	}
}

// waitStatus waits for a progress report containing want.
func waitStatus(t *testing.T, ch <-chan supervisor.LoadStatus, want string) supervisor.LoadStatus {
	t.Helper()
	deadline := time.After(10 * time.Second)
	var seen []string
	for {
		select {
		case s := <-ch:
			if strings.Contains(s.Text, want) {
				return s
			}
			seen = append(seen, s.Text)
		case <-deadline:
			t.Fatalf("no progress report with %q; saw %q", want, seen)
			return supervisor.LoadStatus{}
		}
	}
}

func notReturned(t *testing.T, ch <-chan useResult, what string) {
	t.Helper()
	select {
	case u := <-ch:
		t.Fatalf("%s returned early: %+v", what, u)
	default:
	}
}

func (r *schedRig) events(kind string) []supervisor.DashEvent {
	var out []supervisor.DashEvent
	for _, e := range r.mgr.Events.Recent(supervisor.MaxEvents) {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func (r *schedRig) odState(name string) supervisor.OdState {
	r.mgr.Sched.Mu.Lock()
	defer r.mgr.Sched.Mu.Unlock()
	if st := r.mgr.Sched.St[r.mgr.Get(name)]; st != nil {
		return *st
	}
	return supervisor.OdState{}
}

func TestOnDemandCoalescesLoads(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "od", load: config.LoadOnDemand, needMB: 10000, extra: []string{"--fake-load-delay", "200ms"}})
	if !r.mgr.Sched.Usable(r.mgr.Get("od")) {
		t.Fatal("a sleeping on-request model must be usable")
	}
	var chans []<-chan useResult
	for range 5 {
		ch, _ := r.goUse(context.Background(), "od")
		chans = append(chans, ch)
	}
	var rels []func()
	for i, ch := range chans {
		u := waitResult(t, ch, "a waiting request")
		if u.err != nil {
			t.Fatalf("request %d: %v", i, u.err)
		}
		if u.waited <= 0 {
			t.Errorf("request %d didn't say it waited", i)
		}
		rels = append(rels, u.release)
	}
	if n := r.starts("od"); n != 1 {
		t.Errorf("5 requests started it %d times", n)
	}
	if st := r.odState("od"); st.Inflight != 5 || st.Waiting != 0 || !st.LoadedOnDemand {
		t.Errorf("state: %+v", st)
	}
	for _, rel := range rels {
		rel()
		rel() // twice is harmless
	}
	if st := r.odState("od"); st.Inflight != 0 {
		t.Errorf("inflight after release: %d", st.Inflight)
	}
	ev := r.events(supervisor.EvLoad)
	if len(ev) != 1 || !strings.Contains(ev[0].Msg, "loaded on request for the chat") || len(r.events(supervisor.EvReady)) != 0 {
		t.Errorf("events: load %v ready %v", ev, r.events(supervisor.EvReady))
	}
	// Running: no wait.
	u := r.use("od")
	if u.err != nil || u.waited != 0 {
		t.Errorf("a running model: %+v", u)
	}
	u.release()
}

func TestOnDemandEvictsLeastRecentlyUsed(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000, 1: 32000},
		schedInst{name: "a", load: config.LoadOnDemand, needMB: 12000},
		schedInst{name: "b", load: config.LoadOnDemand, needMB: 12000},
		schedInst{name: "c", load: config.LoadOnDemand, needMB: 12000},
		schedInst{name: "other", load: config.LoadOnDemand, needMB: 30000, gpus: []int{1}})
	r.mustUse("a")()
	r.mustUse("other")()
	time.Sleep(5 * time.Millisecond) // a's last use must be older than b's
	r.mustUse("b")()
	r.mustUse("c")()
	if r.state("a") != supervisor.StateStopped || r.state("b") != supervisor.StateRunning || r.state("c") != supervisor.StateRunning || r.state("other") != supervisor.StateRunning {
		t.Errorf("states: a %s b %s c %s other %s", r.state("a"), r.state("b"), r.state("c"), r.state("other"))
	}
	ev := r.events(supervisor.EvEvict)
	if len(ev) != 1 || ev[0].Model != "a" || ev[0].Msg != "unloaded to make room for c" {
		t.Errorf("evict events: %+v", ev)
	}
	for _, e := range r.events(supervisor.EvStopped) {
		t.Errorf("an eviction also logged %+v", e)
	}
	if st := r.odState("a"); st.LoadedOnDemand || st.HeldBy != nil {
		t.Errorf("a after eviction: %+v", st)
	}
}

func TestOnDemandBusyVictimWaitsThenSwaps(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "a", load: config.LoadOnDemand, needMB: 20000},
		schedInst{name: "c", load: config.LoadOnDemand, needMB: 20000})
	relA := r.mustUse("a")
	resC, statC := r.goUse(context.Background(), "c")
	waitStatus(t, statC, "waiting to unload a, busy (1 request)")
	if r.state("a") != supervisor.StateRunning {
		t.Fatal("a busy model must not be unloaded")
	}
	// Draining: a new request for a queues behind c's load.
	ctxA, cancelA := context.WithCancel(context.Background())
	resA, statA := r.goUse(ctxA, "a")
	waitStatus(t, statA, "a is about to be unloaded to load c")
	notReturned(t, resA, "a new request for a held model")
	if st := r.odState("a"); st.Inflight != 1 || st.Waiting != 1 {
		t.Errorf("a: %+v", st)
	}
	relA()
	u := waitResult(t, resC, "c's request")
	if u.err != nil {
		t.Fatal(u.err)
	}
	if r.state("a") != supervisor.StateStopped || r.state("c") != supervisor.StateRunning {
		t.Errorf("after the swap: a %s c %s", r.state("a"), r.state("c"))
	}
	// a's queued request now wants a back, which waits for c's request.
	waitStatus(t, statA, "waiting to unload c, busy (1 request)")
	cancelA()
	if ua := waitResult(t, resA, "the cancelled request"); !errors.Is(ua.err, context.Canceled) {
		t.Errorf("cancelled: %v", ua.err)
	}
	fakes.WaitFor(t, 5*time.Second, "a's load to give up", func() bool { st := r.odState("a"); return st.Op == nil && st.Waiting == 0 })
	if st := r.odState("c"); st.HeldBy != nil {
		t.Error("a load nobody waits for must let go of c")
	}
	if len(r.events(supervisor.EvLoadFail)) != 0 {
		t.Errorf("a load nobody waits for isn't a failure: %v", r.events(supervisor.EvLoadFail))
	}
	u.release()
}

func TestOnDemandNeverFitsNamesTheBlockers(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32768},
		schedInst{name: "m", load: config.LoadManual, needMB: 20480},
		schedInst{name: "small", load: config.LoadOnDemand, needMB: 4096},
		schedInst{name: "x", load: config.LoadOnDemand, needMB: 16384})
	r.mem.margin = 1024
	r.mem.other[0] = 512
	if err := r.mgr.StartInstance("m"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 5*time.Second, "m running", func() bool { return r.state("m") == supervisor.StateRunning })
	r.mustUse("small")()
	start := time.Now()
	u := r.use("x")
	var nr *supervisor.NoRoomError
	if !errors.As(u.err, &nr) {
		t.Fatalf("want noRoomError, got %v", u.err)
	}
	for _, want := range []string{"x needs 16.0 GB on GPU 0, which has 32.0 GB with 1.0 GB kept free", "always-on and manual models use 20.0 GB there (m)", "other programs 0.5 GB"} {
		if !strings.Contains(u.err.Error(), want) {
			t.Errorf("%q lacks %q", u.err, want)
		}
	}
	if time.Since(start) > 2*time.Second {
		t.Error("a model that can't fit must fail at once")
	}
	if r.state("small") != supervisor.StateRunning || r.starts("x") != 0 {
		t.Error("nothing may be unloaded or started for a model that can't fit")
	}
	if ev := r.events(supervisor.EvLoadFail); len(ev) != 1 || !strings.Contains(ev[0].Msg, "couldn't load on request for the chat: x needs") {
		t.Errorf("load_fail events: %+v", ev)
	}
	// The same failure again doesn't fill the feed.
	r.use("x")
	if ev := r.events(supervisor.EvLoadFail); len(ev) != 1 {
		t.Errorf("repeated failure logged %d times", len(ev))
	}
	// A manual model isn't loaded by a request.
	r.mgr.StopInstance("m")
	var nu *supervisor.NotUsableError
	if u := r.use("m"); !errors.As(u.err, &nu) || u.err.Error() != "m is stopped; start it to get a reply" {
		t.Errorf("a stopped manual model: %v", u.err)
	}
}

func TestOnDemandCrashWhileLoading(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-mode", "crash-after", "--fake-crash-after", "50ms", "--fake-load-delay", "5s"}})
	u := r.use("x")
	var lf *supervisor.LoadFailedError
	if !errors.As(u.err, &lf) || !strings.Contains(u.err.Error(), "x couldn't be loaded: exit status 1") {
		t.Fatalf("got %v", u.err)
	}
	// Not restarted (restart_delay is 50ms in the rig).
	time.Sleep(200 * time.Millisecond)
	if r.state("x") != supervisor.StateCrashed || r.starts("x") != 1 || r.mgr.IsSupervised("x") {
		t.Errorf("after a crash while loading: %s, %d starts, supervised %v", r.state("x"), r.starts("x"), r.mgr.IsSupervised("x"))
	}
	if len(r.events(supervisor.EvLoadFail)) != 1 || len(r.events(supervisor.EvRestart)) != 0 {
		t.Errorf("events: %+v", r.mgr.Events.Recent(20))
	}
	// The next request tries again.
	r.use("x")
	if r.starts("x") != 2 {
		t.Errorf("the next request should try again: %d starts", r.starts("x"))
	}
}

func TestOnDemandRunningModelStillRestartsAfterACrash(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-mode", "crash-after", "--fake-crash-after", "300ms"}})
	r.mustUse("x")()
	// Loaded, it is supervised like any other model: a crash is restarted.
	fakes.WaitFor(t, 10*time.Second, "a restart", func() bool { return r.starts("x") >= 2 })
}

func TestOnDemandOOMRetryUnloadsIdleModels(t *testing.T) {
	flag := filepath.Join(t.TempDir(), "oomed")
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "idle", load: config.LoadOnDemand, needMB: 10000},
		schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-mode", "oom-once", "--fake-flag", flag}})
	r.mustUse("idle")()
	rel := r.mustUse("x")
	defer rel()
	if r.starts("x") != 2 || r.state("idle") != supervisor.StateStopped || r.state("x") != supervisor.StateRunning {
		t.Errorf("x %d starts, idle %s, x %s", r.starts("x"), r.state("idle"), r.state("x"))
	}
	if ev := r.events(supervisor.EvEvict); len(ev) != 1 || ev[0].Model != "idle" {
		t.Errorf("evict: %+v", ev)
	}
	if len(r.events(supervisor.EvOOM)) != 1 {
		t.Errorf("oom events: %+v", r.events(supervisor.EvOOM))
	}
	// Out of VRAM with nothing left to unload: the error says why.
	r2 := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "y", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-mode", "oom"}})
	u := r2.use("y")
	if u.err == nil || !strings.Contains(u.err.Error(), "out of VRAM on GPU 0") || r2.starts("y") != 1 {
		t.Errorf("oom without idle models: %v, %d starts", u.err, r2.starts("y"))
	}
}

func TestOnDemandClientCancelLeavesTheLoadRunning(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-load-delay", "300ms"}})
	r.mem.loadETA = 25000
	ctx, cancel := context.WithCancel(context.Background())
	res, stat := r.goUse(ctx, "x")
	s := waitStatus(t, stat, "loading x (")
	if !strings.Contains(s.Text, "of about 25 s") || s.ETA != 25*time.Second {
		t.Errorf("progress: %+v", s)
	}
	st := r.mgr.Status(r.mgr.Get("x"))
	if st.LoadPhase != supervisor.PhaseLoading || st.Waiting != 1 || st.LoadingETASec == nil || *st.LoadingETASec > 25 || !strings.HasPrefix(st.LoadText, "loading x") {
		t.Errorf("status while loading: %+v", st)
	}
	cancel()
	if u := waitResult(t, res, "the cancelled request"); !errors.Is(u.err, context.Canceled) {
		t.Errorf("got %v", u.err)
	}
	if st := r.odState("x"); st.Waiting != 0 {
		t.Errorf("waiting after cancel: %d", st.Waiting)
	}
	fakes.WaitFor(t, 5*time.Second, "the load to finish anyway", func() bool { return r.state("x") == supervisor.StateRunning })
	fakes.WaitFor(t, 5*time.Second, "the load event", func() bool { return len(r.events(supervisor.EvLoad)) == 1 })
}

func TestOnDemandShutdownFailsWaiters(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-load-delay", "1h"}})
	res, stat := r.goUse(context.Background(), "x")
	waitStatus(t, stat, "loading x")
	down := make(chan struct{})
	go func() { r.mgr.Shutdown(); close(down) }()
	defer func() { <-down }()
	if u := waitResult(t, res, "the waiting request"); !errors.Is(u.err, supervisor.ErrShuttingDown) {
		t.Errorf("got %v", u.err)
	}
	if u := r.use("x"); !errors.Is(u.err, supervisor.ErrShuttingDown) {
		t.Errorf("after shutdown: %v", u.err)
	}
}

func TestOnDemandConfigChangeFailsWaiters(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-load-delay", "1h"}})
	res, stat := r.goUse(context.Background(), "x")
	waitStatus(t, stat, "loading x")
	changed := r.cfg.Instances[0]
	changed.GPUIDs = []int{1}
	r.mgr.ReconcileInstances([]config.InstanceConf{changed})
	u := waitResult(t, res, "the waiting request")
	var gone *supervisor.InstanceGoneError
	if !errors.As(u.err, &gone) || gone.Name != "x" {
		t.Errorf("got %v", u.err)
	}
	if len(r.events(supervisor.EvLoadFail)) != 0 {
		t.Error("an edit isn't a load failure")
	}
}

func TestOnDemandAdminStopFailsWaiters(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-load-delay", "1h"}})
	res, stat := r.goUse(context.Background(), "x")
	waitStatus(t, stat, "loading x")
	if err := r.mgr.StopInstance("x"); err != nil {
		t.Fatal(err)
	}
	if u := waitResult(t, res, "the waiting request"); !errors.Is(u.err, supervisor.ErrStoppedByAdmin) {
		t.Errorf("got %v", u.err)
	}
	if r.state("x") != supervisor.StateStopped {
		t.Errorf("x: %s", r.state("x"))
	}
}

func TestOnDemandWaitsForAStartingModel(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "m", load: config.LoadManual, extra: []string{"--fake-load-delay", "200ms"}})
	if err := r.mgr.StartInstance("m"); err != nil {
		t.Fatal(err)
	}
	res, stat := r.goUse(context.Background(), "m")
	waitStatus(t, stat, "waiting for m to finish loading")
	u := waitResult(t, res, "a request for a starting model")
	if u.err != nil || u.waited <= 0 {
		t.Errorf("got %+v", u)
	}
	u.release()
}

func TestOnDemandMaxWaiting(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-load-delay", "1h"}})
	r.setOnDemand(func(c *config.OnDemandConf) { c.MaxWaiting = 2 })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, s1 := r.goUse(ctx, "x")
	_, s2 := r.goUse(ctx, "x")
	waitStatus(t, s1, "x")
	waitStatus(t, s2, "x")
	var tm *supervisor.TooManyWaitingError
	if u := r.use("x"); !errors.As(u.err, &tm) {
		t.Errorf("a third request: %v", u.err)
	}
}

func TestOnDemandLoadTimeout(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-load-delay", "1h"}})
	r.setOnDemand(func(c *config.OnDemandConf) { c.LoadTimeout = config.Duration{Duration: 150 * time.Millisecond} })
	var to *supervisor.LoadTimeoutError
	if u := r.use("x"); !errors.As(u.err, &to) || !strings.Contains(u.err.Error(), "x wasn't ready within 150ms") {
		t.Errorf("got %v", u.err)
	}
	fakes.WaitFor(t, 5*time.Second, "the load to go on", func() bool { return r.state("x") == supervisor.StateStarting })
}

func TestOnDemandSwitchOffIsAsBefore(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000})
	r.setOnDemand(func(c *config.OnDemandConf) { c.Enabled = false })
	inst := r.mgr.Get("x")
	if r.mgr.Sched.Usable(inst) {
		t.Error("with the switch off an on-request model is a manual one")
	}
	// Use only counts: it neither loads nor refuses.
	u := r.use("x")
	if u.err != nil || u.waited != 0 || r.state("x") != supervisor.StateStopped || r.starts("x") != 0 {
		t.Errorf("switch off: %+v, %s, %d starts", u, r.state("x"), r.starts("x"))
	}
	if st := r.mgr.Status(inst); st.Load != config.LoadOnDemand || st.Usable || st.Inflight != 1 {
		t.Errorf("status: %+v", st)
	}
	u.release()
	if err := r.mgr.StartInstance("x"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 5*time.Second, "x running", func() bool { return r.state("x") == supervisor.StateRunning })
	r.setOnDemand(func(c *config.OnDemandConf) { c.IdleUnload = config.Duration{Duration: time.Millisecond} })
	r.mgr.Sched.CheckIdle(time.Now().Add(time.Hour))
	if r.state("x") != supervisor.StateRunning {
		t.Error("with the switch off nothing is unloaded")
	}
	if st := r.mgr.Status(inst); st.UnloadInSec != nil {
		t.Errorf("no unload countdown with the switch off: %+v", st)
	}
}

// web serves the rig's manager like the real server.
func (r *schedRig) web() *WebServer {
	r.t.Helper()
	if err := config.WriteFileAtomic(r.cfg.Path, []byte("server_bin: "+r.cfg.ServerBin+"\n")); err != nil {
		r.t.Fatal(err)
	}
	r.cfg.Mu.Lock()
	r.cfg.ManagerPort = 8080
	r.cfg.AllowedHosts = []string{"example.com"}
	r.cfg.Mu.Unlock()
	return NewWebServer(r.mgr, r.cfg, hfcache.NewDownloadManager())
}

func TestOnDemandIdleUnload(t *testing.T) {
	never := config.Duration{Duration: 0}
	r := newSchedRig(t, map[int]int64{0: 32000, 1: 32000},
		schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000},
		schedInst{name: "y", load: config.LoadOnDemand, needMB: 1000, idle: &never},
		schedInst{name: "m", load: config.LoadManual, needMB: 1000, gpus: []int{1}})
	r.setOnDemand(func(c *config.OnDemandConf) { c.IdleUnload = config.Duration{Duration: 30 * time.Minute} })
	relX := r.mustUse("x")
	r.mustUse("y")()
	if err := r.mgr.StartInstance("m"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 5*time.Second, "m running", func() bool { return r.state("m") == supervisor.StateRunning })
	later := time.Now().Add(time.Hour)
	r.mgr.Sched.CheckIdle(later)
	if r.state("x") != supervisor.StateRunning {
		t.Fatal("a model with a request running must not be unloaded")
	}
	if st := r.mgr.Status(r.mgr.Get("x")); st.Inflight != 1 || st.UnloadInSec != nil || st.IdleForSec != nil {
		t.Errorf("busy status: %+v", st)
	}
	relX()
	st := r.mgr.Status(r.mgr.Get("x"))
	if st.UnloadInSec == nil || *st.UnloadInSec < 1790 || *st.UnloadInSec > 1800 || st.IdleForSec == nil || *st.IdleForSec > 5 {
		t.Errorf("idle status: idle %v, unload in %v", st.IdleForSec, st.UnloadInSec)
	}
	if st := r.mgr.Status(r.mgr.Get("y")); st.UnloadInSec != nil {
		t.Errorf("idle_unload 0 never unloads: %+v", st)
	}
	r.mgr.Sched.CheckIdle(time.Now().Add(29 * time.Minute))
	if r.state("x") != supervisor.StateRunning {
		t.Fatal("unloaded before its idle time")
	}
	r.mgr.Sched.CheckIdle(later)
	if r.state("x") != supervisor.StateStopped || r.state("y") != supervisor.StateRunning || r.state("m") != supervisor.StateRunning {
		t.Errorf("after an hour: x %s y %s m %s", r.state("x"), r.state("y"), r.state("m"))
	}
	if ev := r.events(supervisor.EvIdleUnload); len(ev) != 1 || ev[0].Model != "x" || ev[0].Msg != "unloaded after 30 min idle" {
		t.Errorf("events: %+v", ev)
	}

	// The loop does it by itself; a request while it unloads loads it again.
	r.setOnDemand(func(c *config.OnDemandConf) { c.IdleUnload = config.Duration{Duration: 50 * time.Millisecond} })
	supervisor.IdleCheckEvery = 10 * time.Millisecond
	r.mustUse("x")()
	r.mgr.Sched.StartIdleLoop()
	fakes.WaitFor(t, 5*time.Second, "the idle loop to unload x", func() bool { return r.state("x") == supervisor.StateStopped })
	r.mustUse("x")()
	if r.starts("x") != 3 {
		t.Errorf("x started %d times", r.starts("x"))
	}
}

func TestOnDemandMakeRoom(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000},
		schedInst{name: "a", load: config.LoadOnDemand, needMB: 20000},
		schedInst{name: "x", load: config.LoadOnDemand, needMB: 20000},
		schedInst{name: "m", load: config.LoadManual, needMB: 1000})
	ws := r.web()
	relA := r.mustUse("a")
	rr := doJSON(t, ws, "POST", "/api/instances/x/start?make_room=1", nil)
	if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "x fits only once a is busy (1 request); try again then") {
		t.Errorf("make room with a busy model: %d %s", rr.Code, rr.Body)
	}
	if r.state("a") != supervisor.StateRunning || r.starts("x") != 0 {
		t.Error("a refused make room must change nothing")
	}
	relA()
	rr = doJSON(t, ws, "POST", "/api/instances/x/start?make_room=1", nil)
	if rr.Code != http.StatusOK {
		t.Fatalf("make room: %d %s", rr.Code, rr.Body)
	}
	if r.state("a") != supervisor.StateStopped {
		t.Errorf("a: %s", r.state("a"))
	}
	fakes.WaitFor(t, 5*time.Second, "x loaded", func() bool { ev := r.events(supervisor.EvLoad); return len(ev) == 2 })
	if ev := r.events(supervisor.EvLoad); !strings.Contains(ev[0].Msg, "by an admin, making room") || r.state("x") != supervisor.StateRunning {
		t.Errorf("load events: %+v", ev)
	}
	if rr := doJSON(t, ws, "POST", "/api/instances/m/start?make_room=1", nil); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "isn't loaded on request") {
		t.Errorf("make room for a manual model: %d %s", rr.Code, rr.Body)
	}
	r.setOnDemand(func(c *config.OnDemandConf) { c.Enabled = false })
	if rr := doJSON(t, ws, "POST", "/api/instances/a/start?make_room=1", nil); rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "load on request is off") {
		t.Errorf("make room with the switch off: %d %s", rr.Code, rr.Body)
	}
	// The status API carries the new fields.
	sts := instanceStatuses(t, ws)
	if sts["x"].Load != config.LoadOnDemand || !sts["x"].Usable || sts["m"].Load != config.LoadManual || sts["a"].Usable {
		t.Errorf("statuses: %+v", sts)
	}
}

func TestOnDemandAdminStopOverHTTP(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "x", load: config.LoadOnDemand, needMB: 1000, extra: []string{"--fake-load-delay", "1h"}})
	ws := r.web()
	res, stat := r.goUse(context.Background(), "x")
	waitStatus(t, stat, "loading x")
	if rr := doJSON(t, ws, "POST", "/api/instances/x/stop", nil); rr.Code != http.StatusOK {
		t.Fatalf("stop: %d %s", rr.Code, rr.Body)
	}
	if u := waitResult(t, res, "the waiting request"); u.err == nil || u.err.Error() != "stopped by an admin" {
		t.Errorf("got %v", u.err)
	}
}
