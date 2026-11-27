package supervisor

import (
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/logring"
)

// TestLongLogLineDoesNotWedgeServer is the P1 #5 regression: bufio.Scanner
// stopped at the first line over 64 KiB, nothing drained the pipe any more, and
// the child blocked forever on its next write.
func TestLongLogLineDoesNotWedgeServer(t *testing.T) {
	old := StartingPollInterval
	StartingPollInterval = 50 * time.Millisecond
	defer func() { StartingPollInterval = old }()

	rig := newFakeRig(t, "long-line", "f1")
	m := NewManager(rig.cfg)
	defer m.Shutdown()
	inst := m.Get("f1")

	if err := m.StartInstance("f1"); err != nil {
		t.Fatal(err)
	}
	// The fake only starts serving after both writes complete.
	fakes.WaitFor(t, 3*time.Second, "running after the long line", func() bool { return inst.State() == StateRunning })

	var truncated, after bool
	for _, l := range inst.Logs() {
		truncated = truncated || strings.HasSuffix(l, logring.TruncatedMarker)
		after = after || l == "after-long-line"
	}
	if !truncated || !after {
		t.Fatalf("logs: truncated=%v after=%v; want both", truncated, after)
	}
}

// TestCrashReasonCapturedBeforeExit: the final line a crashing server prints
// must be in the log by the time the instance is marked crashed.
func TestCrashReasonCapturedBeforeExit(t *testing.T) {
	dir := t.TempDir()
	bin := dir + "/crash.sh"
	script := "#!/bin/sh\necho 'loading model'\necho 'fatal: out of device memory' >&2\nexit 3\n"
	if err := fakes.WriteExec(bin, script); err != nil {
		t.Fatal(err)
	}
	rig := newFakeRig(t, "healthy", "f1")
	rig.cfg.ServerBin = bin
	rig.cfg.RestartDelay = config.Duration{Duration: 10 * time.Second}
	m := NewManager(rig.cfg)
	defer m.Shutdown()
	inst := m.Get("f1")

	for i := 0; i < 20; i++ {
		inst.Mu.Lock()
		inst.logs = logring.NewRingBuffer(logBufferSize)
		inst.Mu.Unlock()
		if err := m.StartInstance("f1"); err != nil {
			t.Fatal(err)
		}
		fakes.WaitFor(t, 2*time.Second, "crash", func() bool { return inst.State() == StateRestarting })
		logs := inst.Logs()
		if len(logs) == 0 || logs[len(logs)-1] != "fatal: out of device memory" {
			t.Fatalf("round %d: logs at crash time = %q, want the fatal line last", i, logs)
		}
		if err := m.StopInstance("f1"); err != nil {
			t.Fatal(err)
		}
	}
}
