package supervisor

import (
	"context"
	"database/sql"
	"encoding/csv"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
)

// VRAM: what each instance really uses (per process, from the kernel driver),
// what a config needs (vramest.go), and whether it fits on its GPUs now.

// Where per-process VRAM is read; vars so tests point them at fake trees.
var (
	KfdRoot  = "/sys/class/kfd/kfd"
	procRoot = "/proc"
	drmRoot  = "/sys/class/drm"
)

const (
	modelRunsKeep = 180 * 24 * time.Hour
)

// Vars so tests can shorten them.
var (
	// A run's real use is first read vramRecordDelay after it is ready, then
	// every vramRecordEvery until vramRecordFor, keeping the largest.
	VramRecordDelay = 3 * time.Second
	VramRecordEvery = 10 * time.Second
	VramRecordFor   = 2 * time.Minute
	vramUseTTL      = 2 * time.Second
	// The driver can take seconds to free a stopped model's VRAM.
	vramReleaseLag = 10 * time.Second
	// A start waits this long for an estimate before going ahead without.
	VramGuardWait = 20 * time.Second
)

// ---- per-process VRAM ----

// kfdGPUs maps KFD gpu_ids to the device index instances are placed by.
// busIdx maps a PCI bus to that index (hipBusIndex); without it GPU nodes
// are numbered in topology order, the order ROCr enumerates them in.
func kfdGPUs(root string, busIdx map[int]int) map[int]int {
	dir := filepath.Join(root, "topology", "nodes")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type node struct{ n, id, bus int }
	var gpus []node
	for _, e := range ents {
		n, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		id := int(ReadIntFile(filepath.Join(dir, e.Name(), "gpu_id")))
		if id <= 0 {
			continue // a CPU node
		}
		bus := -1
		if props, err := os.ReadFile(filepath.Join(dir, e.Name(), "properties")); err == nil {
			for _, line := range strings.Split(string(props), "\n") {
				if f := strings.Fields(line); len(f) == 2 && f[0] == "location_id" {
					// location_id is bus<<8 | device<<3 | function, in decimal.
					if v, err := strconv.ParseInt(f[1], 0, 64); err == nil {
						bus = int(v>>8) & 0xff
					}
				}
			}
		}
		gpus = append(gpus, node{n, id, bus})
	}
	sort.Slice(gpus, func(i, j int) bool { return gpus[i].n < gpus[j].n })
	out := map[int]int{}
	for i, g := range gpus {
		if busIdx == nil {
			out[g.id] = i
		} else if idx, ok := busIdx[g.bus]; ok {
			out[g.id] = idx
		}
	}
	return out
}

func ReadIntFile(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	return n
}

// readKFD is each process's VRAM in bytes per device index, from
// <root>/proc/<pid>/vram_<gpu_id> (what rocm-smi --showpids reads).
func readKFD(root string, gpus map[int]int) map[int]map[int]int64 {
	ents, err := os.ReadDir(filepath.Join(root, "proc"))
	if err != nil {
		return nil
	}
	out := map[int]map[int]int64{}
	for _, e := range ents {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		dir := filepath.Join(root, "proc", e.Name())
		files, _ := os.ReadDir(dir)
		for _, f := range files {
			idStr, ok := strings.CutPrefix(f.Name(), "vram_")
			if !ok {
				continue
			}
			id, err := strconv.Atoi(idStr)
			if err != nil {
				continue
			}
			idx, ok := gpus[id]
			if !ok {
				continue
			}
			if b := ReadIntFile(filepath.Join(dir, f.Name())); b > 0 {
				if out[pid] == nil {
					out[pid] = map[int]int64{}
				}
				out[pid][idx] += b
			}
		}
	}
	return out
}

// drmOrder numbers the AMD and NVIDIA cards by PCI address, the order the
// Linux Vulkan loader lists discrete GPUs in (GGML_VK_VISIBLE_DEVICES).
func drmOrder(root string) map[string]int {
	ents, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	seen := map[string]bool{}
	var addrs []string
	for _, e := range ents {
		n := e.Name()
		if !strings.HasPrefix(n, "card") || strings.Contains(n, "-") {
			continue
		}
		dev := filepath.Join(root, n, "device")
		vendor, _ := os.ReadFile(filepath.Join(dev, "vendor"))
		if v := strings.TrimSpace(string(vendor)); v != "0x1002" && v != "0x10de" {
			continue
		}
		link, err := filepath.EvalSymlinks(dev)
		if err != nil {
			continue
		}
		addr := strings.ToLower(filepath.Base(link))
		if !seen[addr] {
			seen[addr] = true
			addrs = append(addrs, addr)
		}
	}
	sort.Strings(addrs)
	out := map[string]int{}
	for i, a := range addrs {
		out[a] = i
	}
	return out
}

