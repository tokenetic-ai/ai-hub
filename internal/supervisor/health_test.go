package supervisor

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
)

// TestStopDuringInFlightHealthCheckEndsStopped is the P1 #2 regression and
// its follow-up: a stop that begins while a health check's result is still
// on its way must win, whichever goroutine gets there first. No
// "unhealthy", no kill, no "health checks failed" left on the stopped
// instance, no crash or restart in the feed, for every kind of stop. The
// two orders that left that error on 79ac40b are forced with healthHooks:
//
//   - check first: the check is held in flight until the stop aborts it
//     (an aborted check reads as failed), and the supervisor's Stop is held
//     until the health loop has handled that result;
//   - stop in the gap: a check fails, and the stop begins after the loop's
//     own staleness checks but before it applies the result; the process
//     isn't reaped until the loop is done (still inst.proc, as when a model
//     takes a while to exit).
func TestStopDuringInFlightHealthCheckEndsStopped(t *testing.T) {
	stops := []struct {
		name string
		stop func(m *Manager) error
		want InstanceState
		feed []string // the instance's activity feed afterwards
	}{
		{"stop", func(m *Manager) error { return m.StopInstance("f1") }, StateStopped, []string{EvReady, EvStopped}},
		{"idle unload", func(m *Manager) error { return m.stopInstance("f1", EvIdleUnload, "unloaded after 5m idle") }, StateStopped, []string{EvReady, EvIdleUnload}},
		{"evict", func(m *Manager) error { return m.stopInstance("f1", EvEvict, "unloaded to make room for f2") }, StateStopped, []string{EvReady, EvEvict}},
		{"restart", func(m *Manager) error { return m.RestartInstance("f1") }, StateRunning, []string{EvReady, EvStopped, EvReady}},
		{"remove", func(m *Manager) error { m.RemoveInstance("f1"); return nil }, StateStopped, []string{EvReady, EvStopped}},
		{"shutdown", func(m *Manager) error { m.Shutdown(); return nil }, StateStopped, []string{EvReady, EvStopped}},
	}
	for _, sc := range stops {
		for _, unhealthyAfter := range []int{1, 3} {
			for _, inGap := range []bool{false, true} {
				order := "check first"
				if inGap {
					order = "stop in the gap"
				}
				t.Run(fmt.Sprintf("%s/unhealthy_after=%d/%s", sc.name, unhealthyAfter, order), func(t *testing.T) {
					stopDuringHealthCheck(t, sc.stop, sc.want, sc.feed, unhealthyAfter, inGap)
				})
			}
		}
	}
}

