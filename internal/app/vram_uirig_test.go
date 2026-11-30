package app

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// uiRigEnv runs the whole manager from the test binary as if on a server with
// five AMD MI50s (rocm-smi and rocminfo faked), a fake KFD tree under
// $AI_HUB_UI_RIG/kfd that the fake servers write themselves into
// (--fake-kfd), so the VRAM UI can be checked in a browser. Test-only: it
// isn't in the AI Hub binary.
//
//	go test -c -o fakeserver ./internal/app && AI_HUB_UI_RIG=$PWD/rig ./fakeserver -config rig/config.yaml
const uiRigEnv = "AI_HUB_UI_RIG"

var uiRigBuses = []int{0x03, 0x23, 0x43, 0x63, 0x83}

func runUIRig(dir string) {
	kfd := filepath.Join(dir, "kfd")
	// Topology order differs from HIP order, like on a real board.
	nodes := []kfdNode{{0, 0}, {53498, 0x23}, {41212, 0x03}, {2266, 0x43}, {7714, 0x63}, {60061, 0x83}}
	if err := writeKFDTopology(kfd, nodes); err != nil {
		log.Fatal(err)
	}
	supervisor.KfdRoot = kfd
	var info strings.Builder
	for _, b := range uiRigBuses {
		fmt.Fprintf(&info, "  Name:                    gfx906\n  Device Type:             GPU\n  BDFID:                   %d\n", b<<8)
	}
	gpu.RunRocminfo = func(context.Context) ([]byte, error) { return []byte(info.String()), nil }
	gpu.LookGPUTool = func(name string) (string, error) { return "/usr/bin/" + name, nil }
	gpu.RunGPUTool = func(_ context.Context, name string, _ ...string) ([]byte, error) {
		if name != "rocm-smi" {
			return nil, fmt.Errorf("%s isn't faked", name)
		}
		return uiRigSMI(kfd, nodes), nil
	}
	os.Setenv(fakes.FakeServerEnv, "1") // the instances it starts are fake servers
	supervisor.NewRAMSys = func() supervisor.RamOS { return &uiRigRAM{res: map[string]int64{}, locked: map[string]bool{}} }
	// AI_HUB_UI_RIG_RELEASES points the update check at a fake GitHub, as
	// release v0.2.0, so the update bar can be looked at.
	if u := os.Getenv("AI_HUB_UI_RIG_RELEASES"); u != "" {
		updatesURL, updatesFirst, buildInfo.Version = u, 2*time.Second, "v0.2.0"
	}
	Main()
}

// uiRigRAM is a Linux page cache for the UI rig: 256 GB, files become
// resident as they're "read" (a second per file, pausing like the real one).
type uiRigRAM struct {
	mu     sync.Mutex
	res    map[string]int64
	locked map[string]bool
}

func (u *uiRigRAM) Supported() (bool, string) { return true, "" }

func (u *uiRigRAM) MemInfo() (int64, int64, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	avail := int64(180) << 30
	for p := range u.locked {
		avail -= u.res[p]
	}
	return avail, 256 << 30, nil
}

func (u *uiRigRAM) Resident(p string) (int64, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.res[p], nil
}

func (u *uiRigRAM) fill(ctx context.Context, p string, pause func(context.Context) error) error {
	fi, err := os.Stat(p)
	if err != nil {
		return err
	}
	for i := int64(1); i <= 4; i++ {
		if err := pause(ctx); err != nil {
			return err
		}
		select {
		case <-time.After(250 * time.Millisecond):
		case <-ctx.Done():
			return ctx.Err()
		}
		u.mu.Lock()
		u.res[p] = fi.Size() * i / 4
		u.mu.Unlock()
	}
	return nil
}

func (u *uiRigRAM) Warm(ctx context.Context, p string, pause func(context.Context) error) error {
	return u.fill(ctx, p, pause)
}

type uiRigLock struct {
	u *uiRigRAM
	p string
}

func (l uiRigLock) Unlock() {
	l.u.mu.Lock()
	delete(l.u.locked, l.p)
	l.u.mu.Unlock()
}

func (u *uiRigRAM) Lock(ctx context.Context, p string, pause func(context.Context) error) (supervisor.RamLock, error) {
	if err := u.fill(ctx, p, pause); err != nil {
		return nil, err
	}
	u.mu.Lock()
	u.locked[p] = true
	u.mu.Unlock()
	return uiRigLock{u, p}, nil
}

// uiRigSMI is rocm-smi --json for the five cards: VRAM used is what the live
// fake servers wrote into the KFD tree, plus some other processes'.
func uiRigSMI(kfd string, nodes []kfdNode) []byte {
	byBus := map[int]int64{}
	idOf := map[int]int{}
	for _, n := range nodes {
		if n.gpuID != 0 {
			idOf[n.gpuID] = n.bus
		}
	}
	procs, _ := os.ReadDir(filepath.Join(kfd, "proc"))
	for _, p := range procs {
		pid, err := strconv.Atoi(p.Name())
		if err != nil || syscall.Kill(pid, 0) != nil {
			continue
		}
		files, _ := os.ReadDir(filepath.Join(kfd, "proc", p.Name()))
		for _, f := range files {
			id, _ := strconv.Atoi(strings.TrimPrefix(f.Name(), "vram_"))
			byBus[idOf[id]] += supervisor.ReadIntFile(filepath.Join(kfd, "proc", p.Name(), f.Name()))
		}
	}
	other := []int64{280, 3100, 40, 40, 40}
	out := map[string]map[string]string{}
	for i, b := range uiRigBuses {
		used := byBus[b] + other[i]<<20
		out[fmt.Sprintf("card%d", i)] = map[string]string{
			"Card Series": "AMD Instinct MI50 32GB", "PCI Bus": fmt.Sprintf("0000:%02X:00.0", b),
			"GPU use (%)": strconv.Itoa((i * 17) % 60), "VRAM Total Memory (B)": "34342961152", "VRAM Total Used Memory (B)": strconv.FormatInt(used, 10),
			"Temperature (Sensor edge) (C)": strconv.Itoa(38 + i*6), "Average Graphics Package Power (W)": strconv.Itoa(22 + i*15),
		}
	}
	b, _ := json.Marshal(out)
	return b
}