// fdinfoVRAM is a process's VRAM per PCI address from its DRM file
// descriptors (amdgpu and others), counting each DRM client once.
func fdinfoVRAM(root string, pid int) map[string]int64 {
	dir := filepath.Join(root, strconv.Itoa(pid), "fdinfo")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	out := map[string]int64{}
	seen := map[string]bool{}
	for _, e := range ents {
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil || len(b) > 64<<10 {
			continue
		}
		var pdev, client string
		var vram, resident int64 = -1, -1
		for _, line := range strings.Split(string(b), "\n") {
			k, val, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			val = strings.TrimSpace(val)
			switch strings.TrimSpace(k) {
			case "drm-pdev":
				pdev = strings.ToLower(val)
			case "drm-client-id":
				client = val
			case "drm-memory-vram":
				vram = parseDRMSize(val)
			case "drm-resident-vram":
				resident = parseDRMSize(val)
			}
		}
		if vram < 0 {
			vram = resident
		}
		if pdev == "" || vram <= 0 || seen[pdev+"/"+client] {
			continue
		}
		seen[pdev+"/"+client] = true
		out[pdev] += vram
	}
	return out
}

// parseDRMSize reads "123456 KiB" (also MiB, GiB, or plain bytes).
func parseDRMSize(s string) int64 {
	f := strings.Fields(s)
	if len(f) == 0 {
		return -1
	}
	n, err := strconv.ParseInt(f[0], 10, 64)
	if err != nil {
		return -1
	}
	if len(f) > 1 {
		switch f[1] {
		case "KiB":
			n <<= 10
		case "MiB":
			n <<= 20
		case "GiB":
			n <<= 30
		}
	}
	return n
}

// normBus keeps the bus:device.function of a PCI address, so nvidia-smi's
// 00000000:01:00.0 and 0000:01:00.0 compare equal.
func normBus(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	if parts := strings.Split(s, ":"); len(parts) >= 2 {
		return strings.Join(parts[len(parts)-2:], ":")
	}
	return s
}

// readNvidiaProcs is each process's VRAM in bytes per nvidia-smi index.
func readNvidiaProcs() map[int]map[int]int64 {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	gpuOut, err := gpu.RunGPUTool(ctx, "nvidia-smi", "--query-gpu=index,pci.bus_id", "--format=csv,noheader")
	if err != nil {
		return nil
	}
	busIdx := map[string]int{}
	rows, _ := csvRows(gpuOut)
	for _, r := range rows {
		if len(r) >= 2 {
			busIdx[normBus(r[1])] = gpu.Atoi(r[0])
		}
	}
	appOut, err := gpu.RunGPUTool(ctx, "nvidia-smi", "--query-compute-apps=pid,used_memory,gpu_bus_id", "--format=csv,noheader,nounits")
	if err != nil {
		return nil
	}
	rows, _ = csvRows(appOut)
	out := map[int]map[int]int64{}
	for _, r := range rows {
		if len(r) < 3 {
			continue
		}
		idx, ok := busIdx[normBus(r[2])]
		pid := gpu.Atoi(r[0])
		if !ok || pid <= 0 {
			continue
		}
		if out[pid] == nil {
			out[pid] = map[int]int64{}
		}
		out[pid][idx] += int64(gpu.Atof(r[1])) << 20
	}
	return out
}

func csvRows(b []byte) ([][]string, error) {
	r := csv.NewReader(strings.NewReader(string(b)))
	r.TrimLeadingSpace = true
	r.FieldsPerRecord = -1
	return r.ReadAll()
}

// groupVRAM is what each process group in groups uses, in MiB per device
// index. ok is false when the backend's per-process use can't be read here
// (Metal, a missing driver tree).
func groupVRAM(backend string, groups map[int]string) (map[string]map[int]int64, bool) {
	if len(groups) == 0 {
		return map[string]map[int]int64{}, perProcSupported(backend)
	}
	var perPid map[int]map[int]int64
	switch backend {
	case "rocm", "rocm_rocr":
		if _, err := os.Stat(filepath.Join(KfdRoot, "proc")); err != nil {
			return nil, false
		}
		perPid = readKFD(KfdRoot, kfdGPUs(KfdRoot, KfdBusIndex()))
	case "vulkan":
		ents, err := os.ReadDir(procRoot)
		if err != nil {
			return nil, false
		}
		order := drmOrder(drmRoot)
		perPid = map[int]map[int]int64{}
		for _, e := range ents {
			pid, err := strconv.Atoi(e.Name())
			if err != nil {
				continue
			}
			if pg, err := procgroup.PgidOf(pid); err != nil || groups[pg] == "" {
				continue
			}
			for addr, b := range fdinfoVRAM(procRoot, pid) {
				if idx, ok := order[addr]; ok {
					if perPid[pid] == nil {
						perPid[pid] = map[int]int64{}
					}
					perPid[pid][idx] += b
				}
			}
		}
	case "cuda":
		if _, err := gpu.LookGPUTool("nvidia-smi"); err != nil {
			return nil, false
		}
		perPid = readNvidiaProcs()
	default:
		return nil, false
	}
	bytesBy := map[string]map[int]int64{}
	for pid, devs := range perPid {
		pg, err := procgroup.PgidOf(pid)
		name := groups[pg]
		if err != nil || name == "" {
			continue
		}
		if bytesBy[name] == nil {
			bytesBy[name] = map[int]int64{}
		}
		for idx, b := range devs {
			bytesBy[name][idx] += b
		}
	}
	out := map[string]map[int]int64{}
	for name, devs := range bytesBy {
		out[name] = map[int]int64{}
		for idx, b := range devs {
			out[name][idx] = toMiB(b)
		}
	}
	return out, true
}

