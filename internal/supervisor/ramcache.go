package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// The RAM tier keeps the model files of on-request models in the host's
// page cache, most recently used first, so loading one again reads RAM
// instead of the disk. llama.cpp can't keep weights in RAM itself between
// runs, but every load mode except dio reads through the page cache.
// Linux only: residency comes from mincore, warming reads with
// posix_fadvise(SEQUENTIAL) at idle I/O priority, and lock pins files with
// mlock inside AI Hub.

const (
	// defaultCacheRAMMB is llama-server's --cache-ram default: each process
	// may keep this much prompt cache in host RAM.
	defaultCacheRAMMB = 8192
	Gib               = 1 << 30
	Mib               = 1 << 20
)

func gbBytes(gb float64) int64 { return int64(gb * float64(Gib)) }

// RamOS is what the tier needs from the system: sysRAM, or a fake in tests.
type RamOS interface {
	// supported says whether the tier can run here, and why not.
	Supported() (bool, string)
	// memInfo is MemAvailable and MemTotal in bytes.
	MemInfo() (avail, total int64, err error)
	// resident is how many bytes of path are in the page cache.
	Resident(path string) (int64, error)
	// warm reads path sequentially into the page cache, calling pause
	// between chunks (it waits while a model loads; an error stops).
	Warm(ctx context.Context, path string, pause func(context.Context) error) error
	// lock pins path in RAM; a *lockDeniedError when the system refuses.
	Lock(ctx context.Context, path string, pause func(context.Context) error) (RamLock, error)
}

type RamLock interface{ Unlock() }

// NewRAMSys is the system the Manager's tier uses; the UI rig swaps in a fake.
var NewRAMSys = func() RamOS { return SysRAM{} }

// LockDeniedError: mlock was refused (RLIMIT_MEMLOCK, no CAP_IPC_LOCK, or no
// memory); the tier then warms without locking.
type LockDeniedError struct{ Err error }

func (e *LockDeniedError) Error() string { return e.Err.Error() }

var errRAMStopped = errors.New("the RAM tier was turned off")

// Vars so tests can shorten them.
var (
	ramEvery            = time.Minute            // residency is recomputed this often
	ramPausePoll        = 500 * time.Millisecond // while a model loads, warming waits
	ramWarmRate   int64 = Gib                    // bytes per second at most
	ramWarmChunk  int64 = 8 * Mib
	ramLockChunk  int64 = 256 * Mib
	RamFreshAfter       = 15 * time.Second // GET /api/ramcache refreshes older figures
)

// ramFile is one model file the tier may keep.
type ramFile struct {
	Path      string
	Size      int64
	Resident  int64
	Locked    bool
	Instances []string
	Last      time.Time // its newest instance's last use
	DIO       bool      // an instance reads it with load_mode dio
}

// planRAM picks the files to keep: most recently used first (files must be
// sorted so), while their total stays within budget and what they still take
// from RAM fits room (MemAvailable − reserve − the prompt caches). Without
// lock, what's already resident costs nothing more (page cache counts as
// available); with lock, a locked file costs nothing more and any other its
// whole size (locked pages leave MemAvailable). It stops at the first file
// that doesn't fit and says why: "budget" or "reserve".
func planRAM(files []ramFile, budget, room int64, lock bool) (keep []ramFile, stop string) {
	var used int64
	for _, f := range files {
		if used+f.Size > budget {
			return keep, "budget"
		}
		cost := max(0, f.Size-f.Resident)
		if lock {
			cost = f.Size
			if f.Locked {
				cost = 0
			}
		}
		if cost > room {
			return keep, "reserve"
		}
		room -= cost
		used += f.Size
		keep = append(keep, f)
	}
	return keep, ""
}

