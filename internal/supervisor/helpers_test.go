package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
)

type fakeRig struct {
	cfg    *config.Config
	pidDir string
}

// newFakeRig builds a Config with one instance per name, each running the fake
// server in the given mode on its own free port.
func newFakeRig(t *testing.T, mode string, names ...string) *fakeRig {
	t.Helper()
	dir := t.TempDir()
	pidDir := filepath.Join(dir, "pids")
	if err := os.Mkdir(pidDir, 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{
		ServerBin:           fakes.FakeServerBin(t),
		RestartDelay:        config.Duration{Duration: 50 * time.Millisecond},
		MaxRestarts:         5,
		HealthCheckInterval: config.Duration{Duration: 30 * time.Second},
		HealthCheckTimeout:  config.Duration{Duration: time.Second},
		GPUBackend:          "metal",
		Host:                "127.0.0.1",
		NGL:                 1,
		ContextLength:       128,
		Path:                filepath.Join(dir, "config.yaml"),
	}
	for _, name := range names {
		extra := []string{"--fake-mode", mode, "--fake-pid-dir", pidDir}
		cfg.Instances = append(cfg.Instances, config.InstanceConf{
			Name: name, Model: "/dev/null", Port: fakes.FreePort(t), GPUIDs: []int{0}, ExtraArgs: &extra,
		})
	}
	return &fakeRig{cfg: cfg, pidDir: pidDir}
}

// livePids returns the fake servers that have been started and not yet reaped.
func (r *fakeRig) livePids(t *testing.T) []int {
	t.Helper()
	entries, err := os.ReadDir(r.pidDir)
	if err != nil {
		t.Fatal(err)
	}
	var live []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if syscall.Kill(pid, 0) == nil {
			live = append(live, pid)
		}
	}
	return live
}

func stubGPUTools(t *testing.T, onPath map[string]bool, run func(name string, args ...string) ([]byte, error)) {
	t.Helper()
	t.Cleanup(gpu.StubTools(onPath, run))
}

func resetHIPCache(t *testing.T) {
	t.Helper()
	t.Cleanup(gpu.ResetHIP())
}

// shortSchedTimes makes health checks, progress ticks and room waits fast.
func shortSchedTimes(t *testing.T) {
	t.Helper()
	oldPoll, oldTick, oldRoomPoll, oldRoomWait, oldIdle := StartingPollInterval, UseTick, RoomPoll, RoomWait, IdleCheckEvery
	StartingPollInterval, UseTick, RoomPoll, RoomWait, IdleCheckEvery = 10*time.Millisecond, 20*time.Millisecond, 5*time.Millisecond, 2*time.Second, time.Hour
	t.Cleanup(func() {
		StartingPollInterval, UseTick, RoomPoll, RoomWait, IdleCheckEvery = oldPoll, oldTick, oldRoomPoll, oldRoomWait, oldIdle
	})
}

// fakeRAM is the system for the tier's tests: residency per file, a
// MemAvailable that locked bytes come out of, and a log of what was done.
type fakeRAM struct {
	mu       sync.Mutex
	avail    int64
	res      map[string]int64
	size     map[string]int64
	locked   map[string]bool
	denyLock bool
	calls    []string
	gate     chan struct{} // if set, warm and lock wait for it
}

func (f *fakeRAM) Supported() (bool, string) { return true, "" }

func (f *fakeRAM) MemInfo() (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.avail, 256 * Gib, nil
}

func (f *fakeRAM) Resident(p string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.res[p], nil
}

func (f *fakeRAM) work(ctx context.Context, p string, pause func(context.Context) error) error {
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return pause(ctx)
}

func (f *fakeRAM) Warm(ctx context.Context, p string, pause func(context.Context) error) error {
	if err := f.work(ctx, p, pause); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "warm "+filepath.Base(p))
	f.res[p] = f.size[p]
	return nil
}

type fakeLock struct {
	f *fakeRAM
	p string
}

func (l fakeLock) Unlock() {
	l.f.mu.Lock()
	defer l.f.mu.Unlock()
	l.f.calls = append(l.f.calls, "unlock "+filepath.Base(l.p))
	delete(l.f.locked, l.p)
	l.f.avail += l.f.size[l.p]
}

