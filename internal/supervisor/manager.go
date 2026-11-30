// Package supervisor runs the model servers: it starts each instance as a
// child process, checks its health, restarts it, loads models on request
// and keeps the VRAM ledger.
package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log"
	"reflect"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// restartStableWindow is the minimum uptime that marks a run as "stable". If an
// instance stays up at least this long before exiting, the supervisor treats the
// crash as a fresh, likely-transient failure (e.g. an intermittent backend/GPU
// abort) and resets the restart budget — so a model that runs fine for a long
// time then occasionally aborts recovers indefinitely instead of burning through
// MaxRestarts and being permanently given up on. Only fast, repeated crashes (a
// model that dies on startup) keep accumulating toward MaxRestarts. It must
// exceed a normal model's load time so a crash during/just-after loading still
// counts as a real failure. Var, not const, so tests can shorten it.
var restartStableWindow = 120 * time.Second

type supervisorHandle struct {
	cancel context.CancelFunc
	done   chan struct{}
}

type Manager struct {
	Cfg        *config.Config
	mu         sync.RWMutex
	instances  []*Instance
	byName     map[string]*Instance
	supervisor map[*Instance]*supervisorHandle
	wg         sync.WaitGroup
	stopCh     chan struct{}
	closing    bool // set by Shutdown; guarded by mu

	// Events and stats feed the dashboard.
	Events *EventLog
	Stats  *statsStore
	// Vram estimates what instances need and records what they use.
	Vram *vramState
	// Sched loads on-request models when a request needs them.
	Sched *loadScheduler
	// Ram keeps on-request models' files in the page cache (Linux).
	Ram *ramCache
	// OnReady, when set, is called (in its own goroutine) each time an
	// instance first answers its health checks after a start: the web layer
	// checks what a new model can do (modelcheck). Set it before StartAll.
	OnReady func(*Instance)
}

var ErrShuttingDown = errors.New("manager is shutting down")

func NewManager(cfg *config.Config) *Manager {
	m := &Manager{
		Cfg:        cfg,
		byName:     make(map[string]*Instance),
		supervisor: make(map[*Instance]*supervisorHandle),
		stopCh:     make(chan struct{}),
		Events:     &EventLog{},
	}
	m.Stats = newStatsStore(m.Events)
	m.Vram = newVRAMState(cfg, m)
	m.Sched = newLoadScheduler(m)
	m.Ram = NewRAMCache(m, NewRAMSys())
	cfg.Mu.RLock()
	confs := cfg.ManagedInstancesLocked()
	cfg.Mu.RUnlock()
	for _, ic := range confs {
		inst := NewInstance(ic, cfg)
		inst.events, inst.vram = m.Events, m.Vram
		m.instances = append(m.instances, inst)
		m.byName[ic.Name] = inst
	}
	return m
}

func (m *Manager) Instances() []*Instance {
	m.mu.RLock()
	defer m.mu.RUnlock()
	result := make([]*Instance, len(m.instances))
	copy(result, m.instances)
	return result
}

func (m *Manager) Get(name string) *Instance {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.byName[name]
}

// StartAll launches the always-on instances (load: always, or auto_start) on
// boot. Others stay stopped until started manually or, for on-request ones,
// by a request — important on a machine where several configured
// models can't run at once.
func (m *Manager) StartAll() {
	m.mu.RLock()
	insts := make([]*Instance, len(m.instances))
	copy(insts, m.instances)
	m.mu.RUnlock()
	reserve := map[int]int64{}
	for _, inst := range insts {
		if inst.Conf.BootStart() {
			m.primeBuild(inst.Conf)
			m.Vram.BootWarn(inst, reserve)
			inst.opMu.Lock()
			if m.isManaged(inst) {
				_ = m.supervise(inst)
			}
			inst.opMu.Unlock()
		}
	}
}

// lockInstance returns the named instance with its opMu held, or an error if it
// doesn't exist or was removed while we waited for the lock.
func (m *Manager) lockInstance(name string) (*Instance, error) {
	inst := m.Get(name)
	if inst == nil {
		return nil, fmt.Errorf("instance %q not found", name)
	}
	inst.opMu.Lock()
	if !m.isManaged(inst) {
		inst.opMu.Unlock()
		return nil, fmt.Errorf("instance %q not found", name)
	}
	return inst, nil
}

