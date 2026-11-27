package supervisor

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func writeKFDProc(t *testing.T, root string, pid int, vram map[int]int64) {
	t.Helper()
	dir := filepath.Join(root, "proc", strconv.Itoa(pid))
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(dir, "pasid"), []byte("32770\n"), 0o644)
	for id, b := range vram {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("vram_%d", id)), []byte(strconv.FormatInt(b, 10)+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// fiveMI50 is a real five-GPU AMD server: a CPU node, then five cards whose topology order
// differs from the HIP order rocminfo reports.
var fiveMI50 = []kfdNode{{0, 0}, {53498, 0x23}, {41212, 0x03}, {2266, 0x43}, {7714, 0x63}, {60061, 0x83}}

func TestKFDTopologyMapsGPUIDsToHIPIndex(t *testing.T) {
	root := t.TempDir()
	if err := writeKFDTopology(root, fiveMI50); err != nil {
		t.Fatal(err)
	}
	hip := map[int]int{0x03: 0, 0x23: 1, 0x43: 2, 0x63: 3, 0x83: 4}
	got := kfdGPUs(root, hip)
	want := map[int]int{41212: 0, 53498: 1, 2266: 2, 7714: 3, 60061: 4}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("with rocminfo's bus order: %v, want %v", got, want)
	}
	// Without rocminfo: topology order.
	if got, want := kfdGPUs(root, nil), map[int]int{53498: 0, 41212: 1, 2266: 2, 7714: 3, 60061: 4}; !reflect.DeepEqual(got, want) {
		t.Errorf("in node order: %v, want %v", got, want)
	}
	// A card rocminfo doesn't list (hidden, unsupported) isn't addressable.
	if got := kfdGPUs(root, map[int]int{0x03: 0}); !reflect.DeepEqual(got, map[int]int{41212: 0}) {
		t.Errorf("partial map: %v", got)
	}
	if kfdGPUs(filepath.Join(root, "missing"), nil) != nil {
		t.Error("a missing tree should give nothing")
	}
}

func TestReadKFDPerProcess(t *testing.T) {
	root := t.TempDir()
	if err := writeKFDTopology(root, fiveMI50); err != nil {
		t.Fatal(err)
	}
	writeKFDProc(t, root, 100, map[int]int64{41212: 18 << 30, 53498: 0})
	writeKFDProc(t, root, 101, map[int]int64{2266: 5 << 30, 999: 1 << 30}) // 999: no such GPU
	_ = os.MkdirAll(filepath.Join(root, "proc", "self"), 0o755)
	got := readKFD(root, kfdGPUs(root, nil))
	want := map[int]map[int]int64{100: {1: 18 << 30}, 101: {2: 5 << 30}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("readKFD = %v, want %v", got, want)
	}
}

func TestGroupVRAMSumsAProcessGroup(t *testing.T) {
	root := t.TempDir()
	if err := writeKFDTopology(root, fiveMI50); err != nil {
		t.Fatal(err)
	}
	// A wrapper script (pid 500) runs llama-server (501); 600 is someone else's.
	writeKFDProc(t, root, 501, map[int]int64{53498: 10<<30 + 1, 41212: 2 << 30})
	writeKFDProc(t, root, 502, map[int]int64{53498: 1 << 20})
	writeKFDProc(t, root, 600, map[int]int64{53498: 4 << 30})
	stubKFD(t, root, map[int]int{501: 500, 502: 500, 600: 600})
	got, ok := groupVRAM("rocm", map[int]string{500: "qwen"})
	if !ok {
		t.Fatal("KFD should be readable")
	}
	want := map[string]map[int]int64{"qwen": {0: 10240 + 2, 1: 2048}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("groupVRAM = %v, want %v", got, want)
	}
	if _, ok := groupVRAM("rocm_rocr", nil); !ok {
		t.Error("rocm_rocr reads KFD too")
	}
	KfdRoot = filepath.Join(root, "nope")
	if _, ok := groupVRAM("rocm", map[int]string{500: "qwen"}); ok {
		t.Error("no KFD tree: not readable")
	}
	if _, ok := groupVRAM("metal", map[int]string{500: "qwen"}); ok {
		t.Error("Metal has no per-process VRAM")
	}
}