func perProcSupported(backend string) bool {
	switch backend {
	case "rocm", "rocm_rocr":
		_, err := os.Stat(filepath.Join(KfdRoot, "proc"))
		return err == nil
	case "vulkan":
		_, err := os.Stat(procRoot)
		return err == nil
	case "cuda":
		_, err := gpu.LookGPUTool("nvidia-smi")
		return err == nil
	}
	return false
}

// KfdBusIndex maps PCI bus to HIP index; a var so tests skip rocminfo.
var KfdBusIndex = gpu.HipBusIndex

// ---- the state: estimates, measured runs, the ledger ----

// ModelRun is one model_runs row.
type ModelRun struct {
	Hash      string
	Instance  string
	VRAM      map[int]int64
	Estimate  *memEstimate
	LoadMs    int64
	LoadAvgMs int64
	Loads     int
	UpdatedAt int64
}

type estJob struct {
	done chan struct{}
	est  memEstimate
}

// vramState belongs to the Manager. Lock order: an Instance's mu may be held
// while calling into vramState, never the other way round, so nothing here
// calls an Instance method while holding v.mu.
type vramState struct {
	cfg *config.Config
	mgr *Manager
	sem chan struct{} // one measurement at a time

	mu      sync.Mutex
	db      *sql.DB
	runs    map[string]*ModelRun
	jobs    map[string]*estJob
	gpus    []gpu.GPUStat
	gpusAt  time.Time
	use     map[string]map[int]int64
	useAt   time.Time
	useOK   bool
	lastUse map[string]map[int]int64 // the last non-empty reading per instance
	ended   map[string]time.Time     // when each instance's run last ended
}

func newVRAMState(cfg *config.Config, mgr *Manager) *vramState {
	return &vramState{cfg: cfg, mgr: mgr, sem: make(chan struct{}, 1), runs: map[string]*ModelRun{}, jobs: map[string]*estJob{},
		lastUse: map[string]map[int]int64{}, ended: map[string]time.Time{}}
}

func (v *vramState) backend() string {
	v.cfg.Mu.RLock()
	defer v.cfg.Mu.RUnlock()
	return v.cfg.GPUBackend
}

func (v *vramState) marginMB() int64 {
	v.cfg.Mu.RLock()
	defer v.cfg.Mu.RUnlock()
	return int64(v.cfg.VRAMMarginMB)
}

// Attach loads model_runs and keeps writing to db. Runs recorded before
// (the boot's auto-starts) are kept and written.
func (v *vramState) Attach(db *sql.DB) {
	if v == nil || db == nil {
		return
	}
	_, _ = db.Exec(`DELETE FROM model_runs WHERE updated_at < ?`, time.Now().Add(-modelRunsKeep).Unix())
	rows, err := db.Query(`SELECT conf_hash, instance, vram, estimate, load_ms, load_avg_ms, loads, updated_at FROM model_runs`)
	loaded := map[string]*ModelRun{}
	if err != nil {
		log.Printf("vram: reading model_runs: %v", err)
	} else {
		for rows.Next() {
			var r ModelRun
			var vram, est string
			if rows.Scan(&r.Hash, &r.Instance, &vram, &est, &r.LoadMs, &r.LoadAvgMs, &r.Loads, &r.UpdatedAt) != nil {
				continue
			}
			_ = json.Unmarshal([]byte(vram), &r.VRAM)
			var e memEstimate
			if json.Unmarshal([]byte(est), &e) == nil && e.Source != "" {
				r.Estimate = &e
			}
			loaded[r.Hash] = &r
		}
		rows.Close()
	}
	v.mu.Lock()
	var pending []ModelRun
	for h, r := range v.runs {
		loaded[h] = r
		pending = append(pending, *r)
	}
	v.runs, v.db = loaded, db
	v.mu.Unlock()
	for _, r := range pending {
		v.save(r)
	}
}

// Detach stops writing (the database is about to close).
func (v *vramState) Detach() {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.db = nil
	v.mu.Unlock()
}

func (v *vramState) save(r ModelRun) {
	v.mu.Lock()
	db := v.db
	v.mu.Unlock()
	if db == nil {
		return
	}
	vram, _ := json.Marshal(r.VRAM)
	if r.VRAM == nil {
		vram = []byte("{}")
	}
	est := []byte("{}")
	if r.Estimate != nil {
		est, _ = json.Marshal(r.Estimate)
	}
	if _, err := db.Exec(`INSERT INTO model_runs (conf_hash, instance, vram, estimate, load_ms, load_avg_ms, loads, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(conf_hash) DO UPDATE SET instance = excluded.instance, vram = excluded.vram, estimate = excluded.estimate,
			load_ms = excluded.load_ms, load_avg_ms = excluded.load_avg_ms, loads = excluded.loads, updated_at = excluded.updated_at`,
		r.Hash, r.Instance, string(vram), string(est), r.LoadMs, r.LoadAvgMs, r.Loads, r.UpdatedAt); err != nil {
		log.Printf("vram: writing model_runs: %v", err)
	}
}

// UpdateRun changes hash's row in memory and writes it.
func (v *vramState) UpdateRun(hash, instance string, fn func(r *ModelRun)) ModelRun {
	v.mu.Lock()
	r := v.runs[hash]
	if r == nil {
		r = &ModelRun{Hash: hash}
		v.runs[hash] = r
	}
	r.Instance = instance
	fn(r)
	r.UpdatedAt = time.Now().Unix()
	cp := *r
	v.mu.Unlock()
	v.save(cp)
	return cp
}