func (m *Manager) StartInstance(name string) error {
	if inst := m.Get(name); inst != nil {
		m.primeBuild(inst.Conf)
	}
	inst, err := m.lockInstance(name)
	if err != nil {
		return err
	}
	defer inst.opMu.Unlock()
	inst.ResetRestarts()
	inst.setLoadStart(false)
	return m.supervise(inst)
}

// startForLoad starts an on-request model for a request: if it dies while
// loading it isn't restarted (the next request tries again).
func (m *Manager) startForLoad(name string) error {
	if inst := m.Get(name); inst != nil {
		m.primeBuild(inst.Conf)
	}
	inst, err := m.lockInstance(name)
	if err != nil {
		return err
	}
	defer inst.opMu.Unlock()
	inst.ResetRestarts()
	inst.setLoadStart(true)
	return m.supervise(inst)
}

// detachSupervisor removes the supervisor goroutine for inst (if any), cancels
// it, and blocks until it has fully exited. Waiting is essential: the exiting
// goroutine calls inst.Stop() on its way out (runWithRestart, ctx.Done case),
// so a caller that re-supervises without waiting would have its freshly-started
// process killed by the old goroutine's teardown — the /restart bug.
//
// The run is marked as ending before the cancel: the cancel aborts an
// in-flight health check, and that failure must find the run already ended,
// not still running until the supervisor gets to Stop (a false "unhealthy",
// or a kill with "health checks failed" left on a stopped instance).
func (m *Manager) detachSupervisor(inst *Instance) {
	m.mu.Lock()
	h := m.supervisor[inst]
	delete(m.supervisor, inst)
	m.mu.Unlock()
	if h != nil {
		inst.endRun()
		h.cancel()
		<-h.done
	}
}

// StopInstance is an admin's stop: requests waiting for the instance to
// load fail.
func (m *Manager) StopInstance(name string) error {
	if inst := m.Get(name); inst != nil {
		m.Sched.stopped(inst, ErrStoppedByAdmin)
	}
	return m.stopInstance(name, "", "")
}

// stopInstance stops name; kind and msg are its activity feed entry
// (empty: "stopped").
func (m *Manager) stopInstance(name, kind, msg string) error {
	inst, err := m.lockInstance(name)
	if err != nil {
		return err
	}
	defer inst.opMu.Unlock()
	if kind != "" {
		inst.setStopNote(kind, msg)
	}
	m.detachSupervisor(inst)
	err = inst.Stop()
	// Its files may have left the page cache while it ran; the RAM tier
	// warms them again.
	m.Ram.Kick()
	return err
}

func (m *Manager) RestartInstance(name string) error {
	if inst := m.Get(name); inst != nil {
		m.primeBuild(inst.Conf)
	}
	inst, err := m.lockInstance(name)
	if err != nil {
		return err
	}
	defer inst.opMu.Unlock()
	m.detachSupervisor(inst)
	if err := inst.Stop(); err != nil {
		return err
	}
	inst.ResetRestarts()
	inst.setLoadStart(false)
	return m.supervise(inst)
}

func (m *Manager) AddInstance(ic config.InstanceConf) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if _, ok := m.byName[ic.Name]; ok {
		return fmt.Errorf("instance %q already exists", ic.Name)
	}
	inst := NewInstance(ic, m.Cfg)
	inst.events, inst.vram = m.Events, m.Vram
	m.instances = append(m.instances, inst)
	m.byName[ic.Name] = inst
	return nil
}

func (m *Manager) RemoveInstance(name string) {
	m.mu.Lock()
	inst := m.byName[name]
	if inst == nil {
		m.mu.Unlock()
		return
	}
	delete(m.byName, name)
	for i, in := range m.instances {
		if in.Conf.Name == name {
			m.instances = append(m.instances[:i], m.instances[i+1:]...)
			break
		}
	}
	m.mu.Unlock()
	m.Sched.forget(inst)
	inst.opMu.Lock()
	defer inst.opMu.Unlock()
	m.detachSupervisor(inst)
	_ = inst.Stop()
}