func TestFdinfoVRAMForVulkan(t *testing.T) {
	proc, drm := t.TempDir(), t.TempDir()
	fd := filepath.Join(proc, "700", "fdinfo")
	_ = os.MkdirAll(fd, 0o755)
	write := func(name, s string) { _ = os.WriteFile(filepath.Join(fd, name), []byte(s), 0o644) }
	write("3", "pos:\t0\ndrm-driver:\tamdgpu\ndrm-pdev:\t0000:0B:00.0\ndrm-client-id:\t12\ndrm-memory-vram:\t1048576 KiB\n")
	write("4", "drm-pdev:\t0000:0b:00.0\ndrm-client-id:\t12\ndrm-memory-vram:\t1048576 KiB\n") // the same client again
	write("5", "drm-pdev:\t0000:11:00.0\ndrm-client-id:\t13\ndrm-resident-vram:\t512 MiB\n")
	write("6", "pos:\t0\nflags:\t02\n")
	got := fdinfoVRAM(proc, 700)
	want := map[string]int64{"0000:0b:00.0": 1 << 30, "0000:11:00.0": 512 << 20}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("fdinfoVRAM = %v, want %v", got, want)
	}
	// /sys/class/drm: two AMD cards, an ASPEED BMC (not a Vulkan GPU), a connector.
	pci := t.TempDir()
	card := func(name, addr, vendor string) {
		dev := filepath.Join(pci, addr)
		_ = os.MkdirAll(dev, 0o755)
		_ = os.WriteFile(filepath.Join(dev, "vendor"), []byte(vendor+"\n"), 0o644)
		_ = os.MkdirAll(filepath.Join(drm, name), 0o755)
		if err := os.Symlink(dev, filepath.Join(drm, name, "device")); err != nil {
			t.Fatal(err)
		}
	}
	card("card0", "0000:02:00.0", "0x1a03")
	card("card1", "0000:11:00.0", "0x1002")
	card("card2", "0000:0b:00.0", "0x1002")
	_ = os.MkdirAll(filepath.Join(drm, "card1-DP-1"), 0o755)
	if got, want := drmOrder(drm), map[string]int{"0000:0b:00.0": 0, "0000:11:00.0": 1}; !reflect.DeepEqual(got, want) {
		t.Errorf("drmOrder = %v, want %v", got, want)
	}

	oldProc, oldDRM, oldPgid := procRoot, drmRoot, procgroup.PgidOf
	procRoot, drmRoot = proc, drm
	procgroup.PgidOf = func(pid int) (int, error) { return pid, nil }
	t.Cleanup(func() { procRoot, drmRoot, procgroup.PgidOf = oldProc, oldDRM, oldPgid })
	use, ok := groupVRAM("vulkan", map[int]string{700: "v"})
	if !ok || !reflect.DeepEqual(use, map[string]map[int]int64{"v": {0: 1024, 1: 512}}) {
		t.Errorf("vulkan groupVRAM = %v %v", use, ok)
	}
}

func TestNvidiaProcs(t *testing.T) {
	stubGPUTools(t, map[string]bool{"nvidia-smi": true}, func(name string, args ...string) ([]byte, error) {
		if strings.Contains(strings.Join(args, " "), "query-gpu") {
			return []byte("0, 00000000:01:00.0\n1, 00000000:41:00.0\n"), nil
		}
		return []byte("4242, 18944, 00000000:41:00.0\n4243, 1024, 00000000:01:00.0\n"), nil
	})
	got := readNvidiaProcs()
	want := map[int]map[int]int64{4242: {1: 18944 << 20}, 4243: {0: 1024 << 20}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("readNvidiaProcs = %v, want %v", got, want)
	}
}

func TestFitCheck(t *testing.T) {
	ok, short := fitCheck(map[int]int64{2: 18944}, map[int]int64{2: 21504}, 1024)
	if ok == nil || !*ok || short != nil {
		t.Errorf("18.5 GB + 1 GB margin in 21 GB free: %v %v", ok, short)
	}
	ok, short = fitCheck(map[int]int64{2: 18944, 3: 4096}, map[int]int64{2: 16998, 3: 30000}, 1024)
	if ok == nil || *ok || !reflect.DeepEqual(short, map[int]int64{2: 2970}) {
		t.Errorf("short on GPU 2: %v %v", ok, short)
	}
	if ok, _ := fitCheck(map[int]int64{5: 100}, map[int]int64{2: 30000}, 0); ok != nil {
		t.Error("a GPU without stats: can't tell")
	}
	if ok, _ := fitCheck(nil, map[int]int64{2: 30000}, 0); ok != nil {
		t.Error("nothing known about the need: can't tell")
	}
	if ok, _ := fitCheck(map[int]int64{0: 1000}, map[int]int64{0: 1000}, 0); ok == nil || !*ok {
		t.Error("an exact fit with no margin fits")
	}
}