// Run is what is known about the config with this hash; phase 6 reads load
// times from it.
func (v *vramState) Run(hash string) (ModelRun, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if r := v.runs[hash]; r != nil {
		return *r, true
	}
	return ModelRun{}, false
}

func measuredEstimate(r *ModelRun) memEstimate {
	e := memEstimate{Need: map[int]int64{}, Source: SrcMeasured, At: r.UpdatedAt}
	for g, mb := range r.VRAM {
		e.Need[g] = mb
	}
	if r.Estimate != nil {
		e.Breakdown = r.Estimate.Breakdown
	}
	return e
}

// cachedLocked is the best known estimate for hash without running anything.
func (v *vramState) cachedLocked(hash string) (memEstimate, bool) {
	r := v.runs[hash]
	if r == nil {
		return memEstimate{}, false
	}
	if len(r.VRAM) > 0 {
		return measuredEstimate(r), true
	}
	if e := r.Estimate; e != nil && (e.Source != srcRough || time.Since(time.Unix(e.At, 0)) < roughRetry) {
		return *e, true
	}
	return memEstimate{}, false
}

// Peek is what is known about conf's needs without waiting. With start it
// begins an estimate in the background when there is none yet; pending says
// one is running.
func (v *vramState) Peek(conf config.InstanceConf, start bool) (est memEstimate, pending bool) {
	if v == nil {
		return memEstimate{}, false
	}
	id := Identify(conf, v.cfg)
	return v.PeekID(conf, id, start)
}

func (v *vramState) PeekID(conf config.InstanceConf, id launchIdent, start bool) (memEstimate, bool) {
	service := presetRole(conf.Role)
	if id.Ok {
		v.mu.Lock()
		e, ok := v.cachedLocked(id.Hash)
		job := v.jobs[id.Hash]
		v.mu.Unlock()
		if ok && (!service || e.Source == SrcMeasured) {
			return e, false
		}
		if job != nil {
			return memEstimate{}, true
		}
	}
	if service {
		if e, ok := presetEstimate(conf, v.cfg); ok {
			return e, false
		}
		return memEstimate{Note: "no VRAM figure for this preset"}, false
	}
	if !id.Ok {
		return memEstimate{Note: id.note}, false
	}
	if start {
		v.startJob(conf, id)
		return memEstimate{}, true
	}
	return memEstimate{}, false
}

// Estimate is conf's needs, waiting for an estimate until ctx ends. fresh
// forgets what is stored for this config first (POST .../measure). done is
// false when ctx ended before the estimate did; it goes on in the
// background and is kept.
func (v *vramState) Estimate(ctx context.Context, conf config.InstanceConf, fresh bool) (est memEstimate, done bool) {
	if v == nil {
		return memEstimate{}, true
	}
	id := Identify(conf, v.cfg)
	if fresh && id.Ok {
		v.mu.Lock()
		if r := v.runs[id.Hash]; r != nil {
			r.VRAM, r.Estimate = nil, nil
		}
		v.mu.Unlock()
	}
	if e, pending := v.PeekID(conf, id, false); e.Source != "" || (!pending && !id.Ok) || presetRole(conf.Role) {
		return e, true
	}
	job := v.startJob(conf, id)
	select {
	case <-job.done:
		return job.est, true
	case <-ctx.Done():
		return memEstimate{}, false
	}
}

func (v *vramState) startJob(conf config.InstanceConf, id launchIdent) *estJob {
	v.mu.Lock()
	if j := v.jobs[id.Hash]; j != nil {
		v.mu.Unlock()
		return j
	}
	j := &estJob{done: make(chan struct{})}
	v.jobs[id.Hash] = j
	v.mu.Unlock()
	go func() {
		v.sem <- struct{}{}
		est := v.runEstimate(context.Background(), conf, id)
		<-v.sem
		if est.Source == srcRough {
			log.Printf("[%s] vram: rough guess only (%s)", conf.Name, est.Note)
		}
		v.UpdateRun(id.Hash, conf.Name, func(r *ModelRun) { r.Estimate = &est })
		v.mu.Lock()
		delete(v.jobs, id.Hash)
		v.mu.Unlock()
		j.est = est
		close(j.done)
	}()
	return j
}

// ---- real use ----

// NoteGPUs keeps the latest GPU stats for the ledger.
func (v *vramState) NoteGPUs(gpus []gpu.GPUStat) {
	if v == nil || gpus == nil {
		return
	}
	v.mu.Lock()
	v.gpus, v.gpusAt = append([]gpu.GPUStat(nil), gpus...), time.Now()
	v.mu.Unlock()
}