func stopDuringHealthCheck(t *testing.T, stop func(*Manager) error, want InstanceState, wantFeed []string, unhealthyAfter int, inGap bool) {
	bin := filepath.Join(t.TempDir(), "server.sh")
	if err := fakes.WriteExec(bin, "#!/bin/sh\nexec sleep 300\n"); err != nil {
		t.Fatal(err)
	}
	rig := newFakeRig(t, "healthy", "f1")
	rig.cfg.ServerBin = bin
	rig.cfg.HealthCheckInterval = config.Duration{Duration: 5 * time.Millisecond}
	rig.cfg.UnhealthyAfter = unhealthyAfter
	m := NewManager(rig.cfg)
	inst := m.Get("f1")

	wait := func(ch <-chan struct{}, what string) {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Errorf("timed out waiting for %s", what)
		}
	}
	var failedOnce, appliedOnce, stoppingOnce, reapedOnce, failPending atomic.Bool
	held := make(chan struct{})     // the stop may begin
	captured := make(chan struct{}) // healthDone is set
	var healthDone <-chan struct{}
	hooks := &healthHooks{
		check: func(ctx context.Context, in *Instance, state InstanceState) bool {
			if in != inst {
				return in.CheckHealth(ctx)
			}
			if state != StateRunning || !failedOnce.CompareAndSwap(false, true) {
				return true
			}
			if inGap {
				failPending.Store(true)
				return false
			}
			close(held)
			wait(ctx.Done(), "the stop to abort the in-flight check")
			return false // what an aborted request answers
		},
		apply: func(in *Instance, ended <-chan struct{}) {
			if in != inst || !inGap || !failPending.Load() || !appliedOnce.CompareAndSwap(false, true) {
				return
			}
			close(held)
			wait(ended, "the stop to end the run")
		},
		stopping: func(in *Instance, done <-chan struct{}) {
			if in != inst || !stoppingOnce.CompareAndSwap(false, true) {
				return
			}
			healthDone = done
			close(captured)
			if !inGap {
				wait(done, "the health loop to handle the aborted check")
			}
		},
	}
	reaped := func(in *Instance) {
		if in != inst || !inGap || !reapedOnce.CompareAndSwap(false, true) {
			return
		}
		wait(captured, "the supervisor to stop")
		wait(healthDone, "the health loop to return")
	}
	testHealthHooks.Store(hooks)
	oldReaped := testHookAfterWait.Swap(&reaped)
	t.Cleanup(func() {
		testHealthHooks.Store(nil)
		testHookAfterWait.Store(oldReaped)
	})
	t.Cleanup(m.Shutdown)

	if err := m.StartInstance("f1"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-held:
	case <-time.After(10 * time.Second):
		t.Fatalf("no failed health check while running (state %s)", inst.State())
	}
	if err := fakes.Within(t, 15*time.Second, "the stop", func() error { return stop(m) }); err != nil {
		t.Fatal(err)
	}
	if want == StateRunning { // a restart's new run comes up
		fakes.WaitFor(t, 5*time.Second, "the new run running", func() bool { return inst.State() == StateRunning })
	} else if st := inst.State(); st != want {
		t.Errorf("state = %s after the stop, want %s", st, want)
	}
	st := inst.Status()
	if st.LastError != "" {
		t.Errorf("lastError = %q after a clean stop", st.LastError)
	}
	if st.RestartCount != 0 {
		t.Errorf("restart count = %d after a clean stop", st.RestartCount)
	}
	var feed []string
	for _, e := range m.Events.Recent(100) {
		if e.Model == "f1" {
			feed = append([]string{e.Kind + ": " + e.Msg}, feed...)
		}
	}
	ok := len(feed) == len(wantFeed)
	for i := 0; ok && i < len(feed); i++ {
		ok = strings.HasPrefix(feed[i], wantFeed[i]+": ")
	}
	if !ok {
		t.Errorf("activity feed = %q, want kinds %q", feed, wantFeed)
	}
}

// TestHealthResultForEndedRunIsDropped: a stop that begins after the health
// loop's own checks but before it applies a failed result (the gap between
// reading p.done and taking the lock) must still win. Both moments are
// covered: the stop has marked the run (endRun) but Stop hasn't run, and
// Stop has run but the process isn't reaped yet (still inst.proc).
func TestHealthResultForEndedRunIsDropped(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "server.sh")
	if err := fakes.WriteExec(bin, "#!/bin/sh\nexec sleep 300\n"); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		end  func(inst *Instance)
	}{
		{"stop begun", func(inst *Instance) { inst.endRun() }},
		{"stopped, not reaped", func(inst *Instance) {
			inst.Mu.Lock()
			inst.RawState = StateStopped
			inst.endRunLocked(inst.proc)
			inst.Mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := exec.Command(bin)
			procgroup.SetProcAttrs(cmd)
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				procgroup.KillGroup(cmd.Process)
				_ = cmd.Wait()
			})
			inst := NewInstance(config.InstanceConf{Name: "x"}, &config.Config{})
			inst.events = &EventLog{}
			p := &proc{cmd: cmd, done: make(chan struct{}), exited: make(chan struct{})}
			inst.proc, inst.RawState = p, StateRunning
			before, _ := inst.stateAndChanged()

			tc.end(inst)

			if inst.transitionThen(p, before, StateUnhealthy, func() { inst.events.Add(evUnhealthy, "x", "health check failed") }) {
				t.Error("an ended run was demoted to unhealthy")
			}
			if inst.killProcess(p, "health checks failed 1 times in a row") {
				t.Error("an ended run was killed by the health loop")
			}
			inst.Mu.Lock()
			lastErr := inst.lastError
			inst.Mu.Unlock()
			if lastErr != "" {
				t.Errorf("lastError = %q", lastErr)
			}
			if ev := inst.events.Recent(10); len(ev) != 0 {
				t.Errorf("feed = %+v, want nothing", ev)
			}
			if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
				t.Errorf("the process was killed: %v", err)
			}
		})
	}
}