// cacheRAMMB is how much prompt cache a llama-server with these arguments
// may keep in host RAM (--cache-ram, MiB; unset or -1 (no limit) count as
// the default).
func cacheRAMMB(args []string) int64 {
	v := config.ArgValue(args, "--cache-ram", "-cram")
	if v == "" {
		return defaultCacheRAMMB
	}
	n, err := strconv.ParseInt(v, 10, 64)
	if err != nil || n < 0 {
		return defaultCacheRAMMB
	}
	return n
}

// ramStatus is GET /api/ramcache: the Settings card.
type ramStatus struct {
	Supported      bool            `json:"supported"`
	Reason         string          `json:"reason,omitempty"`
	Enabled        bool            `json:"enabled"`
	Lock           bool            `json:"lock"`
	BudgetMB       int64           `json:"budget_mb"`
	KeptMB         int64           `json:"kept_mb"` // size of the files kept
	UsedMB         int64           `json:"used_mb"` // of which in RAM now
	MemAvailableMB int64           `json:"mem_available_mb"`
	MemTotalMB     int64           `json:"mem_total_mb"`
	ReserveMB      int64           `json:"reserve_mb"`
	CacheRAMMB     int64           `json:"cache_ram_mb"`
	Stop           string          `json:"stop,omitempty"` // budget, reserve
	Warming        string          `json:"warming,omitempty"`
	Paused         bool            `json:"paused,omitempty"`
	LockError      string          `json:"lock_error,omitempty"`
	Warnings       []string        `json:"warnings,omitempty"`
	Files          []ramFileStatus `json:"files"`
	At             int64           `json:"at"`
}

type ramFileStatus struct {
	Path        string   `json:"path"`
	Name        string   `json:"name"`
	Instances   []string `json:"instances"`
	SizeMB      int64    `json:"size_mb"`
	ResidentPct int      `json:"resident_pct"`
	Kept        bool     `json:"kept"`
	Locked      bool     `json:"locked"`
}

func pctOf(part, whole int64) int {
	if whole <= 0 {
		return 0
	}
	return int(min(100, part*100/whole))
}

// ramCache runs the tier: one goroutine plans, warms, locks and measures;
// everything else reads its last status.
type ramCache struct {
	mgr *Manager
	sys RamOS

	kickCh chan struct{}
	quit   chan struct{}
	wg     sync.WaitGroup

	mu      sync.Mutex
	st      ramStatus
	byInst  map[string][2]int64 // instance → resident, size of its files
	byPath  map[string][2]int64 // tracked file (as named and resolved) → resident, size
	locks   map[string]RamLock  // pass goroutine only (and stop, after it ended)
	lockErr string
	started bool
	stopped bool
	warned  string // the dio warning last logged
}

func NewRAMCache(m *Manager, sys RamOS) *ramCache {
	return &ramCache{mgr: m, sys: sys, kickCh: make(chan struct{}, 1), quit: make(chan struct{}), locks: map[string]RamLock{},
		byInst: map[string][2]int64{}, byPath: map[string][2]int64{}}
}

// Start runs the tier until stop. The first pass warms the most recently
// used models' files (by model_runs) after the boot's starts.
func (c *ramCache) Start() {
	c.mu.Lock()
	if c.started || c.stopped {
		c.mu.Unlock()
		return
	}
	c.started = true
	c.mu.Unlock()
	c.wg.Add(1)
	go func() {
		defer c.wg.Done()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			<-c.quit
			cancel()
		}()
		t := time.NewTicker(ramEvery)
		defer t.Stop()
		for {
			c.pass(ctx)
			select {
			case <-c.quit:
				return
			case <-t.C:
			case <-c.kickCh:
			}
		}
	}()
}

// Kick asks for a pass soon (a model unloaded, the settings changed).
func (c *ramCache) Kick() {
	if c == nil {
		return
	}
	select {
	case c.kickCh <- struct{}{}:
	default:
	}
}

