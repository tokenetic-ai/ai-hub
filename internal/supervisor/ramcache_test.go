package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

func TestPlanRAM(t *testing.T) {
	g := int64(Gib)
	files := []ramFile{
		{Path: "a", Size: 20 * g, Resident: 20 * g},
		{Path: "b", Size: 10 * g},
		{Path: "c", Size: 8 * g, Resident: 2 * g},
	}
	names := func(fs []ramFile) string {
		var out []string
		for _, f := range fs {
			out = append(out, f.Path)
		}
		return strings.Join(out, ",")
	}
	for _, tc := range []struct {
		name         string
		budget, room int64
		lock         bool
		locked       string
		want, stop   string
	}{
		{"all fit", 64 * g, 64 * g, false, "", "a,b,c", ""},
		{"budget counts whole files, resident or not", 30 * g, 64 * g, false, "", "a,b", "budget"},
		{"resident pages cost no room", 64 * g, 16 * g, false, "", "a,b,c", ""},
		{"room stops at the first that doesn't fit", 64 * g, 12 * g, false, "", "a,b", "reserve"},
		{"strictly most recent first", 64 * g, 5 * g, false, "", "a", "reserve"},
		{"lock: every unlocked byte leaves MemAvailable", 64 * g, 25 * g, true, "", "a", "reserve"},
		{"lock: locked files cost nothing more", 64 * g, 19 * g, true, "a", "a,b,c", ""},
		{"below the reserve already: nothing", 64 * g, -g, false, "", "", "reserve"},
	} {
		in := append([]ramFile(nil), files...)
		for i := range in {
			in[i].Locked = strings.Contains(tc.locked, in[i].Path)
		}
		keep, stop := planRAM(in, tc.budget, tc.room, tc.lock)
		if names(keep) != tc.want || stop != tc.stop {
			t.Errorf("%s: kept %q (stop %q), want %q (%q)", tc.name, names(keep), stop, tc.want, tc.stop)
		}
	}
}

func TestCacheRAMMB(t *testing.T) {
	for args, want := range map[string]int64{
		"":                  defaultCacheRAMMB,
		"--cache-ram 2048":  2048,
		"-cram 0":           0,
		"--cache-ram=512":   512,
		"--cache-ram -1":    defaultCacheRAMMB,
		"--cache-ram lots":  defaultCacheRAMMB,
		"-c 4096 -fa on -v": defaultCacheRAMMB,
	} {
		if got := cacheRAMMB(strings.Fields(args)); got != want {
			t.Errorf("%q: %d, want %d", args, got, want)
		}
	}
}

type ramRig struct {
	t   *testing.T
	cfg *config.Config
	mgr *Manager
	sys *fakeRAM
	dir string
}

// newRAMRig has on-request models whose files are sparse files of the given
// GiB (nothing is written to disk).
func newRAMRig(t *testing.T, models map[string]int64) *ramRig {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "llama-server")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	sys := &fakeRAM{avail: 200 * Gib, res: map[string]int64{}, size: map[string]int64{}, locked: map[string]bool{}}
	cfg := &config.Config{ServerBin: bin, Host: "127.0.0.1", NGL: 99, ContextLength: 4096, GPUBackend: "rocm",
		OnDemand: config.OnDemandConf{Enabled: true}, RAMCache: config.RAMCacheConf{Enabled: true, BudgetGB: 100, ReserveGB: 16}}
	names := make([]string, 0, len(models))
	for n := range models {
		names = append(names, n)
	}
	slices.Sort(names)
	for i, n := range names {
		p := filepath.Join(dir, n+".gguf")
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(models[n] * Gib); err != nil {
			t.Fatal(err)
		}
		f.Close()
		sys.size[p] = models[n] * Gib
		cfg.Instances = append(cfg.Instances, config.InstanceConf{Name: n, Model: p, Port: 9001 + i, GPUIDs: []int{0}, Load: config.LoadOnDemand})
	}
	mgr := NewManager(cfg)
	mgr.Ram.sys = sys
	return &ramRig{t: t, cfg: cfg, mgr: mgr, sys: sys, dir: dir}
}

// used marks name as used at the given time ago.
func (r *ramRig) used(name string, ago time.Duration) {
	inst := r.mgr.Get(name)
	r.mgr.Sched.Mu.Lock()
	r.mgr.Sched.StateLocked(inst).LastUsed = time.Now().Add(-ago)
	r.mgr.Sched.Mu.Unlock()
}