func TestTransitionRequiresCurrentRunAndState(t *testing.T) {
	inst := NewInstance(config.InstanceConf{Name: "x"}, &config.Config{})
	p := &proc{}
	inst.proc = p
	inst.RawState = StateRunning

	if inst.transition(&proc{}, StateRunning, StateUnhealthy) {
		t.Fatal("transition applied for a run that is not current")
	}
	if inst.transition(p, StateStarting, StateRunning) {
		t.Fatal("transition applied from the wrong state")
	}
	if !inst.transition(p, StateRunning, StateUnhealthy) || inst.State() != StateUnhealthy {
		t.Fatal("valid transition was not applied")
	}
	inst.proc = nil
	inst.RawState = StateCrashed
	if !inst.transition(nil, StateCrashed, StateRestarting) {
		t.Fatal("transition with no process was not applied")
	}
}

// TestHealthCheckDoesNotKillWhileStarting is the P1 #3 regression: a model that
// takes longer than unhealthy_after x interval to load (or an -hf download) was
// killed from the starting state and crash-looped until max_restarts.
func TestHealthCheckDoesNotKillWhileStarting(t *testing.T) {
	rig := newFakeRig(t, "never-ready", "loading")
	rig.cfg.HealthCheckInterval = config.Duration{Duration: 30 * time.Millisecond}
	rig.cfg.HealthCheckTimeout = config.Duration{Duration: 100 * time.Millisecond}
	rig.cfg.UnhealthyAfter = 2
	m := NewManager(rig.cfg)
	defer m.Shutdown()
	inst := m.Get("loading")

	if err := m.StartInstance("loading"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 2*time.Second, "process", func() bool { return inst.CurrentPid() != 0 })
	pid := inst.CurrentPid()

	time.Sleep(700 * time.Millisecond) // ~20 failed checks, 10x unhealthy_after
	if st := inst.State(); st != StateStarting {
		t.Fatalf("state = %s, want starting", st)
	}
	if got := inst.RestartCount(); got != 0 {
		t.Fatalf("loading instance was restarted %d time(s)", got)
	}
	if got := inst.CurrentPid(); got != pid {
		t.Fatalf("loading process was replaced (%d -> %d)", pid, got)
	}
}

// TestReadyInstanceMarkedRunningBeforeFullInterval: with the default 30s
// interval, a model that finished loading used to stay "starting" (chat 503)
// for up to 30s; while starting the loop now polls at startingPollInterval.
func TestReadyInstanceMarkedRunningBeforeFullInterval(t *testing.T) {
	old := StartingPollInterval
	StartingPollInterval = 50 * time.Millisecond
	defer func() { StartingPollInterval = old }()

	rig := newFakeRig(t, "healthy", "f1")
	rig.cfg.HealthCheckInterval = config.Duration{Duration: 30 * time.Second}
	m := NewManager(rig.cfg)
	defer m.Shutdown()

	if err := m.StartInstance("f1"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 2*time.Second, "running well before the 30s interval", func() bool { return m.Get("f1").State() == StateRunning })
}

func TestNextHealthDelay(t *testing.T) {
	if got := nextHealthDelay(30*time.Second, StateStarting); got != StartingPollInterval {
		t.Errorf("starting: got %s, want %s", got, StartingPollInterval)
	}
	if got := nextHealthDelay(30*time.Second, StateRunning); got != 30*time.Second {
		t.Errorf("running: got %s, want 30s", got)
	}
	if got := nextHealthDelay(time.Second, StateStarting); got != time.Second {
		t.Errorf("short interval while starting: got %s, want 1s", got)
	}
}