// newVRAMRig is a manager on gpu_backend rocm with rocm-smi faked (two
// 32 GB cards) and a fake KFD tree.
func newVRAMRig(t *testing.T, used ...int64) (*Manager, string) {
	t.Helper()
	root := t.TempDir()
	if err := writeKFDTopology(root, []kfdNode{{0, 0}, {1001, 0x03}, {1002, 0x23}}); err != nil {
		t.Fatal(err)
	}
	stubKFD(t, root, nil)
	smi := `{"card0": {"Card Series": "MI50", "PCI Bus": "0000:03:00.0", "VRAM Total Memory (B)": "34342961152", "VRAM Total Used Memory (B)": "%d"},
	         "card1": {"Card Series": "MI50", "PCI Bus": "0000:23:00.0", "VRAM Total Memory (B)": "34342961152", "VRAM Total Used Memory (B)": "%d"}}`
	u := append(used, 0, 0)
	stubGPUTools(t, map[string]bool{"rocm-smi": true}, func(name string, _ ...string) ([]byte, error) {
		return []byte(fmt.Sprintf(smi, u[0]<<20, u[1]<<20)), nil
	})
	resetHIPCache(t)
	gpu.RunRocminfo = func(context.Context) ([]byte, error) { return nil, errors.New("no rocminfo") }
	r := newFakeRig(t, "healthy")
	r.cfg.GPUBackend = "rocm"
	r.cfg.VRAMMarginMB = 1024
	m := NewManager(r.cfg)
	t.Cleanup(m.Shutdown)
	return m, root
}

func TestSnapshotLedger(t *testing.T) {
	m, _ := newVRAMRig(t, 20000, 1000)
	v := m.Vram
	for _, ic := range []config.InstanceConf{{Name: "big", Model: "/dev/null", Port: 1, GPUIDs: []int{0}}, {Name: "loading", Model: "/dev/null", Port: 2, GPUIDs: []int{0}}} {
		if err := m.AddInstance(ic); err != nil {
			t.Fatal(err)
		}
	}
	setState(m.Get("big"), StateRunning)
	setState(m.Get("loading"), StateStarting)
	// big uses 16 GB on GPU 0; loading has taken 1 GB of the 6 GB it needs.
	v.mu.Lock()
	v.use, v.useAt, v.useOK = map[string]map[int]int64{"big": {0: 16384}, "loading": {0: 1024}}, time.Now(), true
	v.mu.Unlock()
	id := Identify(m.Get("loading").Conf, v.cfg)
	if !id.Ok {
		t.Fatalf("identify: %s", id.note)
	}
	v.UpdateRun(id.Hash, "loading", func(r *ModelRun) { r.Estimate = &memEstimate{Need: map[int]int64{0: 6144}, Source: SrcEstimate} })
	// A model stopped a moment ago still holds 2 GB, shown as other use.
	v.mu.Lock()
	v.ended["gone"], v.lastUse["gone"] = time.Now(), map[int]int64{0: 2048}
	v.mu.Unlock()

	snap := v.Snapshot(true)
	led := snap.Ledger()
	if len(led) != 2 {
		t.Fatalf("ledger: %+v", led)
	}
	g := led[0]
	if g.TotalMB != 32752 || g.UsedMB != 20000 || g.FreeMB != 12752 || g.OtherMB != 20000-16384-1024 || g.ReservedMB != 5120 || g.MarginMB != 1024 {
		t.Errorf("GPU 0: %+v", g)
	}
	if len(g.Ours) != 2 || g.Ours[1] != (GpuShare{Instance: "loading", MB: 1024, ReservedMB: 5120}) {
		t.Errorf("shares: %+v", g.Ours)
	}
	// Available: free 12752, less 5120 still to load, plus the 2048 releasing.
	if a := snap.Available(); a[0] != 12752-5120+2048 || a[1] != 32752-1000 {
		t.Errorf("available: %v", a)
	}
	// Stopping big would free its 16 GB, once however often it is named.
	if a := snap.Available("big", "big"); a[0] != 12752-5120+2048+16384 {
		t.Errorf("available without big: %v", a)
	}
	ok, short := snap.Fits(map[int]int64{0: 12000})
	if ok == nil || *ok || short[0] != 12000+1024-(12752-5120+2048) {
		t.Errorf("12000 MB on GPU 0 shouldn't fit: %v %v", ok, short)
	}
	if ok, _ := snap.Fits(map[int]int64{0: 12000}, "big"); ok == nil || !*ok {
		t.Error("it fits once big is stopped")
	}
}