func (r *ramRig) setState(name string, st InstanceState) {
	inst := r.mgr.Get(name)
	inst.Mu.Lock()
	inst.RawState = st
	inst.Mu.Unlock()
}

func (r *ramRig) path(name string) string { return filepath.Join(r.dir, name+".gguf") }

func (r *ramRig) pass() { r.mgr.Ram.pass(context.Background()) }

func TestRAMCacheWarmsMostRecentlyUsedWithinBudget(t *testing.T) {
	r := newRAMRig(t, map[string]int64{"a": 40, "b": 30, "c": 30, "d": 10})
	r.used("a", time.Hour)
	r.used("b", time.Minute)
	r.used("c", 10*time.Minute)
	r.used("d", 2*time.Hour)
	r.pass()
	// b, c, a = 100 GiB = the budget; d would pass it.
	if got := r.sys.took(); !slices.Equal(got, []string{"warm b.gguf", "warm c.gguf", "warm a.gguf"}) {
		t.Errorf("warmed %q", got)
	}
	st := r.mgr.Ram.Status()
	if !st.Enabled || st.KeptMB != 100*1024 || st.UsedMB != 100*1024 || st.Stop != "budget" || len(st.Files) != 4 {
		t.Errorf("status: %+v", st)
	}
	if st.Files[3].Name != "d.gguf" || st.Files[3].Kept || st.Files[0].ResidentPct != 100 {
		t.Errorf("files: %+v", st.Files)
	}
	if pct, ok := r.mgr.Ram.InstancePct("b"); !ok || pct != 100 {
		t.Errorf("b: %d %v", pct, ok)
	}
	if pct, ok := r.mgr.Ram.ModelPct(r.path("d")); !ok || pct != 0 {
		t.Errorf("d on the Models page: %d %v", pct, ok)
	}
	if _, ok := r.mgr.Ram.ModelPct(filepath.Join(r.dir, "other.gguf")); ok {
		t.Error("an untracked file has no figure")
	}
	// Already resident: nothing to read again.
	r.pass()
	if got := r.sys.took(); len(got) != 0 {
		t.Errorf("second pass: %q", got)
	}
}

func TestRAMCacheKeepsTheReserveAndPromptCaches(t *testing.T) {
	r := newRAMRig(t, map[string]int64{"a": 20, "b": 20, "loaded": 5})
	r.used("a", time.Minute)
	r.used("b", time.Hour)
	extra := []string{"--cache-ram", "4096"}
	r.cfg.Instances[2].ExtraArgs = &extra
	r.mgr = NewManager(r.cfg)
	r.mgr.Ram.sys = r.sys
	r.used("a", time.Minute)
	r.used("b", time.Hour)
	r.setState("loaded", StateRunning)
	// room = 45 − 16 reserve − 4 prompt cache = 25 GiB: the loaded model's
	// files (5, newest) and a (20) fit, b doesn't.
	r.sys.avail = 45 * Gib
	r.pass()
	if got := r.sys.took(); !slices.Equal(got, []string{"warm loaded.gguf", "warm a.gguf"}) {
		t.Errorf("warmed %q", got)
	}
	st := r.mgr.Ram.Status()
	if st.Stop != "reserve" || st.CacheRAMMB != 4096 || st.MemAvailableMB != 45*1024 || st.ReserveMB != 16*1024 {
		t.Errorf("status: %+v", st)
	}
}

func TestRAMCacheLocks(t *testing.T) {
	r := newRAMRig(t, map[string]int64{"a": 30, "b": 30})
	r.cfg.RAMCache.Lock = true
	r.cfg.RAMCache.BudgetGB = 60
	r.used("a", time.Minute)
	r.used("b", time.Hour)
	r.pass()
	if got := r.sys.took(); !slices.Equal(got, []string{"lock a.gguf", "lock b.gguf"}) {
		t.Errorf("locked %q", got)
	}
	st := r.mgr.Ram.Status()
	if !st.Files[0].Locked || !st.Files[1].Locked || st.LockError != "" {
		t.Errorf("status: %+v", st)
	}
	// The budget shrinks: the older file is unpinned, the newer stays.
	r.cfg.RAMCache.BudgetGB = 40
	r.pass()
	if got := r.sys.took(); !slices.Equal(got, []string{"unlock b.gguf"}) {
		t.Errorf("after shrinking: %q", got)
	}
	// Off: everything is unpinned.
	r.cfg.RAMCache.Enabled = false
	r.pass()
	if got := r.sys.took(); !slices.Equal(got, []string{"unlock a.gguf"}) {
		t.Errorf("turned off: %q", got)
	}
	if _, ok := r.mgr.Ram.InstancePct("a"); ok {
		t.Error("no In RAM figure while the tier is off")
	}
	if st := r.mgr.Ram.Status(); st.Enabled || st.LockError != "" || len(st.Files) != 2 {
		t.Errorf("off: %+v", st)
	}
}