// supervisorDone is closed when inst's supervisor goroutine has ended; nil
// when it has none.
func (m *Manager) supervisorDone(inst *Instance) <-chan struct{} {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if h := m.supervisor[inst]; h != nil {
		return h.done
	}
	return nil
}

func (m *Manager) hasSupervisor(inst *Instance) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	_, ok := m.supervisor[inst]
	return ok
}

// ReconcileInstances makes the managed set match confs (an imported config):
// unchanged instances keep running untouched, removed ones are stopped,
// changed ones are replaced and restarted if they were being supervised, and
// new ones are added stopped. Everything that goes away is stopped before any
// replacement starts, so a port moving between instances can't collide.
func (m *Manager) ReconcileInstances(confs []config.InstanceConf) (added, updated, removed []string) {
	want := make(map[string]config.InstanceConf, len(confs))
	for _, ic := range confs {
		want[ic.Name] = ic
	}
	existing := map[string]bool{}
	var restart []string
	for _, inst := range m.Instances() {
		name := inst.Conf.Name
		existing[name] = true
		ic, keep := want[name]
		if keep && reflect.DeepEqual(ic, inst.Conf) {
			continue
		}
		wasSupervised := m.hasSupervisor(inst)
		m.RemoveInstance(name)
		if !keep {
			removed = append(removed, name)
			continue
		}
		updated = append(updated, name)
		if wasSupervised {
			restart = append(restart, name)
		}
	}
	for _, ic := range confs {
		if existing[ic.Name] && m.Get(ic.Name) != nil {
			continue
		}
		if err := m.AddInstance(ic); err != nil {
			log.Printf("[%s] import: %v", ic.Name, err)
			continue
		}
		if !existing[ic.Name] {
			added = append(added, ic.Name)
		}
	}
	m.mu.Lock()
	ordered := make([]*Instance, 0, len(m.instances))
	for _, ic := range confs {
		if inst := m.byName[ic.Name]; inst != nil {
			ordered = append(ordered, inst)
		}
	}
	m.instances = ordered
	m.mu.Unlock()
	for _, name := range restart {
		if err := m.StartInstance(name); err != nil {
			log.Printf("[%s] import: restart failed: %v", name, err)
		}
	}
	return added, updated, removed
}

// supervise starts inst and hands the run to a supervisor goroutine that
// restarts it after crashes. The first start is synchronous so the caller gets
// its error (bad binary, fork failure) instead of a silent no-op. It must be
// called with inst.opMu held.
func (m *Manager) supervise(inst *Instance) error {
	// Ensure any prior supervisor goroutine has fully exited before we spawn a
	// new one, so its teardown can't kill the process we're about to start.
	m.detachSupervisor(inst)

	m.mu.RLock()
	closing := m.closing
	m.mu.RUnlock()
	if closing {
		return ErrShuttingDown
	}

	p, err := inst.Start()
	if err != nil {
		log.Printf("[%s] failed to start: %v", inst.Conf.Name, err)
		inst.markStartFailed(err)
		return err
	}

	ctx, cancel := context.WithCancel(context.Background())
	handle := &supervisorHandle{cancel: cancel, done: make(chan struct{})}

	// Register and wg.Add under the same lock Shutdown takes to set closing,
	// so a supervisor is either counted by Shutdown's wg.Wait or never runs.
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		cancel()
		_ = inst.Stop()
		return ErrShuttingDown
	}
	m.supervisor[inst] = handle
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer close(handle.done)
		m.runWithRestart(inst, ctx, p)
		m.mu.Lock()
		if m.supervisor[inst] == handle {
			delete(m.supervisor, inst)
		}
		m.mu.Unlock()
	}()
	return nil
}

func (m *Manager) isManaged(inst *Instance) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.byName[inst.Conf.Name] == inst
}