// stop ends the goroutine and unpins every file.
func (c *ramCache) stop() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.stopped {
		c.mu.Unlock()
		return
	}
	c.stopped = true
	close(c.quit)
	c.mu.Unlock()
	c.wg.Wait()
	for p, l := range c.locks {
		l.Unlock()
		delete(c.locks, p)
	}
}

func (c *ramCache) conf() config.RAMCacheConf {
	c.mgr.Cfg.Mu.RLock()
	defer c.mgr.Cfg.Mu.RUnlock()
	return c.mgr.Cfg.RAMCache
}

// loading reports whether a model is starting: warming then waits, since it
// would compete for the disk.
func (c *ramCache) loading() bool {
	for _, inst := range c.mgr.Instances() {
		if s := inst.State(); s == StateStarting || s == StateRestarting {
			return true
		}
	}
	return false
}

// pause waits while a model loads; it stops the work when the tier was
// turned off or AI Hub is stopping.
func (c *ramCache) pause(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !c.conf().Enabled {
			return errRAMStopped
		}
		if !c.loading() {
			c.setPaused(false)
			return nil
		}
		c.setPaused(true)
		t := time.NewTimer(ramPausePoll)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

func (c *ramCache) setPaused(p bool) {
	c.mu.Lock()
	c.st.Paused = p
	c.mu.Unlock()
}

func (c *ramCache) setWarming(path string) {
	c.mu.Lock()
	c.st.Warming = path
	if path == "" {
		c.st.Paused = false
	}
	c.mu.Unlock()
}

// candidates are the files of the on-request llama-server models, most
// recently used first, and the prompt cache the loaded llama-servers may
// keep in RAM.
func (c *ramCache) candidates() (files []ramFile, cacheMB int64) {
	cfg := c.mgr.Cfg
	byPath := map[string]*ramFile{}
	var order []*ramFile
	for _, inst := range c.mgr.Instances() {
		conf := inst.Conf
		cfg.Mu.RLock()
		isLlama := config.LlamaServerConf(conf, cfg)
		global := cfg.LoadMode
		cfg.Mu.RUnlock()
		if !isLlama {
			continue
		}
		state := inst.State()
		if HoldsVRAM(state) {
			if spec, err := BuildLaunch(conf, cfg); err == nil {
				cacheMB += cacheRAMMB(spec.Args)
			}
		}
		if conf.Role != "" || conf.LoadModeOrDefault() != config.LoadOnDemand {
			continue
		}
		id := Identify(conf, cfg)
		if !id.Ok || id.model == "" {
			continue
		}
		last := c.mgr.Sched.lastUse(inst)
		if HoldsVRAM(state) {
			last = time.Now()
		}
		if last.IsZero() {
			if r, ok := c.mgr.Vram.Run(id.Hash); ok {
				last = time.Unix(r.UpdatedAt, 0)
			}
		}
		paths := ModelParts(id.model)
		if id.mmproj != "" {
			paths = append(paths, id.mmproj)
		}
		dio := effectiveLoadMode(conf.LoadMode, global) == "dio" || config.ArgValue(launchArgs(conf, cfg), "-lm", "--load-mode") == "dio"
		for _, p := range paths {
			key := p
			if real, err := filepath.EvalSymlinks(p); err == nil {
				key = real // the HF cache links several names to one blob
			}
			f := byPath[key]
			if f == nil {
				fi, err := os.Stat(p)
				if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 {
					continue
				}
				f = &ramFile{Path: p, Size: fi.Size()}
				byPath[key] = f
				order = append(order, f)
			}
			f.Instances = append(f.Instances, conf.Name)
			if last.After(f.Last) {
				f.Last = last
			}
			f.DIO = f.DIO || dio
		}
	}
	for _, f := range order {
		files = append(files, *f)
	}
	sort.SliceStable(files, func(i, j int) bool { return files[i].Last.After(files[j].Last) })
	return files, cacheMB
}

func launchArgs(conf config.InstanceConf, cfg *config.Config) []string {
	spec, err := BuildLaunch(conf, cfg)
	if err != nil {
		return nil
	}
	return spec.Args
}

// pass plans the tier once: unpin what left the budget, warm or pin what's
// in it, and measure residency.
func (c *ramCache) pass(ctx context.Context) {
	conf := c.conf()
	ok, reason := c.sys.Supported()
	st := ramStatus{Supported: ok, Reason: reason, Enabled: conf.Enabled, Lock: conf.Lock, BudgetMB: gbBytes(conf.BudgetGB) / Mib,
		ReserveMB: gbBytes(conf.ReserveGB) / Mib, Files: []ramFileStatus{}}
	if !ok {
		c.publish(st, nil, nil)
		return
	}
	files, cacheMB := c.candidates()
	st.CacheRAMMB = cacheMB
	for i := range files {
		files[i].Resident, _ = c.sys.Resident(files[i].Path)
		_, files[i].Locked = c.locks[files[i].Path]
	}
	var keep []ramFile
	if conf.Enabled {
		avail, total, err := c.sys.MemInfo()
		if err != nil {
			st.Warnings = append(st.Warnings, "can't read /proc/meminfo: "+err.Error())
		} else {
			st.MemAvailableMB, st.MemTotalMB = avail/Mib, total/Mib
			room := avail - gbBytes(conf.ReserveGB) - cacheMB*Mib
			keep, st.Stop = planRAM(files, gbBytes(conf.BudgetGB), room, conf.Lock)
		}
		var dio []string
		for _, f := range files {
			if f.DIO {
				dio = append(dio, f.Instances...)
			}
		}
		if len(dio) > 0 {
			w := "load_mode dio reads around the page cache, so the RAM tier doesn't speed up " + strings.Join(dedupe(dio), ", ")
			st.Warnings = append(st.Warnings, w)
			if c.warned != w {
				log.Printf("ram cache: %s", w)
			}
			c.warned = w
		}
	}
	kept := map[string]bool{}
	for _, f := range keep {
		kept[f.Path] = true
	}
	for p, l := range c.locks {
		if !kept[p] {
			l.Unlock()
			delete(c.locks, p)
		}
	}
	c.publish(st, files, kept)
	for _, f := range keep {
		if ctx.Err() != nil || !c.conf().Enabled {
			break
		}
		if err := c.keepFile(ctx, f, conf, cacheMB); err != nil {
			if !errors.Is(err, context.Canceled) && !errors.Is(err, errRAMStopped) {
				log.Printf("ram cache: %s: %v", f.Path, err)
			}
			break
		}
	}
	c.setWarming("")
	// Measure again after the work.
	for i := range files {
		files[i].Resident, _ = c.sys.Resident(files[i].Path)
		_, files[i].Locked = c.locks[files[i].Path]
	}
	if conf.Enabled {
		if avail, total, err := c.sys.MemInfo(); err == nil {
			st.MemAvailableMB, st.MemTotalMB = avail/Mib, total/Mib
		}
	}
	c.publish(st, files, kept)
}

// keepFile pins (lock) or warms one kept file. A refused lock falls back to
// warming, with the reason shown on the card.
func (c *ramCache) keepFile(ctx context.Context, f ramFile, conf config.RAMCacheConf, cacheMB int64) error {
	if conf.Lock {
		if _, ok := c.locks[f.Path]; ok {
			return nil
		}
		// MemAvailable is read again: the files locked before took from it.
		if avail, _, err := c.sys.MemInfo(); err == nil && f.Size > avail-gbBytes(conf.ReserveGB)-cacheMB*Mib {
			return nil
		}
		c.setWarming(f.Path)
		l, err := c.sys.Lock(ctx, f.Path, c.pause)
		if err == nil {
			c.locks[f.Path] = l
			c.mu.Lock()
			c.lockErr = ""
			c.mu.Unlock()
			return nil
		}
		var denied *LockDeniedError
		if !errors.As(err, &denied) {
			return err
		}
		c.mu.Lock()
		if c.lockErr == "" {
			log.Printf("ram cache: couldn't lock %s (%v); warming without locking. Set LimitMEMLOCK=infinity in the service (docs/INSTALL.md)", f.Path, err)
		}
		c.lockErr = fmt.Sprintf("couldn't lock the files (%v): set LimitMEMLOCK=infinity in the service; warming them without locking", err)
		c.mu.Unlock()
	}
	if f.Size > 0 && f.Resident*100/f.Size >= 99 {
		return nil
	}
	c.setWarming(f.Path)
	return c.sys.Warm(ctx, f.Path, c.pause)
}

// publish stores what the card and the rows show.
func (c *ramCache) publish(st ramStatus, files []ramFile, kept map[string]bool) {
	byInst := map[string][2]int64{}
	byPath := map[string][2]int64{}
	for _, f := range files {
		fs := ramFileStatus{Path: f.Path, Name: filepath.Base(f.Path), Instances: f.Instances, SizeMB: f.Size / Mib,
			ResidentPct: pctOf(f.Resident, f.Size), Kept: kept[f.Path], Locked: f.Locked}
		st.Files = append(st.Files, fs)
		byPath[f.Path] = [2]int64{f.Resident, f.Size}
		if real, err := filepath.EvalSymlinks(f.Path); err == nil {
			byPath[real] = byPath[f.Path]
		}
		if kept[f.Path] {
			st.KeptMB += f.Size / Mib
			st.UsedMB += f.Resident / Mib
		}
		for _, n := range f.Instances {
			v := byInst[n]
			v[0] += f.Resident
			v[1] += f.Size
			byInst[n] = v
		}
	}
	st.At = time.Now().Unix()
	c.mu.Lock()
	st.Warming, st.Paused = c.st.Warming, c.st.Paused
	st.LockError = c.lockErr
	if !st.Enabled || !st.Lock {
		st.LockError = ""
	}
	c.st, c.byInst, c.byPath = st, byInst, byPath
	c.mu.Unlock()
}

func (c *ramCache) Status() ramStatus {
	c.mu.Lock()
	defer c.mu.Unlock()
	st := c.st
	st.Files = append([]ramFileStatus{}, c.st.Files...)
	if !st.Supported && st.Reason == "" {
		st.Supported, st.Reason = c.sys.Supported()
		st.Enabled = c.conf().Enabled
	}
	return st
}

// InstancePct is how much of an instance's model files is in RAM, when the
// tier is on and tracks it.
func (c *ramCache) InstancePct(name string) (int, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.byInst[name]
	if !ok || !c.st.Enabled || v[1] == 0 {
		return 0, false
	}
	return pctOf(v[0], v[1]), true
}

// ModelPct is how much of a model (all its parts) the tier holds in RAM, for
// the Models page; only for files it tracks.
func (c *ramCache) ModelPct(path string) (int, bool) {
	if c == nil {
		return 0, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.st.Enabled {
		return 0, false
	}
	var res, size int64
	found := false
	for _, p := range ModelParts(path) {
		v, ok := c.byPath[p]
		if !ok {
			if real, err := filepath.EvalSymlinks(p); err == nil {
				v, ok = c.byPath[real]
			}
		}
		if ok {
			found = true
			res += v[0]
			size += v[1]
		}
	}
	return pctOf(res, size), found
}

// ResidentMB is how much of the given files is in the page cache, for the
// dashboard's storage card; nil where that can't be read.
func (c *ramCache) ResidentMB(paths []string) *int64 {
	if c == nil {
		return nil
	}
	if ok, _ := c.sys.Supported(); !ok {
		return nil
	}
	var sum int64
	for _, p := range paths {
		if r, err := c.sys.Resident(p); err == nil {
			sum += r
		}
	}
	mb := sum / Mib
	return &mb
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