// Use is what each instance uses now, MiB per GPU index, read at most every
// vramUseTTL unless force. ok is false when it can't be read here.
func (v *vramState) Use(force bool) (map[string]map[int]int64, bool) {
	if v == nil {
		return nil, false
	}
	v.mu.Lock()
	if !force && !v.useAt.IsZero() && time.Since(v.useAt) < vramUseTTL {
		use, ok := v.use, v.useOK
		v.mu.Unlock()
		return use, ok
	}
	v.mu.Unlock()
	groups := map[int]string{}
	for _, inst := range v.mgr.Instances() {
		if pg := inst.pgid(); pg > 0 {
			groups[pg] = inst.Conf.Name
		}
	}
	use, ok := groupVRAM(v.backend(), groups)
	if use == nil {
		use = map[string]map[int]int64{}
	}
	v.mu.Lock()
	v.use, v.useAt, v.useOK = use, time.Now(), ok
	for name, u := range use {
		if len(u) > 0 {
			v.lastUse[name] = u
		}
	}
	v.mu.Unlock()
	return use, ok
}

// runEnded notes that an instance's process is gone; its VRAM may take a few
// seconds to show as free.
func (v *vramState) runEnded(name string) {
	if v == nil {
		return
	}
	v.mu.Lock()
	v.ended[name] = time.Now()
	v.mu.Unlock()
}

// recordReady records a run that just became ready: its load time now, its
// real VRAM over the next vramRecordFor.
func (v *vramState) recordReady(inst *Instance, p *proc, readyAt time.Time) {
	if v == nil || p == nil {
		return
	}
	conf := inst.Conf
	var id launchIdent
	if presetRole(conf.Role) {
		id = serviceIdent(conf, v.cfg)
	} else {
		id = identifySpec(conf, p.spec)
	}
	if !id.Ok {
		return
	}
	loadMs := readyAt.Sub(p.startedAt).Milliseconds()
	// A model downloaded during this start says nothing about load time.
	downloaded := false
	if id.model != "" {
		if fi, err := os.Stat(id.model); err == nil && fi.Mode().IsRegular() && fi.ModTime().After(p.startedAt) {
			downloaded = true
		}
	}
	if !downloaded {
		v.UpdateRun(id.Hash, conf.Name, func(r *ModelRun) {
			r.LoadMs = loadMs
			if r.Loads == 0 || r.LoadAvgMs == 0 {
				r.LoadAvgMs = loadMs
			} else {
				r.LoadAvgMs = (r.LoadAvgMs*3 + loadMs) / 4
			}
			r.Loads++
		})
	}
	delay, every, until := VramRecordDelay, VramRecordEvery, VramRecordFor
	go func() {
		t := time.NewTimer(delay)
		defer t.Stop()
		peak := map[int]int64{}
		for {
			select {
			case <-p.done:
				return
			case <-t.C:
			}
			use, ok := v.Use(true)
			if !ok {
				return
			}
			grew := false
			for g, mb := range use[conf.Name] {
				if mb > peak[g] {
					peak[g], grew = mb, true
				}
			}
			if grew {
				cp := map[int]int64{}
				for g, mb := range peak {
					cp[g] = mb
				}
				v.UpdateRun(id.Hash, conf.Name, func(r *ModelRun) { r.VRAM = cp })
			}
			if time.Since(readyAt) >= until {
				return
			}
			t.Reset(every)
		}
	}()
}

// ---- the ledger ----

type GpuShare struct {
	Instance string `json:"instance"`
	MB       int64  `json:"mb"`
	// ReservedMB is what a starting instance is still expected to take.
	ReservedMB int64 `json:"reserved_mb,omitempty"`
}

// GpuLedger is one GPU's VRAM: in use by our instances, by other processes,
// reserved for instances still loading, free, and the margin kept free.
type GpuLedger struct {
	Index      int        `json:"index"`
	TotalMB    int64      `json:"total_mb"`
	UsedMB     int64      `json:"used_mb"`
	FreeMB     int64      `json:"free_mb"`
	OtherMB    int64      `json:"other_mb"`
	ReservedMB int64      `json:"reserved_mb"`
	MarginMB   int64      `json:"margin_mb"`
	Ours       []GpuShare `json:"ours"`
	// PerProcess is false when which model uses what can't be read here:
	// Ours is then empty and Other is everything in use.
	PerProcess bool `json:"per_process"`
	// releasing is VRAM of instances that just ended, maybe not freed yet.
	releasing int64
}

// avail is what a new start may use: free, less what loading instances will
// still take, plus what just-stopped ones still hold.
func (g GpuLedger) avail() int64 { return g.FreeMB - g.ReservedMB + g.releasing }

type VramSnapshot struct {
	Gpus   map[int]*GpuLedger
	Order  []int
	Margin int64
	// PerProc is false when per-process use couldn't be read (then Ours is
	// empty and Other holds everything).
	PerProc bool
	use     map[string]map[int]int64
	ids     map[string]launchIdent
	need    map[string]memEstimate
	pending map[string]bool
	states  map[string]InstanceState
}

// gpuStatsKeep is how old the last GPU stats may be and still count;
// a snapshot reads them again once they are older than gpuStatsFresh.
const (
	gpuStatsKeep  = 2 * time.Minute
	gpuStatsFresh = 5 * time.Second
)

// Snapshot puts the GPU stats and the instances' use together. With fresh
// it reads the GPUs now (rocm-smi, cached 1.5 s); otherwise it uses the
// last stats seen unless they are older than gpuStatsFresh.
func (v *vramState) Snapshot(fresh bool) *VramSnapshot { return v.snapshot(fresh, false) }

// SnapshotNow reads the GPUs and each instance's use now, past their caches:
// the load scheduler plans on it and watches unloaded VRAM come free.
func (v *vramState) SnapshotNow() *VramSnapshot { return v.snapshot(true, true) }

