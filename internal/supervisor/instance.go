package supervisor

import (
	"bufio"
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/logring"
	"github.com/tokenetic-ai/ai-hub/internal/modelcheck"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

type InstanceState string

const (
	StateStopped    InstanceState = "stopped"
	StateStarting   InstanceState = "starting"
	StateRunning    InstanceState = "running"
	StateUnhealthy  InstanceState = "unhealthy"
	StateCrashed    InstanceState = "crashed"
	StateRestarting InstanceState = "restarting"
)

const logBufferSize = 2000

// outputWaitDelay bounds how long Wait keeps reading output after the process
// has exited, in case a grandchild still holds the pipes open.
var outputWaitDelay = 5 * time.Second

// stopGrace is how long Stop waits after SIGTERM before escalating to SIGKILL;
// stopWait bounds the wait for the process to be reaped after SIGKILL. Vars so
// tests can shorten them.
var (
	stopGrace = 10 * time.Second
	stopWait  = 10 * time.Second
)

// testHookAfterWait, when set, runs in the exit goroutine after the process has
// been reaped but before the instance state is updated. Tests use it to widen
// the teardown window that a large model's slow exit opens in production, or
// to keep a stopped run current (inst.proc) until something has happened.
var testHookAfterWait atomic.Pointer[func(inst *Instance)]

// proc is one run of the child process. Every goroutine tied to a run (exit
// watcher, health loop) holds its own *proc and only mutates instance state
// while inst.proc still points at it, so a previous run can never clobber the
// next one.
type proc struct {
	cmd        *exec.Cmd
	host       string // address the manager uses to reach this run's server
	startedAt  time.Time
	done       chan struct{} // closed when the run ends: stopped or exited
	exited     chan struct{} // closed once the process has been reaped
	doneClosed bool          // guarded by Instance.mu
	termSent   bool          // guarded by Instance.mu
	spec       launchSpec    // what was exec'd, for the VRAM record
	// freeAtStart is each GPU's free VRAM when it started, for an
	// out-of-memory message.
	freeAtStart map[int]int64
}

type Instance struct {
	Conf config.InstanceConf
	Cfg  *config.Config
	// label is the chat's name for the model once a label-only edit changed
	// it without a restart; nil means Conf.Label. (Conf is copied without the
	// lock in many places, so it stays as the instance was made.)
	label atomic.Pointer[string]
	// Remote is set for a model on another server (remote.go); nil for
	// every instance of a Manager.
	Remote *Remote

	// opMu serializes lifecycle operations (start/stop/restart/remove) coming
	// from callers. Supervisor goroutines never take it, so a caller may hold
	// it while waiting for a supervisor to exit.
	opMu sync.Mutex

	Mu           sync.Mutex
	RawState     InstanceState
	proc         *proc
	RawStartedAt time.Time
	restartCount int
	lastError    string
	logs         *logring.RingBuffer
	// events is the dashboard's activity feed; nil outside a Manager.
	events *EventLog
	// vram estimates and records VRAM; nil outside a Manager.
	vram *vramState
	// This run's log said it ran out of VRAM (oomLine) or that its -ngl/-c
	// don't fit free memory (memWarn); outOfMemory is set when it then
	// exited while starting, which isn't retried.
	oomLine     string
	memWarn     string
	outOfMemory bool
	// changed is closed and replaced on every state change, so a waiter can
	// select on it (stateAndChanged) instead of polling.
	changed chan struct{}
	// stopKind and stopMsg are the activity feed's entry for the next stop
	// (an idle unload, an eviction); empty means "stopped".
	stopKind, stopMsg string
	// loadStart: this run was started by a request (load on request). If it
	// dies while starting (diedStarting) it isn't restarted; the next
	// request tries again.
	loadStart    bool
	diedStarting bool
	// launchWarn is what the last launch couldn't do as configured (a load
	// mode the build doesn't have).
	launchWarn string
	// warm is an image model's warm-up picture (health_image.go).
	warm imageWarmup
	// RawProps is the last /props answer (hostinfo.go).
	RawProps atomic.Pointer[propsEntry]
}

func NewInstance(conf config.InstanceConf, cfg *config.Config) *Instance {
	return &Instance{
		Conf:     conf,
		Cfg:      cfg,
		RawState: StateStopped,
		logs:     logring.NewRingBuffer(logBufferSize),
		changed:  make(chan struct{}),
	}
}

// Label is what the chat calls this model: its label, or "" for its name.
func (inst *Instance) Label() string {
	if l := inst.label.Load(); l != nil {
		return *l
	}
	return inst.Conf.Label
}

// SetLabel renames the model in the chat without restarting it.
func (inst *Instance) SetLabel(l string) { inst.label.Store(&l) }

// notifyLocked wakes everyone waiting for a state change. inst.mu is held.
func (inst *Instance) notifyLocked() {
	if inst.changed != nil {
		close(inst.changed)
	}
	inst.changed = make(chan struct{})
}

// stateAndChanged is the state now and a channel closed at the next change.
func (inst *Instance) stateAndChanged() (InstanceState, <-chan struct{}) {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	if inst.changed == nil {
		inst.changed = make(chan struct{})
	}
	return inst.RawState, inst.changed
}

// setStopNote makes the next stop's activity entry kind/msg instead of
// "stopped".
func (inst *Instance) setStopNote(kind, msg string) {
	inst.Mu.Lock()
	inst.stopKind, inst.stopMsg = kind, msg
	inst.Mu.Unlock()
}

// setLoadStart marks the next runs as started by a request (or not).
func (inst *Instance) setLoadStart(on bool) {
	inst.Mu.Lock()
	inst.loadStart = on
	inst.Mu.Unlock()
}

// noRetry reports whether the run that just crashed must not be restarted:
// it ran out of VRAM starting, or it was loading on request.
func (inst *Instance) noRetry() bool {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	return inst.outOfMemory || (inst.loadStart && inst.diedStarting)
}

// readyLoadedLocked is called when a run first answers its health check: a
// model loaded on request is from then on restarted after crashes like any
// other. It reports whether the run was started by a request. inst.mu is held.
func (inst *Instance) readyLoadedLocked() bool {
	was := inst.loadStart
	inst.loadStart = false
	return was
}

type InstanceStatus struct {
	Name string `json:"name"`
	// Label is the name the chat shows (the instance's label, or "").
	Label        string        `json:"label,omitempty"`
	Model        string        `json:"model"`
	Port         int           `json:"port"`
	GPUIDs       []int         `json:"gpu_ids"`
	State        InstanceState `json:"state"`
	Uptime       string        `json:"uptime"`
	UptimeSec    float64       `json:"uptime_sec"`
	RestartCount int           `json:"restart_count"`
	LastError    string        `json:"last_error,omitempty"`
	// OutOfMemory: the last start ran out of VRAM and wasn't retried.
	OutOfMemory bool `json:"oom,omitempty"`
	// VRAM is filled in by the web layer for admins.
	VRAM *instVRAM `json:"vram,omitempty"`
	// Check is what the capability check found (filled in by the web layer
	// for admins).
	Check *CheckStatus `json:"check,omitempty"`
	// Role is "image_reader" for the instance image_recognition runs,
	// "image_gen" for image_generation's and "tts" for text_to_speech's.
	Role string `json:"role,omitempty"`

	// Load on request (filled in by Manager.Status). Load is always,
	// on_demand or manual. Usable: a request would be served now or after a
	// load. Inflight and Waiting count requests using it and waiting for it.
	Load     string `json:"load"`
	Usable   bool   `json:"usable"`
	Inflight int    `json:"inflight"`
	Waiting  int    `json:"waiting"`
	// IdleForSec: a running on-request model with no request; UnloadInSec:
	// when the idle unloader will stop it (absent when it won't).
	IdleForSec  *int64 `json:"idle_for_sec,omitempty"`
	UnloadInSec *int64 `json:"unload_in_sec,omitempty"`
	// While a load runs or waits: its phase (queued, measuring, waiting,
	// making_room, loading), what it does in words, and the seconds left by
	// its usual load time (absent when unknown).
	LoadPhase     string `json:"load_phase,omitempty"`
	LoadText      string `json:"load_text,omitempty"`
	LoadingETASec *int64 `json:"loading_eta_sec,omitempty"`
	// LoadSec is how long an on-request model's loads usually take, for
	// "loads when you send (about 25 s)"; absent when unknown.
	LoadSec *int64 `json:"load_sec,omitempty"`
	// Warming: the load running is a warm-up or a home model's preload that
	// no request waits for yet. Preload marks a home model.
	Warming bool `json:"warming,omitempty"`
	Preload bool `json:"preload,omitempty"`
	// Warnings about its launch (a removed flag, a load mode its build
	// lacks); admins only.
	Warnings []string `json:"warnings,omitempty"`
	// RAMPct is how much of its model files the RAM tier holds in the page
	// cache, absent when the tier doesn't track it.
	RAMPct *int `json:"ram_pct,omitempty"`
}

func (inst *Instance) Status() InstanceStatus {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()

	s := InstanceStatus{
		Name:         inst.Conf.Name,
		Label:        inst.Label(),
		Model:        inst.Conf.Model,
		Port:         inst.Conf.Port,
		GPUIDs:       inst.Conf.GPUIDs,
		State:        inst.RawState,
		RestartCount: inst.restartCount,
		LastError:    inst.lastError,
		OutOfMemory:  inst.outOfMemory,
		Role:         inst.Conf.Role,
	}

	if inst.RawState == StateRunning || inst.RawState == StateStarting {
		d := time.Since(inst.RawStartedAt)
		s.UptimeSec = d.Seconds()
		s.Uptime = textx.FormatDuration(d)
	}

	return s
}

func (inst *Instance) State() InstanceState {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	return inst.RawState
}

// StartedAt is when the current run started; zero when it never did.
func (inst *Instance) StartedAt() time.Time {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	return inst.RawStartedAt
}

// pgid is the current run's process group (its leader's pid), 0 without one.
func (inst *Instance) pgid() int {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	if inst.proc == nil {
		return 0
	}
	return inst.proc.cmd.Process.Pid
}

// launchWarning is what the last launch couldn't do as configured.
func (inst *Instance) launchWarning() string {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	return inst.launchWarn
}

// memWarning is llama-server's warning that this run's -ngl/-c don't fit the
// free VRAM (it loads anyway).
func (inst *Instance) memWarning() string {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	return inst.memWarn
}

// OutOfMemory reports whether the last run died starting with an
// out-of-memory line in its log; retrying can't help until VRAM is freed.
func (inst *Instance) OutOfMemory() bool {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	return inst.outOfMemory
}

func (inst *Instance) Logs() []string {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	return inst.logs.Lines()
}

func (inst *Instance) Start() (*proc, error) {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()

	if inst.proc != nil {
		return nil, fmt.Errorf("instance %q: previous process (pid %d) has not exited yet", inst.Conf.Name, inst.proc.cmd.Process.Pid)
	}
	if inst.RawState == StateRunning || inst.RawState == StateStarting {
		return nil, fmt.Errorf("instance %q is already %s", inst.Conf.Name, inst.RawState)
	}

	spec, err := BuildLaunch(inst.Conf, inst.Cfg)
	if err != nil {
		return nil, err
	}
	inst.launchWarn = strings.Join(spec.warnings, "; ")
	for _, w := range spec.warnings {
		log.Printf("[%s] %s", inst.Conf.Name, w)
		inst.logs.Add("[ai-hub] " + w)
	}
	cmd := exec.Command(spec.bin, spec.Args...)
	if len(spec.Env) > 0 {
		cmd.Env = append(cmd.Environ(), spec.Env...)
	}

	// One writer for both streams: os/exec then gives the child a single pipe,
	// so the log keeps the order the server wrote in. Wait waits for the copy
	// to finish, so the last lines (usually the crash reason) are kept, and
	// WaitDelay stops a grandchild that inherited the pipe from stalling exit
	// detection after the server itself is gone.
	output := &logring.LineWriter{Add: inst.AddLog}
	cmd.Stdout = output
	cmd.Stderr = output
	cmd.WaitDelay = outputWaitDelay
	procgroup.SetProcAttrs(cmd)

	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("starting process: %w", err)
	}

	p := &proc{cmd: cmd, host: connectHost(spec.host), startedAt: time.Now(), done: make(chan struct{}), exited: make(chan struct{}),
		spec: spec, freeAtStart: inst.vram.freeSnapshot()}
	inst.proc = p
	inst.RawState = StateStarting
	inst.RawStartedAt = p.startedAt
	inst.lastError = ""
	inst.oomLine, inst.memWarn, inst.outOfMemory, inst.diedStarting = "", "", false, false
	inst.stopKind, inst.stopMsg = "", ""
	inst.notifyLocked()

	if len(spec.Env) > 0 {
		log.Printf("[%s] process started (pid %d) on port %d, gpus %v (%s)",
			inst.Conf.Name, cmd.Process.Pid, inst.Conf.Port, inst.Conf.GPUIDs, strings.Join(spec.Env, " "))
	} else {
		log.Printf("[%s] process started (pid %d) on port %d (metal)",
			inst.Conf.Name, cmd.Process.Pid, inst.Conf.Port)
	}

	go func() {
		err := cmd.Wait()
		// Reap anything the server left behind in its process group (children
		// of a wrapper script) so nothing keeps holding the port or VRAM.
		procgroup.KillGroup(cmd.Process)
		output.Flush()
		if h := testHookAfterWait.Load(); h != nil {
			(*h)(inst)
		}
		// A start that died with an out-of-memory line (or --fit's warning
		// that it can't fit) gets a reason with the numbers. Worked out
		// before taking the lock: it reads the estimate.
		inst.Mu.Lock()
		oomLine := ""
		if inst.proc == p && inst.RawState == StateStarting {
			oomLine = inst.oomLine
			if oomLine == "" {
				oomLine = inst.memWarn
			}
		}
		inst.Mu.Unlock()
		oomMsg := ""
		if oomLine != "" {
			oomMsg = inst.vram.oomMessage(inst.Conf, oomLine, p.freeAtStart)
		}
		inst.Mu.Lock()
		if inst.proc == p {
			if inst.RawState != StateStopped {
				starting := inst.RawState == StateStarting
				inst.RawState = StateCrashed
				inst.diedStarting = starting
				if starting && oomMsg != "" {
					inst.lastError = oomMsg
					inst.outOfMemory = true
					log.Printf("[%s] process exited: %s (log: %s); not restarting", inst.Conf.Name, oomMsg, oomLine)
					inst.events.Add(EvOOM, inst.Conf.Name, oomMsg+"; not restarted, since retrying can't help until VRAM is freed")
				} else {
					if inst.lastError == "" {
						if err != nil {
							inst.lastError = err.Error()
						} else {
							inst.lastError = "process exited unexpectedly"
						}
					}
					log.Printf("[%s] process exited: %s", inst.Conf.Name, inst.lastError)
					inst.events.Add(evCrash, inst.Conf.Name, "exited: "+inst.lastError)
				}
			}
			inst.endRunLocked(p)
			inst.proc = nil
			inst.notifyLocked()
		}
		inst.Mu.Unlock()
		inst.vram.runEnded(inst.Conf.Name)
		close(p.exited)
	}()

	return p, nil
}

