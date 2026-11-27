package supervisor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
)

func TestInstanceStateBroadcast(t *testing.T) {
	shortSchedTimes(t)
	rig := newFakeRig(t, "healthy", "a")
	extra := append(*rig.cfg.Instances[0].ExtraArgs, "--fake-load-delay", "100ms")
	rig.cfg.Instances[0].ExtraArgs = &extra
	mgr := NewManager(rig.cfg)
	t.Cleanup(mgr.Shutdown)
	inst := mgr.Get("a")
	// Watch every change by selecting on the channel, never polling.
	seen := make(chan []InstanceState, 1)
	ready := make(chan struct{})
	go func() {
		var states []InstanceState
		state, ch := inst.stateAndChanged()
		close(ready)
		for state != StateRunning {
			select {
			case <-ch:
			case <-time.After(10 * time.Second):
				seen <- append(states, "timeout")
				return
			}
			state, ch = inst.stateAndChanged()
			states = append(states, state)
		}
		seen <- states
	}()
	<-ready
	if err := mgr.StartInstance("a"); err != nil {
		t.Fatal(err)
	}
	got := <-seen
	if len(got) < 2 || got[0] != StateStarting || got[len(got)-1] != StateRunning {
		t.Errorf("states seen: %v", got)
	}
	_, ch := inst.stateAndChanged()
	go mgr.StopInstance("a")
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatal("stop didn't signal")
	}
	fakes.WaitFor(t, 5*time.Second, "stopped", func() bool { return inst.State() == StateStopped })
}

// TestOnDemandWithTheRealLedger runs the scheduler on m.vram itself: one
// fake 32 GB MI50 (rocm-smi's use is what the fake servers write into a fake
// KFD tree), estimates from the fake measure role, a 1 GB margin.
func TestOnDemandWithTheRealLedger(t *testing.T) {
	shortSchedTimes(t)
	shortVRAMTimes(t)
	root := t.TempDir()
	nodes := []kfdNode{{0, 0}, {1001, 0x03}}
	if err := writeKFDTopology(root, nodes); err != nil {
		t.Fatal(err)
	}
	stubKFD(t, root, nil)
	stubGPUTools(t, map[string]bool{"rocm-smi": true}, func(string, ...string) ([]byte, error) {
		used := int64(0)
		procs, _ := os.ReadDir(filepath.Join(root, "proc"))
		for _, p := range procs {
			files, _ := os.ReadDir(filepath.Join(root, "proc", p.Name()))
			for _, f := range files {
				used += ReadIntFile(filepath.Join(root, "proc", p.Name(), f.Name()))
			}
		}
		return []byte(fmt.Sprintf(`{"card0": {"Card Series": "MI50", "PCI Bus": "0000:03:00.0", "VRAM Total Memory (B)": "34342961152", "VRAM Total Used Memory (B)": "%d"}}`, used)), nil
	})
	resetHIPCache(t)
	gpu.RunRocminfo = func(context.Context) ([]byte, error) { return nil, errors.New("no rocminfo") }
	rig := newFakeRig(t, "healthy")
	rig.cfg.GPUBackend, rig.cfg.VRAMMarginMB = "rocm", 1024
	rig.cfg.OnDemand = config.OnDemandConf{Enabled: true, LoadTimeout: config.Duration{Duration: 20 * time.Second}, MaxWaiting: 8}
	for _, name := range []string{"a", "b"} {
		extra := []string{"--fake-mem", "model=18000,ctx=1000,compute=500", "--fake-kfd", root}
		rig.cfg.Instances = append(rig.cfg.Instances, config.InstanceConf{Name: name, Model: "/dev/null", Port: fakes.FreePort(t), GPUIDs: []int{0}, Load: config.LoadOnDemand, ExtraArgs: &extra})
	}
	mgr := NewManager(rig.cfg)
	t.Cleanup(mgr.Shutdown)
	use := func(name string) func() {
		t.Helper()
		rel, _, err := mgr.Sched.Use(context.Background(), mgr.Get(name), SrcLAN, nil)
		if err != nil {
			t.Fatalf("Use(%s): %v", name, err)
		}
		return rel
	}
	use("a")()
	if use, ok := mgr.Vram.Use(true); !ok || use["a"][0] != 19500 {
		t.Fatalf("a's use: %v %v", use, ok)
	}
	// b needs 19.0 GB + 1 GB kept free; 12.9 GB are: a goes.
	use("b")()
	if mgr.Get("a").State() != StateStopped || mgr.Get("b").State() != StateRunning {
		t.Errorf("a %s, b %s", mgr.Get("a").State(), mgr.Get("b").State())
	}
	evs := mgr.Events.Recent(50)
	var kinds []string
	for i := len(evs) - 1; i >= 0; i-- {
		kinds = append(kinds, evs[i].Kind+":"+evs[i].Model)
	}
	if got := strings.Join(kinds, " "); got != "load:a evict:a load:b" {
		t.Errorf("events: %s", got)
	}
}