func (v *vramState) snapshot(fresh, now bool) *VramSnapshot {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	stale := time.Since(v.gpusAt) > gpuStatsFresh
	v.mu.Unlock()
	switch {
	case now && v.backend() != "metal":
		if gs, _ := gpu.ReadGPUsNow(v.backend()); gs != nil {
			v.NoteGPUs(gs)
		}
	case fresh || stale:
		if gs, _ := gpu.ReadGPUs(v.backend()); gs != nil {
			v.NoteGPUs(gs)
		}
	}
	use, ok := v.Use(now)
	insts := v.mgr.Instances()
	s := &VramSnapshot{Gpus: map[int]*GpuLedger{}, Margin: v.marginMB(), PerProc: ok, use: use, ids: map[string]launchIdent{},
		need: map[string]memEstimate{}, pending: map[string]bool{}, states: map[string]InstanceState{}}
	for _, inst := range insts {
		name := inst.Conf.Name
		s.states[name] = inst.State()
		s.ids[name] = Identify(inst.Conf, v.cfg)
		s.need[name], s.pending[name] = v.PeekID(inst.Conf, s.ids[name], false)
	}
	v.mu.Lock()
	gpus := v.gpus
	if time.Since(v.gpusAt) > gpuStatsKeep {
		gpus = nil
	}
	ended := map[string]time.Time{}
	lastUse := map[string]map[int]int64{}
	for k, t := range v.ended {
		ended[k] = t
		lastUse[k] = v.lastUse[k]
	}
	v.mu.Unlock()
	if v.backend() == "metal" {
		gpus = nil // unified memory: a GPU's "free" says little
	}
	for _, g := range gpus {
		l := &GpuLedger{Index: g.Index, TotalMB: g.MemTotalMB, UsedMB: g.MemUsedMB, MarginMB: s.Margin, Ours: []GpuShare{}, PerProcess: ok}
		l.FreeMB = max(0, g.MemTotalMB-g.MemUsedMB)
		s.Gpus[g.Index] = l
		s.Order = append(s.Order, g.Index)
	}
	for _, inst := range insts {
		name := inst.Conf.Name
		st := s.states[name]
		for _, gi := range inst.Conf.GPUIDs {
			l := s.Gpus[gi]
			if l == nil {
				continue
			}
			mb := use[name][gi]
			var reserved int64
			if st == StateStarting || st == StateRestarting {
				if n := s.need[name].Need[gi]; n > mb {
					reserved = n - mb
				}
			}
			if mb > 0 || reserved > 0 {
				l.Ours = append(l.Ours, GpuShare{Instance: name, MB: mb, ReservedMB: reserved})
			}
			l.ReservedMB += reserved
		}
	}
	for _, l := range s.Gpus {
		var ours int64
		for _, sh := range l.Ours {
			ours += sh.MB
		}
		l.OtherMB = max(0, l.UsedMB-ours)
		var rel int64
		for name, t := range ended {
			if time.Since(t) < vramReleaseLag && !HoldsVRAM(s.states[name]) {
				rel += lastUse[name][l.Index]
			}
		}
		// What a stopped model still holds shows as other processes' use.
		l.releasing = min(rel, l.OtherMB)
	}
	return s
}

// HoldsVRAM reports whether an instance in this state holds or is taking VRAM.
func HoldsVRAM(st InstanceState) bool {
	return st == StateRunning || st == StateStarting || st == StateUnhealthy || st == StateRestarting
}

// Ledger is the snapshot's GPUs in index order.
func (s *VramSnapshot) Ledger() []GpuLedger {
	if s == nil {
		return []GpuLedger{}
	}
	out := make([]GpuLedger, 0, len(s.Order))
	for _, i := range s.Order {
		out = append(out, *s.Gpus[i])
	}
	return out
}

// Available is what a start may use per GPU, counting the victims' VRAM
// (and what they still have reserved) as free: phase 5 asks this before
// stopping them.
func (s *VramSnapshot) Available(victims ...string) map[int]int64 {
	return s.available(true, victims...)
}

// available is Available; without released, the VRAM of runs that just
// ended counts only once the GPU shows it free.
func (s *VramSnapshot) available(released bool, victims ...string) map[int]int64 {
	out := map[int]int64{}
	if s == nil {
		return out
	}
	gone := map[string]bool{}
	for _, name := range victims {
		gone[name] = true
	}
	for i, l := range s.Gpus {
		a := l.avail()
		if !released {
			a -= l.releasing
		}
		for _, sh := range l.Ours {
			if gone[sh.Instance] {
				a += sh.MB + sh.ReservedMB
			}
		}
		out[i] = a
	}
	return out
}

// fitCheck reports whether need fits into avail with margin left on every
// GPU, and by how much each falls short. nil when it can't be told (nothing
// needed is known, or a GPU has no stats).
func fitCheck(need, avail map[int]int64, margin int64) (*bool, map[int]int64) {
	if len(need) == 0 {
		return nil, nil
	}
	ok := true
	short := map[int]int64{}
	for g, n := range need {
		a, known := avail[g]
		if !known {
			return nil, nil
		}
		if s := n + margin - a; s > 0 {
			short[g] = s
			ok = false
		}
	}
	if ok {
		short = nil
	}
	return &ok, short
}