// markStartFailed records a failed start attempt. It leaves the state alone if
// a process still exists (the previous run is still exiting).
func (inst *Instance) markStartFailed(err error) {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	if inst.proc != nil {
		return
	}
	inst.RawState = StateCrashed
	inst.diedStarting = true
	inst.lastError = "start failed: " + err.Error()
	inst.events.Add(evStartFailed, inst.Conf.Name, inst.lastError)
	inst.notifyLocked()
}

func (inst *Instance) endRunLocked(p *proc) {
	if !p.doneClosed {
		p.doneClosed = true
		close(p.done)
	}
}

// endRun marks the current run as ending. A stop must do this before it
// cancels the supervisor: that cancel aborts an in-flight health check,
// which then reads as failed, and the health loop drops results only for a
// run already marked (transition, killProcess). Stop marks first too.
func (inst *Instance) endRun() {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	if inst.proc != nil {
		inst.endRunLocked(inst.proc)
	}
}

// Stop marks the instance stopped and shuts the current process down: SIGTERM
// to its process group, then SIGKILL after stopGrace. It returns only once the
// process has been reaped, so a Start issued after Stop returns can never
// overlap the old process.
func (inst *Instance) Stop() error {
	inst.Mu.Lock()
	wasUp := inst.RawState == StateRunning || inst.RawState == StateUnhealthy || inst.RawState == StateStarting
	changed := inst.RawState != StateStopped
	inst.RawState = StateStopped
	p := inst.proc
	if p != nil && wasUp {
		kind, msg := inst.stopKind, inst.stopMsg
		if kind == "" {
			kind, msg = EvStopped, "stopped"
		}
		inst.events.Add(kind, inst.Conf.Name, msg)
	}
	inst.stopKind, inst.stopMsg = "", ""
	if changed {
		inst.notifyLocked()
	}
	if p != nil {
		inst.endRunLocked(p)
		if !p.termSent {
			p.termSent = true
			log.Printf("[%s] stopping process (pid %d)", inst.Conf.Name, p.cmd.Process.Pid)
			procgroup.TerminateGroup(p.cmd.Process)
		}
	}
	inst.Mu.Unlock()

	if p == nil {
		return nil
	}
	select {
	case <-p.exited:
		return nil
	case <-time.After(stopGrace):
	}
	log.Printf("[%s] pid %d still running %s after SIGTERM, sending SIGKILL", inst.Conf.Name, p.cmd.Process.Pid, stopGrace)
	procgroup.KillGroup(p.cmd.Process)
	select {
	case <-p.exited:
		return nil
	case <-time.After(stopWait):
		return fmt.Errorf("instance %q: process (pid %d) did not exit within %s of SIGKILL", inst.Conf.Name, p.cmd.Process.Pid, stopWait)
	}
}