// runWithRestart supervises run p and every restart after it. p is nil when the
// previous start attempt failed; that counts as a crash, so a binary that is
// briefly missing (mid-rebuild) is retried within the restart budget.
func (m *Manager) runWithRestart(inst *Instance, ctx context.Context, p *proc) {
	for {
		if p != nil {
			healthDone := make(chan struct{})
			go func() {
				defer close(healthDone)
				m.healthCheckLoop(inst, ctx, p)
			}()

			select {
			case <-p.exited:
				<-healthDone
			case <-ctx.Done():
				if h := testHealthHooks.Load(); h != nil && h.stopping != nil {
					h.stopping(inst, healthDone)
				}
				_ = inst.Stop()
				<-healthDone
				return
			case <-m.stopCh:
				if h := testHealthHooks.Load(); h != nil && h.stopping != nil {
					h.stopping(inst, healthDone)
				}
				_ = inst.Stop()
				<-healthDone
				return
			}

			if inst.State() != StateCrashed {
				return
			}
			if inst.noRetry() {
				// Stays crashed: out of VRAM can't fit until VRAM is freed,
				// and a model loading on request is retried by the next request.
				if !inst.OutOfMemory() {
					log.Printf("[%s] crashed while loading on request; not restarting (the next request tries again)", inst.Conf.Name)
				}
				return
			}

			// A run that lasted past the stable window is a fresh, likely-transient
			// failure rather than a crash-loop — clear the accumulated restart budget
			// so it can recover indefinitely. Fast, repeated crashes (uptime below the
			// window) keep their count and still trip MaxRestarts below.
			if time.Since(p.startedAt) >= restartStableWindow {
				inst.ResetRestarts()
			}
		}

		inst.IncrementRestarts()
		count := inst.RestartCount()
		sp := m.Cfg.SupervisorParams()
		if sp.MaxRestarts > 0 && count > sp.MaxRestarts {
			log.Printf("[%s] reached max restarts (%d), giving up", inst.Conf.Name, sp.MaxRestarts)
			inst.events.Add(evGaveUp, inst.Conf.Name, fmt.Sprintf("gave up after %d restarts in a row", sp.MaxRestarts))
			return
		}

		if !inst.transition(nil, StateCrashed, StateRestarting) {
			return
		}
		log.Printf("[%s] restarting in %s (restart %d)", inst.Conf.Name, sp.RestartDelay, count)
		inst.events.Add(EvRestart, inst.Conf.Name, fmt.Sprintf("restarting in %s (restart %d)", sp.RestartDelay, count))

		select {
		case <-time.After(sp.RestartDelay):
		case <-ctx.Done():
			inst.transition(nil, StateRestarting, StateStopped)
			return
		case <-m.stopCh:
			inst.transition(nil, StateRestarting, StateStopped)
			return
		}
		if ctx.Err() != nil || !m.isManaged(inst) {
			inst.transition(nil, StateRestarting, StateStopped)
			return
		}

		var err error
		if p, err = inst.Start(); err != nil {
			log.Printf("[%s] failed to start: %v", inst.Conf.Name, err)
			inst.markStartFailed(err)
			p = nil
		}
	}
}

// StartingPollInterval caps the health-check period while an instance is still
// loading, so it is marked running soon after it becomes ready instead of up to
// a full health_check_interval later. Var so tests can shorten it.
var StartingPollInterval = 2 * time.Second

func nextHealthDelay(interval time.Duration, state InstanceState) time.Duration {
	if interval <= 0 {
		interval = 30 * time.Second
	}
	if state == StateStarting && interval > StartingPollInterval {
		return StartingPollInterval
	}
	return interval
}

// healthHooks are test seams for the race between a health check and a
// stop (testHealthHooks, nil outside tests). A nil field is skipped.
type healthHooks struct {
	// check answers a check in place of the HTTP request.
	check func(ctx context.Context, inst *Instance, state InstanceState) bool
	// apply runs after the loop's own staleness checks, just before it
	// applies a result; ended is the run's done channel.
	apply func(inst *Instance, ended <-chan struct{})
	// stopping runs when a supervisor is told to stop its run, before it
	// calls Stop; healthDone closes once the run's health loop has returned.
	stopping func(inst *Instance, healthDone <-chan struct{})
}