func (f *fakeRAM) Lock(ctx context.Context, p string, pause func(context.Context) error) (RamLock, error) {
	if err := f.work(ctx, p, pause); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denyLock {
		f.calls = append(f.calls, "lock denied "+filepath.Base(p))
		return nil, &LockDeniedError{Err: errors.New("cannot allocate memory")}
	}
	f.calls = append(f.calls, "lock "+filepath.Base(p))
	f.locked[p] = true
	f.res[p] = f.size[p]
	f.avail -= f.size[p]
	return fakeLock{f, p}, nil
}

func (f *fakeRAM) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}

func portOf(t *testing.T, u string) int {
	t.Helper()
	_, p, err := net.SplitHostPort(strings.TrimPrefix(u, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	n, _ := strconv.Atoi(p)
	return n
}

func setState(inst *Instance, s InstanceState) {
	inst.Mu.Lock()
	inst.RawState = s
	inst.Mu.Unlock()
}

func useSpeechConfDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := SpeechConfDir
	SpeechConfDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { SpeechConfDir = old })
	return dir
}

func pidAlive(pid int) bool { return syscall.Kill(pid, 0) == nil }

// shortVRAMTimes makes recording and the starting poll fast.
func shortVRAMTimes(t *testing.T) {
	t.Helper()
	oldDelay, oldEvery, oldFor, oldPoll := VramRecordDelay, VramRecordEvery, VramRecordFor, StartingPollInterval
	VramRecordDelay, VramRecordEvery, VramRecordFor, StartingPollInterval = 30*time.Millisecond, 30*time.Millisecond, 300*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() {
		VramRecordDelay, VramRecordEvery, VramRecordFor, StartingPollInterval = oldDelay, oldEvery, oldFor, oldPoll
	})
}

// kfdNode is one node of a fake KFD topology: gpu_id 0 is a CPU.
type kfdNode struct {
	gpuID, bus int
}

// writeKFDTopology lays out <root>/topology/nodes/<n>/{gpu_id,properties} the
// way amdgpu does (location_id = bus<<8 | dev<<3 | fn, in decimal).
func writeKFDTopology(root string, nodes []kfdNode) error {
	for n, nd := range nodes {
		dir := filepath.Join(root, "topology", "nodes", strconv.Itoa(n))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "gpu_id"), []byte(strconv.Itoa(nd.gpuID)+"\n"), 0o644); err != nil {
			return err
		}
		props := fmt.Sprintf("cpu_cores_count 0\nsimd_count 240\nlocation_id %d\ndomain 0\ndrm_render_minor %d\n", nd.bus<<8, 128+n)
		if err := os.WriteFile(filepath.Join(dir, "properties"), []byte(props), 0o644); err != nil {
			return err
		}
	}
	return os.MkdirAll(filepath.Join(root, "proc"), 0o755)
}

// stubKFD points the KFD reader at a fake tree with fake process groups.
func stubKFD(t *testing.T, root string, groups map[int]int) {
	t.Helper()
	oldRoot, oldPgid, oldBus := KfdRoot, procgroup.PgidOf, KfdBusIndex
	KfdRoot = root
	KfdBusIndex = func() map[int]int { return nil }
	if groups != nil {
		procgroup.PgidOf = func(pid int) (int, error) {
			if pg, ok := groups[pid]; ok {
				return pg, nil
			}
			return 0, errors.New("no such process")
		}
	}
	t.Cleanup(func() { KfdRoot, procgroup.PgidOf, KfdBusIndex = oldRoot, oldPgid, oldBus })
}

func newTestConfig(t *testing.T) *config.Config {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	cfg := &config.Config{
		ServerBin:           "/bin/true",
		ManagerPort:         0,
		RestartDelay:        config.Duration{Duration: 1 * time.Second},
		MaxRestarts:         1,
		HealthCheckInterval: config.Duration{Duration: 1 * time.Second},
		GPUBackend:          "vulkan",
		Host:                "127.0.0.1",
		NGL:                 99,
		ContextLength:       2048,
		AllowedHosts:        []string{"example.com"}, // httptest.NewRequest's default Host
		Path:                path,
	}
	if err := os.WriteFile(path, []byte("server_bin: /bin/true\n"), 0640); err != nil {
		t.Fatal(err)
	}
	return cfg
}
