package supervisor

import (
	"testing"
	"time"
)

// TestNoStartAfterShutdown: a /start arriving while the manager shuts down
// used to spawn a process just before exit (and call wg.Add after wg.Wait).
func TestNoStartAfterShutdown(t *testing.T) {
	rig := newFakeRig(t, "healthy", "f1")
	m := NewManager(rig.cfg)
	m.Shutdown()
	if err := m.StartInstance("f1"); err == nil {
		t.Fatal("StartInstance succeeded after Shutdown")
	}
	time.Sleep(100 * time.Millisecond)
	if live := rig.livePids(t); len(live) != 0 {
		t.Fatalf("process spawned after Shutdown: %v", live)
	}
	m.Shutdown() // idempotent
}