var testHealthHooks atomic.Pointer[healthHooks]

// healthCheckLoop watches one run. Failed checks only count once the instance
// has been healthy: while it is still starting, llama-server legitimately
// answers 503 (loading) or isn't listening yet (-hf download), however long
// that takes.
func (m *Manager) healthCheckLoop(inst *Instance, ctx context.Context, p *proc) {
	// checkCtx aborts an in-flight check as soon as the run ends, so the
	// supervisor's wait for this loop never stalls on health_check_timeout.
	checkCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-p.done:
			cancel()
		case <-checkCtx.Done():
		}
	}()

	timer := time.NewTimer(nextHealthDelay(m.Cfg.SupervisorParams().HealthInterval, StateStarting))
	defer timer.Stop()

	failures := 0
	for {
		select {
		case <-timer.C:
		case <-p.done:
			return
		case <-ctx.Done():
			return
		}

		sp := m.Cfg.SupervisorParams()
		unhealthyAfter := sp.UnhealthyAfter
		killEnabled := unhealthyAfter > 0
		state := inst.State()
		if state == StateStarting || state == StateRunning || state == StateUnhealthy {
			hooks := testHealthHooks.Load()
			var healthy bool
			if hooks != nil && hooks.check != nil {
				healthy = hooks.check(checkCtx, inst, state)
			} else {
				healthy = inst.CheckHealth(checkCtx)
			}
			// An aborted check failed because the run is ending (stopped,
			// restarted, removed or exited): it says nothing about health.
			// A stop that begins from here on is caught under the instance
			// lock: transition and killProcess drop results for an ended run.
			if checkCtx.Err() != nil {
				return
			}
			select {
			case <-p.done:
				return
			default:
			}
			if hooks != nil && hooks.apply != nil {
				hooks.apply(inst, p.done)
			}
			if healthy {
				failures = 0
				ready := false
				if state != StateRunning && inst.transitionThen(p, state, StateRunning, func() {
					if state == StateUnhealthy {
						inst.events.Add(EvReady, inst.Conf.Name, "answering its health checks again")
						return
					}
					ready = true
					// A model loaded on request gets the scheduler's entry instead.
					if !inst.readyLoadedLocked() {
						inst.events.Add(EvReady, inst.Conf.Name, "ready")
					}
				}) {
					log.Printf("[%s] health check passed, marked running", inst.Conf.Name)
					if ready {
						m.Vram.recordReady(inst, p, time.Now())
						if f := m.OnReady; f != nil {
							go f(inst)
						}
					}
				}
			} else if state != StateStarting {
				failures++
				if state == StateRunning && inst.transitionThen(p, StateRunning, StateUnhealthy, func() {
					inst.events.Add(evUnhealthy, inst.Conf.Name, "health check failed")
				}) {
					if killEnabled {
						log.Printf("[%s] health check failed (%d/%d), demoting to unhealthy", inst.Conf.Name, failures, unhealthyAfter)
					} else {
						log.Printf("[%s] health check failed, demoting to unhealthy", inst.Conf.Name)
					}
				}
				if killEnabled && failures >= unhealthyAfter {
					inst.killProcess(p, fmt.Sprintf("health checks failed %d times in a row", failures))
					return
				}
			}
		}
		timer.Reset(nextHealthDelay(sp.HealthInterval, inst.State()))
	}
}

func (m *Manager) Shutdown() {
	m.mu.Lock()
	if m.closing {
		m.mu.Unlock()
		return
	}
	m.closing = true
	close(m.stopCh)
	insts := make([]*Instance, len(m.instances))
	copy(insts, m.instances)
	m.mu.Unlock()
	m.Sched.shutdown()
	log.Println("shutting down all instances...")
	var stops sync.WaitGroup
	for _, inst := range insts {
		stops.Add(1)
		go func() {
			defer stops.Done()
			_ = inst.Stop()
		}()
	}
	stops.Wait()
	m.wg.Wait()
	m.Sched.wait()
	m.Ram.stop()
	log.Println("all instances stopped")
}