func TestRAMCacheLockDeniedFallsBackToWarming(t *testing.T) {
	r := newRAMRig(t, map[string]int64{"a": 10})
	r.cfg.RAMCache.Lock = true
	r.sys.denyLock = true
	r.pass()
	if got := r.sys.took(); !slices.Equal(got, []string{"lock denied a.gguf", "warm a.gguf"}) {
		t.Errorf("calls %q", got)
	}
	if st := r.mgr.Ram.Status(); !strings.Contains(st.LockError, "LimitMEMLOCK") || st.Files[0].Locked || st.Files[0].ResidentPct != 100 {
		t.Errorf("status: %+v", st)
	}
	r.sys.denyLock = false
	r.pass()
	if st := r.mgr.Ram.Status(); st.LockError != "" || !st.Files[0].Locked {
		t.Errorf("once allowed: %+v", st)
	}
	r.mgr.Ram.stop()
	if got := r.sys.took(); !slices.Contains(got, "unlock a.gguf") {
		t.Errorf("stop must unpin: %q", got)
	}
}

func TestRAMCacheWaitsWhileAModelLoads(t *testing.T) {
	r := newRAMRig(t, map[string]int64{"a": 10, "busy": 1})
	oldPoll := ramPausePoll
	ramPausePoll = time.Millisecond
	t.Cleanup(func() { ramPausePoll = oldPoll })
	r.setState("busy", StateStarting)
	done := make(chan struct{})
	go func() {
		defer close(done)
		r.pass()
	}()
	fakes.WaitFor(t, 5*time.Second, "paused", func() bool { return r.mgr.Ram.Status().Paused })
	select {
	case <-done:
		t.Fatal("warming went on while a model loaded")
	default:
	}
	r.setState("busy", StateRunning)
	<-done
	if got := r.sys.took(); !slices.Contains(got, "warm a.gguf") {
		t.Errorf("calls %q", got)
	}
	if r.mgr.Ram.Status().Paused {
		t.Error("still paused")
	}
}

func TestRAMCacheWarnsAboutDIO(t *testing.T) {
	r := newRAMRig(t, map[string]int64{"a": 1, "b": 1})
	r.cfg.Instances[0].LoadMode = "dio"
	r.mgr = NewManager(r.cfg)
	r.mgr.Ram.sys = r.sys
	r.pass()
	st := r.mgr.Ram.Status()
	if len(st.Warnings) != 1 || !strings.Contains(st.Warnings[0], "dio") || !strings.HasSuffix(st.Warnings[0], " a") {
		t.Errorf("warnings: %q", st.Warnings)
	}
}

func TestRAMCacheElsewhere(t *testing.T) {
	cfg := &config.Config{ServerBin: "/x", RAMCache: config.RAMCacheConf{Enabled: true, BudgetGB: 8}}
	mgr := NewManager(cfg)
	mgr.Ram.sys = unsupportedRAM{&fakeRAM{}}
	mgr.Ram.pass(context.Background())
	st := mgr.Ram.Status()
	if st.Supported || !strings.Contains(st.Reason, "Linux") || len(st.Files) != 0 {
		t.Errorf("status: %+v", st)
	}
	if mgr.Ram.ResidentMB([]string{"/x"}) != nil {
		t.Error("no page cache figure where it can't be read")
	}
}

type unsupportedRAM struct{ *fakeRAM }

func (unsupportedRAM) Supported() (bool, string) { return false, "keeping models in RAM needs Linux" }

func TestRAMCacheLoopStartsAndStops(t *testing.T) {
	r := newRAMRig(t, map[string]int64{"a": 1})
	warm := func() bool {
		r.sys.mu.Lock()
		defer r.sys.mu.Unlock()
		return r.sys.res[r.path("a")] > 0
	}
	r.mgr.Ram.Start()
	fakes.WaitFor(t, 5*time.Second, "first pass", warm)
	r.sys.mu.Lock()
	delete(r.sys.res, r.path("a"))
	r.sys.mu.Unlock()
	r.mgr.Ram.Kick()
	fakes.WaitFor(t, 5*time.Second, "kicked pass", warm)
	r.mgr.Ram.stop()
	r.mgr.Ram.stop() // twice is harmless
	r.mgr.Ram.Kick()
}