// Fits checks need against the snapshot with the margin, the victims' VRAM
// counted as free.
func (s *VramSnapshot) Fits(need map[int]int64, victims ...string) (*bool, map[int]int64) {
	if s == nil {
		return nil, nil
	}
	return fitCheck(need, s.Available(victims...), s.Margin)
}

// FitsReleased is Fits with the VRAM of just-stopped runs counted only once
// the GPU shows it free: the scheduler waits for it before a start.
func (s *VramSnapshot) FitsReleased(need map[int]int64, victims ...string) (*bool, map[int]int64) {
	if s == nil {
		return nil, nil
	}
	return fitCheck(need, s.available(false, victims...), s.Margin)
}

// FitReport answers a start that won't fit (409) and the editor's check.
type FitReport struct {
	Instance string           `json:"instance,omitempty"`
	Need     map[int]int64    `json:"need,omitempty"`
	Free     map[int]int64    `json:"free,omitempty"`
	Short    map[int]int64    `json:"short,omitempty"`
	Fits     *bool            `json:"fits"`
	Source   string           `json:"source,omitempty"`
	Note     string           `json:"note,omitempty"`
	Pending  bool             `json:"pending,omitempty"`
	MarginMB int64            `json:"margin_mb"`
	Parts    map[int]MemParts `json:"breakdown,omitempty"`
}

// CheckFit estimates conf (waiting up to wait) and checks it against the
// GPUs now; reserve is VRAM already promised to starts not yet counted (a
// bulk start), victims are instances whose VRAM counts as free.
func (v *vramState) CheckFit(ctx context.Context, conf config.InstanceConf, wait time.Duration, reserve map[int]int64, victims ...string) FitReport {
	rep := FitReport{Instance: conf.Name, MarginMB: v.marginMB()}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	est, done := v.Estimate(ctx, conf, false)
	rep.Source, rep.Note, rep.Pending, rep.Parts = est.Source, est.Note, !done, est.Breakdown
	if !est.Known() {
		return rep
	}
	rep.Need = est.Need
	snap := v.Snapshot(true)
	avail := snap.Available(append([]string{conf.Name}, victims...)...)
	rep.Free = map[int]int64{}
	for g := range est.Need {
		if a, ok := avail[g]; ok {
			a -= reserve[g]
			avail[g] = a
			rep.Free[g] = max(0, a)
		}
	}
	rep.Fits, rep.Short = fitCheck(est.Need, avail, rep.MarginMB)
	return rep
}

// fitSentence is "qwen needs 18.9 GB on GPU 2; 16.6 GB are free".
func (r FitReport) Sentence() string {
	gpus := make([]int, 0, len(r.Need))
	for g := range r.Need {
		gpus = append(gpus, g)
	}
	sort.Ints(gpus)
	var parts []string
	for _, g := range gpus {
		parts = append(parts, fmt.Sprintf("%s on GPU %d (%s free)", gbText(r.Need[g]), g, gbText(r.Free[g])))
	}
	return fmt.Sprintf("%s needs %s, with %s kept free", r.Instance, strings.Join(parts, ", "), gbText(r.MarginMB))
}

func gbText(mb int64) string {
	return strconv.FormatFloat(math.Round(float64(mb)/1024*10)/10, 'f', 1, 64) + " GB"
}

// BootWarn logs the auto-start instances that may not fit, from what is
// already known (no estimate is waited for at boot). reserve accumulates
// what the earlier ones will take.
func (v *vramState) BootWarn(inst *Instance, reserve map[int]int64) {
	if v == nil {
		return
	}
	snap := v.Snapshot(true) // also gives the starts their free VRAM for an out-of-memory message
	est, _ := v.Peek(inst.Conf, false)
	if !est.Known() {
		return
	}
	avail := snap.Available()
	for g, n := range est.Need {
		if a, ok := avail[g]; ok {
			avail[g] = a - reserve[g]
		}
		reserve[g] += n
	}
	if fits, short := fitCheck(est.Need, avail, snap.Margin); fits != nil && !*fits {
		var gs []string
		for g, s := range short {
			gs = append(gs, fmt.Sprintf("GPU %d short by %s", g, gbText(s)))
		}
		sort.Strings(gs)
		log.Printf("[%s] warning: may not fit in VRAM (needs ~%s, %s); starting anyway", inst.Conf.Name, gbText(est.TotalMB()), strings.Join(gs, ", "))
	}
}

// ---- out of memory ----

var (
	oomTexts  = []string{"out of memory", "hiperroroutofmemory", "cudamalloc failed", "erroroutofdevicememory", "outofdevicememory"}
	allocRe   = regexp.MustCompile(`(?i)(unable|failed) to allocate .*buffer`)
	devLineRe = regexp.MustCompile(`(?i)(?:ROCm|CUDA|Vulkan|MTL)(\d+)|on device (\d+)`)
)

const fitFailText = "failed to fit params"

// memLogLine classifies a log line of a starting instance: "oom" for an
// allocation failure, "fit" for --fit's warning that the explicit -ngl/-c
// don't fit (llama-server loads anyway), "" otherwise.
func memLogLine(line string) string {
	l := strings.ToLower(line)
	if strings.Contains(l, fitFailText) {
		return "fit"
	}
	for _, t := range oomTexts {
		if strings.Contains(l, t) {
			return "oom"
		}
	}
	if allocRe.MatchString(line) {
		return "oom"
	}
	return ""
}