func TestMemLogLines(t *testing.T) {
	for line, want := range map[string]string{
		"common_fit_params: failed to fit params to free device memory: n_gpu_layers already set by user to 99, abort":      "fit",
		"ggml_backend_cuda_buffer_type_alloc_buffer: allocating 18944.00 MiB on device 0: cudaMalloc failed: out of memory": "oom",
		"llama_model_load: error loading model: unable to allocate ROCm1 buffer":                                            "oom",
		"ggml_gallocr_reserve_n: failed to allocate ROCm0 buffer of size 2147483648":                                        "oom",
		"ggml_vulkan: Device memory allocation of size 1024 failed. vk::Device::allocateMemory: ErrorOutOfDeviceMemory":     "oom",
		"hipMalloc failed: hipErrorOutOfMemory":                                                                             "oom",
		"load_tensors: offloaded 65/65 layers to GPU":                                                                       "",
		"srv  log_server_r: request: GET /health 127.0.0.1 503":                                                             "",
	} {
		if got := memLogLine(line); got != want {
			t.Errorf("memLogLine(%q) = %q, want %q", line, got, want)
		}
	}
	if g := oomGPU("unable to allocate ROCm1 buffer", []int{3, 4}); g != 4 {
		t.Errorf("ROCm1 of [3 4] = %d", g)
	}
	if g := oomGPU("allocating 1.00 MiB on device 0: cudaMalloc failed", []int{2}); g != 2 {
		t.Errorf("device 0 of [2] = %d", g)
	}
	if g := oomGPU("out of memory", []int{2}); g != -1 {
		t.Errorf("no device named: %d", g)
	}
	msg := (*vramState)(nil).oomMessage(config.InstanceConf{GPUIDs: []int{2}}, "out of memory", map[int]int64{2: 16998})
	if msg != "out of VRAM on GPU 2: 16.6 GB were free" {
		t.Errorf("oomMessage = %q", msg)
	}
}

// v9Schema is chatSchema as it was at v9: no model_runs.
func v9Schema(t *testing.T) string {
	t.Helper()
	i := strings.Index(store.ChatSchema, "-- VRAM per launch config (v10)")
	if i < 0 {
		t.Fatal("schema has no model_runs section")
	}
	return store.ChatSchema[:i]
}

func TestModelRunsMigrationAndRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{v9Schema(t), `PRAGMA user_version = 9`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := store.OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	var ver int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&ver)
	if ver != store.ChatSchemaVersion {
		t.Errorf("user_version %d, chatSchemaVersion %d", ver, store.ChatSchemaVersion)
	}

	cfg := &config.Config{ServerBin: "/bin/true", GPUBackend: "rocm"}
	v := newVRAMState(cfg, NewManager(cfg))
	// Recorded before the database is attached (boot), written on attach.
	v.UpdateRun("early", "a", func(r *ModelRun) { r.VRAM = map[int]int64{0: 100} })
	v.Attach(s.Db)
	v.UpdateRun("h1", "qwen", func(r *ModelRun) {
		r.VRAM = map[int]int64{2: 18944}
		r.Estimate = &memEstimate{Need: map[int]int64{2: 19000}, Breakdown: map[int]MemParts{2: {Model: 17000, Context: 1500, Compute: 500}}, Source: SrcEstimate}
		r.LoadMs, r.LoadAvgMs, r.Loads = 41000, 40000, 3
	})
	var vram string
	s.Db.QueryRow(`SELECT vram FROM model_runs WHERE conf_hash = 'h1'`).Scan(&vram)
	if vram != `{"2":18944}` {
		t.Errorf("stored vram %s", vram)
	}
	// Old rows go on attach.
	if _, err := s.Db.Exec(`INSERT INTO model_runs (conf_hash, instance, updated_at) VALUES ('old', 'x', 1)`); err != nil {
		t.Fatal(err)
	}
	v2 := newVRAMState(cfg, NewManager(cfg))
	v2.Attach(s.Db)
	r, ok := v2.Run("h1")
	if !ok || r.VRAM[2] != 18944 || r.Estimate == nil || r.Estimate.Breakdown[2].Context != 1500 || r.LoadAvgMs != 40000 || r.Loads != 3 {
		t.Errorf("reloaded: %+v ok=%v", r, ok)
	}
	if _, ok := v2.Run("early"); !ok {
		t.Error("a run recorded before attach wasn't written")
	}
	if _, ok := v2.Run("old"); ok {
		t.Error("a row older than modelRunsKeep should be pruned")
	}
	e, ok := func() (memEstimate, bool) { v2.mu.Lock(); defer v2.mu.Unlock(); return v2.cachedLocked("h1") }()
	if !ok || e.Source != SrcMeasured || e.Need[2] != 18944 || e.Breakdown[2].Model != 17000 {
		t.Errorf("a measured run is the best estimate: %+v", e)
	}
	v2.Detach()
	v2.UpdateRun("after", "x", func(*ModelRun) {}) // must not write to a closed db
	s.Close()
}