// transition moves the instance from one state to another only if it is still
// in `from` and p is still its current run (nil meaning "no process") and
// hasn't begun to end (Stop, endRun). It reports whether the change happened,
// so callers acting on an earlier reading can never overwrite a state set
// concurrently by Stop or the exit watcher.
func (inst *Instance) transition(p *proc, from, to InstanceState) bool {
	return inst.transitionThen(p, from, to, nil)
}

// transitionThen is transition that also runs then (if not nil) under the
// same lock when the change happens, so the activity feed entry it writes
// can't land after a concurrent Stop's "stopped".
func (inst *Instance) transitionThen(p *proc, from, to InstanceState, then func()) bool {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	if inst.proc != p || inst.RawState != from || (p != nil && p.doneClosed) {
		return false
	}
	inst.RawState = to
	inst.notifyLocked()
	if then != nil {
		then()
	}
	return true
}

func (inst *Instance) IncrementRestarts() {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	inst.restartCount++
}

func (inst *Instance) RestartCount() int {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	return inst.restartCount
}

func (inst *Instance) ResetRestarts() {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	inst.restartCount = 0
}

func (inst *Instance) AddLog(line string) {
	inst.Mu.Lock()
	inst.logs.Add(line)
	if inst.RawState == StateStarting {
		switch memLogLine(line) {
		case "oom":
			if inst.oomLine == "" {
				inst.oomLine = line
			}
		case "fit":
			if inst.memWarn == "" {
				inst.memWarn = line
			}
		}
	}
	inst.Mu.Unlock()
}