// oomGPU is the GPU an allocation failure names (ROCm1 → the instance's
// second GPU), -1 when it doesn't say.
func oomGPU(line string, gpus []int) int {
	m := devLineRe.FindStringSubmatch(line)
	if m == nil {
		return -1
	}
	n := m[1]
	if n == "" {
		n = m[2]
	}
	i, _ := strconv.Atoi(n)
	if i < 0 || i >= len(gpus) {
		return -1
	}
	return gpus[i]
}

// oomMessage is the crash reason for a start that ran out of VRAM:
// "out of VRAM on GPU 2: needs ~18.9 GB, 16.6 GB were free".
func (v *vramState) oomMessage(conf config.InstanceConf, line string, freeAtStart map[int]int64) string {
	var est memEstimate
	if v != nil {
		est, _ = v.Peek(conf, false)
	}
	gpu := oomGPU(line, conf.GPUIDs)
	if gpu < 0 {
		// The GPU furthest from fitting, else the first.
		best := int64(math.MinInt64)
		for _, g := range conf.GPUIDs {
			free, ok := freeAtStart[g]
			if n := est.Need[g]; ok && n > 0 && n-free > best {
				best, gpu = n-free, g
			}
		}
		if gpu < 0 && len(conf.GPUIDs) > 0 {
			gpu = conf.GPUIDs[0]
		}
	}
	msg := fmt.Sprintf("out of VRAM on GPU %d", gpu)
	need, free := est.Need[gpu], int64(-1)
	if f, ok := freeAtStart[gpu]; ok {
		free = f
	}
	switch {
	case need > 0 && free >= 0:
		msg += fmt.Sprintf(": needs ~%s, %s were free", gbText(need), gbText(free))
	case need > 0:
		msg += fmt.Sprintf(": needs ~%s", gbText(need))
	case free >= 0:
		msg += fmt.Sprintf(": %s were free", gbText(free))
	}
	return msg
}

// freeSnapshot is each GPU's free VRAM by the last stats seen, kept with a
// start for its out-of-memory message. It only reads memory.
func (v *vramState) freeSnapshot() map[int]int64 {
	if v == nil {
		return nil
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.gpus) == 0 || time.Since(v.gpusAt) > gpuStatsKeep {
		return nil
	}
	out := map[int]int64{}
	for _, g := range v.gpus {
		out[g.Index] = max(0, g.MemTotalMB-g.MemUsedMB)
	}
	return out
}

// ---- API ----

// instVRAM is InstanceStatus.vram.
type instVRAM struct {
	// Used is what it uses now (running), MiB per GPU.
	Used map[int]int64 `json:"used,omitempty"`
	// Need, Breakdown, Source and Note are the estimate.
	Need      map[int]int64    `json:"need,omitempty"`
	Breakdown map[int]MemParts `json:"breakdown,omitempty"`
	Source    string           `json:"source,omitempty"`
	Note      string           `json:"note,omitempty"`
	Pending   bool             `json:"pending,omitempty"`
	// Fits, Free and Short: whether a stopped one fits now.
	Fits     *bool         `json:"fits,omitempty"`
	Free     map[int]int64 `json:"free,omitempty"`
	Short    map[int]int64 `json:"short,omitempty"`
	MarginMB int64         `json:"margin_mb"`
	// Warning is llama-server's "failed to fit params" from this run.
	Warning string `json:"warning,omitempty"`
	LoadMs  int64  `json:"load_ms,omitempty"`
}

// StatusFor fills InstanceStatus.vram from a snapshot; stopped instances
// get an estimate started in the background when there is none.
func (v *vramState) StatusFor(snap *VramSnapshot, inst *Instance, st InstanceStatus) *instVRAM {
	if v == nil || snap == nil {
		return nil
	}
	out := &instVRAM{MarginMB: snap.Margin, Warning: inst.memWarning()}
	if u := snap.use[st.Name]; len(u) > 0 {
		out.Used = u
	}
	stopped := st.State == StateStopped || st.State == StateCrashed
	est, pending := snap.need[st.Name], snap.pending[st.Name]
	id, haveID := snap.ids[st.Name]
	if !haveID {
		id = Identify(inst.Conf, v.cfg)
	}
	if stopped && !est.Known() && !pending {
		est, pending = v.PeekID(inst.Conf, id, true)
	}
	out.Need, out.Breakdown, out.Source, out.Note, out.Pending = est.Need, est.Breakdown, est.Source, est.Note, pending
	if est.Known() && stopped {
		avail := snap.Available(st.Name)
		out.Free = map[int]int64{}
		for g := range est.Need {
			if a, ok := avail[g]; ok {
				out.Free[g] = max(0, a)
			}
		}
		out.Fits, out.Short = fitCheck(est.Need, avail, snap.Margin)
	}
	if id.Ok {
		if r, ok := v.Run(id.Hash); ok {
			out.LoadMs = r.LoadMs
		}
	}
	return out
}

// GpuView is a GPU in /api/gpus: its stats and its VRAM ledger.
type GpuView struct {
	gpu.GPUStat
	VRAM *GpuLedger `json:"vram,omitempty"`
}
