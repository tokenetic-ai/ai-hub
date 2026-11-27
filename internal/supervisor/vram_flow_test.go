package supervisor

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
)

func TestOutOfMemoryAtStartIsNotRetried(t *testing.T) {
	rig := newFakeRig(t, "oom", "x")
	m := NewManager(rig.cfg)
	t.Cleanup(m.Shutdown)
	inst := m.Get("x")
	// Known need and free GPU memory make the message.
	m.Vram.NoteGPUs([]gpu.GPUStat{{Index: 0, MemTotalMB: 32768, MemUsedMB: 16384}})
	id := Identify(inst.Conf, rig.cfg)
	m.Vram.UpdateRun(id.Hash, "x", func(r *ModelRun) { r.Estimate = &memEstimate{Need: map[int]int64{0: 20480}, Source: SrcEstimate} })
	if err := m.StartInstance("x"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 5*time.Second, "the supervisor to give up", func() bool { return inst.State() == StateCrashed && !m.IsSupervised("x") })
	st := inst.Status()
	if !st.OutOfMemory || st.LastError != "out of VRAM on GPU 0: needs ~20.0 GB, 16.0 GB were free" || st.RestartCount != 0 {
		t.Errorf("status: %+v", st)
	}
	if ents, _ := os.ReadDir(rig.pidDir); len(ents) != 1 {
		t.Errorf("started %d times, want once", len(ents))
	}
	evs := m.Events.Recent(10)
	if len(evs) == 0 || evs[0].Kind != EvOOM || !strings.Contains(evs[0].Msg, "not restarted") {
		t.Errorf("events: %+v", evs)
	}
}

func TestFitWarning(t *testing.T) {
	old := StartingPollInterval
	StartingPollInterval = 30 * time.Millisecond
	t.Cleanup(func() { StartingPollInterval = old })
	rig := newFakeRig(t, "fit-warn", "w")
	m := NewManager(rig.cfg)
	t.Cleanup(m.Shutdown)
	if err := m.StartInstance("w"); err != nil {
		t.Fatal(err)
	}
	inst := m.Get("w")
	fakes.WaitFor(t, 5*time.Second, "w running", func() bool { return inst.State() == StateRunning })
	if w := inst.memWarning(); !strings.Contains(w, "failed to fit params") || inst.OutOfMemory() {
		t.Errorf("warning %q oom %v", w, inst.OutOfMemory())
	}

	// The same warning followed by an exit while loading is out of memory.
	rig2 := newFakeRig(t, "fit-warn-crash", "c")
	m2 := NewManager(rig2.cfg)
	t.Cleanup(m2.Shutdown)
	if err := m2.StartInstance("c"); err != nil {
		t.Fatal(err)
	}
	c := m2.Get("c")
	fakes.WaitFor(t, 5*time.Second, "c given up", func() bool { return c.State() == StateCrashed && !m2.IsSupervised("c") })
	if !c.OutOfMemory() || !strings.HasPrefix(c.Status().LastError, "out of VRAM on GPU 0") {
		t.Errorf("status: %+v", c.Status())
	}
}