// connectHost turns a --host bind address into one the manager can dial.
func connectHost(bind string) string {
	if bind == "" || bind == "0.0.0.0" || bind == "::" {
		return "127.0.0.1"
	}
	return bind
}

// BaseURL is where the manager reaches this instance's llama-server. A running
// process is reached at the host it was started with, so changing the host
// setting only takes effect on the next start instead of pointing health
// checks at an address the running server isn't listening on.
func (inst *Instance) BaseURL() string {
	if inst.Remote != nil {
		return inst.Remote.Base
	}
	inst.Mu.Lock()
	host := ""
	if inst.proc != nil {
		host = inst.proc.host
	}
	inst.Mu.Unlock()
	if host == "" {
		inst.Cfg.Mu.RLock()
		host = connectHost(inst.Cfg.Host)
		inst.Cfg.Mu.RUnlock()
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(inst.Conf.Port))
}

func (inst *Instance) CheckHealth(ctx context.Context) bool {
	inst.Cfg.Mu.RLock()
	timeout := inst.Cfg.HealthCheckTimeout.Duration
	inst.Cfg.Mu.RUnlock()
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	if inst.Conf.Role == config.RoleImageGen {
		return inst.imageReady(ctx, client)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, inst.BaseURL()+"/health", nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// killProcess is called by the health-check loop when an instance is wedged.
// It SIGKILLs the running process without touching state; the exit goroutine
// in Start() will flip the state to Crashed, which the supervisor's restart
// loop picks up like any other crash. A run that is being stopped is left to
// the stop: it is still inst.proc until reaped, but its reason isn't this.
func (inst *Instance) killProcess(p *proc, reason string) bool {
	inst.Mu.Lock()
	defer inst.Mu.Unlock()
	if inst.proc != p || p.doneClosed {
		return false
	}
	inst.lastError = reason
	log.Printf("[%s] killing process (pid %d): %s", inst.Conf.Name, p.cmd.Process.Pid, reason)
	inst.events.Add(evKilled, inst.Conf.Name, "killed: "+reason)
	procgroup.KillGroup(p.cmd.Process)
	return true
}

type InstanceMetrics struct {
	PromptTokensSec    float64 `json:"prompt_tokens_sec"`
	PredictedTokensSec float64 `json:"predicted_tokens_sec"`
	PromptTokensTotal  float64 `json:"prompt_tokens_total"`
	PredictedTotal     float64 `json:"predicted_total"`
	KVCacheUsage       float64 `json:"kv_cache_usage"`
	RequestsProcessing float64 `json:"requests_processing"`
	RequestsDeferred   float64 `json:"requests_deferred"`
}

func (inst *Instance) FetchMetrics() *InstanceMetrics {
	if inst.State() != StateRunning || inst.Conf.Role == config.RoleImageGen || inst.Conf.Role == config.RoleSpeech {
		return nil
	}
	url := inst.BaseURL() + "/metrics"
	client := &http.Client{Timeout: 3 * time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil
	}
	m := &InstanceMetrics{}
	scanner := bufio.NewScanner(resp.Body)
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) == 0 || line[0] == '#' {
			continue
		}
		parts := strings.Fields(line)
		if len(parts) < 2 {
			continue
		}
		val, err := strconv.ParseFloat(parts[len(parts)-1], 64)
		if err != nil {
			continue
		}
		key := parts[0]
		if idx := strings.IndexByte(key, '{'); idx >= 0 {
			key = key[:idx]
		}
		switch key {
		case "llamacpp:prompt_tokens_seconds":
			m.PromptTokensSec = val
		case "llamacpp:predicted_tokens_seconds":
			m.PredictedTokensSec = val
		case "llamacpp:prompt_tokens_total":
			m.PromptTokensTotal = val
		case "llamacpp:tokens_predicted_total":
			m.PredictedTotal = val
		case "llamacpp:kv_cache_usage_ratio":
			m.KVCacheUsage = val
		case "llamacpp:requests_processing":
			m.RequestsProcessing = val
		case "llamacpp:requests_deferred":
			m.RequestsDeferred = val
		}
	}
	return m
}

func intsToStrings(ids []int) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = strconv.Itoa(id)
	}
	return out
}

// UpstreamTimeout is how long a request waits for llama-server to start
// answering (a non-streamed reply starts only when it is done): the
// instance's own --timeout from its extra_args when that is longer, else
// chatTimeout.
func (inst *Instance) UpstreamTimeout() time.Duration {
	extra := inst.Conf.ExtraArgs
	var args []string
	if extra != nil {
		args = *extra
	} else if inst.Cfg != nil {
		inst.Cfg.Mu.RLock()
		args = append(args, inst.Cfg.ExtraArgs...)
		inst.Cfg.Mu.RUnlock()
	}
	d := ChatTimeout
	for i, a := range args {
		v, ok := strings.CutPrefix(a, "--timeout=")
		if !ok && (a == "--timeout" || a == "-to") && i+1 < len(args) {
			v, ok = args[i+1], true
		}
		if n, err := strconv.Atoi(v); ok && err == nil && time.Duration(n)*time.Second > d {
			d = time.Duration(n) * time.Second
		}
	}
	return d
}

const ChatTimeout = 10 * time.Minute

// CheckStatus is a model's capability check (modelcheck) for the UI: the
// result for its current configuration, whether one is running now, and why
// the last try didn't finish.
type CheckStatus struct {
	Result   *modelcheck.Result `json:"result,omitempty"`
	Checking bool               `json:"checking,omitempty"`
	Error    string             `json:"error,omitempty"`
}
