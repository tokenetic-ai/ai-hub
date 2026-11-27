package supervisor

import (
	"context"
	"errors"
	"fmt"
	"log"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// Load on request: a chat model set to load: on_demand is started when a
// request needs it (making room on its GPUs by unloading idle on-request
// models, least recently used first), the request is held until it is ready,
// and it is unloaded again after it has been idle for a while. With
// on_demand.enabled off, everything behaves as before: such a model is a
// manual one.

// ---- the scheduler ----

// Vars so tests can shorten them.
var (
	// IdleCheckEvery is how often idle on-request models are looked at.
	IdleCheckEvery = 15 * time.Second
	// RoomPoll and roomWait: after unloading, how often and how long to
	// look for the freed VRAM before starting anyway.
	RoomPoll = 250 * time.Millisecond
	RoomWait = 15 * time.Second
	// UseTick refreshes a waiting request's progress and is the safety net
	// for a wake-up that never came.
	UseTick = time.Second
)

// Load sources besides the request sources (srcChat, srcLAN, srcInternet).
const (
	srcAdmin   = "admin"   // an admin's Make room
	SrcWarm    = "warm"    // a sleeping model picked in the chat (warm-up)
	srcPreload = "preload" // a home model loading by itself
)

// SrcPrio orders waiting loads: the chat page before LAN API requests
// before internet ones; warm-ups and home models last.
func SrcPrio(src string) int {
	switch src {
	case srcAdmin:
		return 4
	case SrcChat:
		return 3
	case SrcLAN:
		return 2
	case SrcInternet:
		return 1
	}
	return 0
}

// Kinds of load: one for requests (waits for busy models), an admin's Make
// room (unloads idle models, never waits), a warm-up or preload (unloads
// only models idle for a while, never waits, gives up quietly).
type opKind int

const (
	opRequest opKind = iota
	opAdmin
	opWarm
)

// defaultReloadCost is a model's reload cost for choosing what to unload
// when model_runs has no load time for it.
const defaultReloadCost = 30 * time.Second

// maxEvictCands caps the models tried in every combination when choosing
// the cheapest set to unload (2^12 sets).
const maxEvictCands = 12

// Load phases, as InstanceStatus.load_phase and loadStatus.Phase.
const (
	phaseQueued     = "queued"      // behind another model's load
	phaseMeasuring  = "measuring"   // finding out how much VRAM it needs
	phaseWaiting    = "waiting"     // for busy or just-loaded models to free up
	phaseMakingRoom = "making_room" // unloading idle models
	PhaseLoading    = "loading"     // started, not answering yet
)

var (
	ErrStoppedByAdmin = errors.New("stopped by an admin")
	// ErrNoWaiters ends a load that hasn't started anything when every
	// request waiting for it has gone.
	ErrNoWaiters = errors.New("nobody is waiting for it anymore")
)

// warmSkippedError: a warm-up or a home model's preload didn't load because
// it would have had to unload a busy or recently used model.
type warmSkippedError struct{ reason string }

func (e *warmSkippedError) Error() string { return e.reason }

// quietEnd reports a load end that isn't a failure anyone needs to hear of.
func quietEnd(err error) bool {
	var skip *warmSkippedError
	return errors.Is(err, ErrNoWaiters) || errors.As(err, &skip)
}

// NotUsableError: the instance can't serve and won't be loaded for the
// request (stopped and not on request, unhealthy, the switch off).
type NotUsableError struct {
	Name      string
	State     InstanceState
	LastError string
}

func (e *NotUsableError) Error() string {
	return fmt.Sprintf("%s is %s; start it to get a reply", e.Name, e.State)
}

// NoRoomError: it can't fit on its GPUs whatever is unloaded, or (Make room)
// not without unloading busy models.
type NoRoomError struct{ msg string }

func (e *NoRoomError) Error() string { return e.msg }

// LoadFailedError: the load ran but the model didn't come up.
type LoadFailedError struct{ Name, Reason string }

func (e *LoadFailedError) Error() string {
	return fmt.Sprintf("%s couldn't be loaded: %s", e.Name, e.Reason)
}

// LoadTimeoutError: the request waited on_demand.load_timeout.
type LoadTimeoutError struct {
	Name  string
	After time.Duration
}

func (e *LoadTimeoutError) Error() string {
	return fmt.Sprintf("%s wasn't ready within %s; try again in a moment", e.Name, e.After)
}

// TooManyWaitingError: on_demand.max_waiting requests already wait for it.
type TooManyWaitingError struct {
	Name string
	Max  int
}

func (e *TooManyWaitingError) Error() string {
	return fmt.Sprintf("%d requests are already waiting for %s to load; try again in a moment", e.Max, e.Name)
}

// InstanceGoneError: the instance was edited or removed while a request
// waited for it.
type InstanceGoneError struct{ Name string }

func (e *InstanceGoneError) Error() string {
	return fmt.Sprintf("%s was changed or removed while the request waited for it; send it again", e.Name)
}

// LoadStatus is what a waiting request is told while it waits.
type LoadStatus struct {
	Phase   string
	Text    string
	Elapsed time.Duration
	// ETA is the expected load time by the last loads; 0 unknown.
	ETA time.Duration
}

// VRAMOracle is what the scheduler knows about VRAM: m.vram on the server,
// a fake in tests (no rocm-smi or KFD needed).
type VRAMOracle interface {
	// need is what inst needs per GPU index in MiB; nil when unknown.
	Need(ctx context.Context, inst *Instance) map[int]int64
	// view is the GPUs; fresh reads them now, past any cache.
	View(fresh bool) FitView
	// gone reports whether none of the named instances shows in the
	// per-process VRAM use anymore.
	Gone(names []string) bool
	// loadMs is inst's usual load time, 0 when unknown.
	LoadMs(inst *Instance) int64
}

// FitView is a snapshot of the GPUs: *vramSnapshot.
type FitView interface {
	Fits(need map[int]int64, victims ...string) (*bool, map[int]int64)
	FitsReleased(need map[int]int64, victims ...string) (*bool, map[int]int64)
	Ledger() []GpuLedger
}

type vramStateOracle struct{ v *vramState }

func (o vramStateOracle) Need(ctx context.Context, inst *Instance) map[int]int64 {
	if est, _ := o.v.Estimate(ctx, inst.Conf, false); est.Known() {
		return est.Need
	}
	return nil
}

func (o vramStateOracle) View(fresh bool) FitView {
	if fresh {
		return o.v.SnapshotNow()
	}
	return o.v.Snapshot(false)
}

func (o vramStateOracle) Gone(names []string) bool {
	use, ok := o.v.Use(true)
	if !ok {
		return true
	}
	for _, n := range names {
		if len(use[n]) > 0 {
			return false
		}
	}
	return true
}

func (o vramStateOracle) LoadMs(inst *Instance) int64 {
	if o.v == nil {
		return 0
	}
	id := Identify(inst.Conf, o.v.cfg)
	if !id.Ok {
		return 0
	}
	r, _ := o.v.Run(id.Hash)
	return r.LoadAvgMs
}

// OdState is the scheduler's runtime state of one instance.
type OdState struct {
	Inflight, Waiting int
	// Joining counts the waiting requests that joined a load of this
	// instance and haven't run yet; they go first, so a load waiting for this
	// instance to be unloaded must not count them as queued behind it.
	Joining  int
	LastUsed time.Time
	// LoadedAt is when a load on request finished (keep_min counts from it).
	LoadedAt       time.Time
	LoadedOnDemand bool
	// HeldBy: a load waits for this instance to be unloaded; new requests
	// queue behind that load instead of keeping it busy (FIFO). heldAt is
	// when the hold began: requests already waiting then still get in for
	// on_demand.batch_window.
	HeldBy *LoadOp
	heldAt time.Time
	// arrivals: when each waiting request began waiting.
	arrivals map[uint64]time.Time
	// unloading: the idle unloader is stopping it.
	unloading bool
	Op        *LoadOp
	// stopGen is bumped by an admin's stop; requests that started waiting
	// before fail with stopErr.
	stopGen int
	stopErr error
	// The last load failure put in the activity feed, so a model that never
	// fits doesn't add one per request.
	failMsg string
	failAt  time.Time
	// downAt: when it was last unloaded (evicted, idle, stopped); a home
	// model reloads preload_after later at the earliest. adminStopped: an
	// admin stopped it, so a home model stays down until used or started.
	downAt       time.Time
	AdminStopped bool
	// Spare ends the background work using it (UseSpare), which gives way
	// to any request or load that comes for it.
	Spare context.CancelFunc
}

// giveWayLocked ends background work on an instance something else now
// wants.
func giveWayLocked(st *OdState) {
	if st.Spare != nil {
		st.Spare()
	}
}

// LoadOp is one load of an on-request model, shared by every request that
// waits for it (singleflight).
type LoadOp struct {
	Inst *Instance
	st   *OdState
	Src  string
	// kind: a request's load, Make room, or a warm-up/preload. Written
	// under the scheduler's mu by the op's own goroutine only.
	kind opKind
	// evictAfter: a warm-up unloads only models idle at least this long.
	evictAfter time.Duration
	Seq        uint64
	Ctx        context.Context
	Cancel     context.CancelCauseFunc
	start      time.Time
	done       chan struct{}
	err        error // set before done closes

	// Guarded by the scheduler's mu.
	phase, text string
	phaseAt     time.Time
	eta         time.Duration
	waiters     int
	// Prio is the highest srcPrio among the requests it loads for.
	Prio int
	// semCh is closed when the op is given the right to plan (semGranted).
	semCh      chan struct{}
	semGranted bool
}

// loadScheduler loads on-request models for requests (Use), unloads idle
// ones and makes room. Lock order: s.mu may be held while calling an
// Instance's or the Manager's quick getters (State, Instances, isManaged),
// never the other way round; nothing slow (a stop, a start, rocm-smi) runs
// under s.mu.
type loadScheduler struct {
	mgr *Manager
	Mem VRAMOracle

	Mu sync.Mutex
	// SemHeld lets one load at a time plan, unload and start, so two loads
	// can't count the same free VRAM; semQ are the loads waiting for it,
	// served by priority then arrival.
	SemHeld bool
	SemQ    []*LoadOp
	seq     uint64
	reqSeq  uint64
	St      map[*Instance]*OdState
	kick    chan struct{} // closed and replaced when a waiting load may go on
	closing bool
	quit    chan struct{}
	idleOn  bool
	wg      sync.WaitGroup
}

func newLoadScheduler(m *Manager) *loadScheduler {
	return &loadScheduler{mgr: m, Mem: vramStateOracle{m.Vram}, St: map[*Instance]*OdState{},
		kick: make(chan struct{}), quit: make(chan struct{})}
}

func (s *loadScheduler) StateLocked(inst *Instance) *OdState {
	st := s.St[inst]
	if st == nil {
		st = &OdState{}
		s.St[inst] = st
	}
	return st
}

func (s *loadScheduler) kickLocked() {
	close(s.kick)
	s.kick = make(chan struct{})
}

// upSinceLocked is when inst came up: its last load on request or its
// process start, whichever is later.
func upSinceLocked(inst *Instance, st *OdState) time.Time {
	t := inst.StartedAt()
	if st.LoadedAt.After(t) {
		t = st.LoadedAt
	}
	return t
}

// idleSinceLocked is when inst was last used, or came up if later.
func idleSinceLocked(inst *Instance, st *OdState) time.Time {
	t := upSinceLocked(inst, st)
	if st.LastUsed.After(t) {
		t = st.LastUsed
	}
	return t
}

// lastUse is when inst last served a request or finished loading; zero when
// it hasn't since AI Hub started.
func (s *loadScheduler) lastUse(inst *Instance) time.Time {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	st := s.St[inst]
	if st == nil {
		return time.Time{}
	}
	if st.LoadedAt.After(st.LastUsed) {
		return st.LoadedAt
	}
	return st.LastUsed
}

// usableState reports whether a request for an instance in state would be
// served, after a wait or a load if need be.
func usableState(ic config.InstanceConf, state InstanceState, p config.OnDemandParams) bool {
	if state == StateRunning {
		return true
	}
	if !p.Enabled {
		return false
	}
	switch state {
	case StateStarting, StateRestarting:
		return true
	case StateStopped, StateCrashed:
		return ic.LoadModeOrDefault() == config.LoadOnDemand
	}
	return false
}

// Usable reports whether a request for inst would be served now or after a
// load: running, or (with load on request on) starting, or an on-request
// model that isn't loaded.
func (s *loadScheduler) Usable(inst *Instance) bool {
	return usableState(inst.Conf, inst.State(), s.mgr.Cfg.OnDemandParams())
}

// Use reserves inst for one request, loading it first when it is an
// on-request model that isn't running, and waiting while it starts. Call
// release when the request is over. waited is how long the request waited
// (0 when it didn't). progress, if set, hears what it waits for. With
// on_demand off it never waits or refuses: it only counts the request.
func (s *loadScheduler) Use(ctx context.Context, inst *Instance, src string, progress func(LoadStatus)) (release func(), waited time.Duration, err error) {
	p := s.mgr.Cfg.OnDemandParams()
	begin := time.Now()
	s.Mu.Lock()
	st := s.StateLocked(inst)
	admit := func() (func(), time.Duration, error) {
		giveWayLocked(st)
		st.Inflight++
		st.LastUsed = time.Now()
		s.Mu.Unlock()
		return s.releaser(st), 0, nil
	}
	if !p.Enabled {
		return admit()
	}
	if state := inst.State(); state == StateRunning && st.HeldBy == nil && !st.unloading {
		return admit()
	}

	parent := ctx
	ctx, cancel := context.WithTimeout(ctx, p.LoadTimeout)
	defer cancel()
	tick := time.NewTicker(UseTick)
	defer tick.Stop()
	gen := st.stopGen
	var joined *LoadOp
	counted, tried := false, false
	var reqID uint64
	lastText := ""
	leave := func() {
		if counted {
			st.Waiting--
			delete(st.arrivals, reqID)
			counted = false
		}
		if joined != nil {
			joined.waiters--
			st.Joining--
			joined = nil
		}
		s.kickLocked()
	}
	for {
		var fail error
		state, changed := inst.stateAndChanged()
		switch {
		case s.closing:
			fail = ErrShuttingDown
		case !s.mgr.isManaged(inst):
			fail = &InstanceGoneError{inst.Conf.Name}
		case st.stopGen != gen:
			fail = st.stopErr
		}
		if fail == nil && joined != nil {
			select {
			case <-joined.done:
				if quietEnd(joined.err) {
					// It gave up (nobody waited, or a warm-up that didn't fit)
					// just before this request joined; start again.
					joined.waiters--
					st.Joining--
					joined = nil
				} else if joined.err != nil {
					fail = joined.err
				} else if state == StateRunning {
					// Requests that waited for this load go first, even when
					// another load already waits for it to be unloaded.
					leave()
					giveWayLocked(st)
					st.Inflight++
					st.LastUsed = time.Now()
					s.Mu.Unlock()
					return s.releaser(st), time.Since(begin), nil
				}
				if joined != nil && fail == nil {
					joined.waiters--
					st.Joining--
					joined, tried = nil, true
				}
			default:
			}
		}
		if fail == nil {
			switch {
			case state == StateRunning && admitsLocked(st, begin, p) && !st.unloading && joined == nil:
				wasWaiting := counted
				leave()
				giveWayLocked(st)
				st.Inflight++
				st.LastUsed = time.Now()
				s.Mu.Unlock()
				w := time.Duration(0)
				if wasWaiting {
					w = time.Since(begin)
				}
				return s.releaser(st), w, nil
			case state == StateRunning, state == StateStarting, state == StateRestarting:
				// Held for another load, being unloaded, loading, or up but
				// its load (joined) hasn't finished yet: wait.
			case (state == StateStopped || state == StateCrashed) && inst.Conf.LoadModeOrDefault() == config.LoadOnDemand && s.mgr.Cfg.OnDemandParams().Enabled:
				if joined == nil {
					if tried {
						fail = &LoadFailedError{inst.Conf.Name, inst.Status().LastError}
						if inst.Status().LastError == "" {
							fail = &LoadFailedError{inst.Conf.Name, "it stopped while loading"}
						}
						break
					}
					if !counted && st.Waiting >= p.MaxWaiting {
						fail = &TooManyWaitingError{inst.Conf.Name, p.MaxWaiting}
						break
					}
					if st.Op == nil {
						s.startOpLocked(inst, st, src, opRequest, 0)
					}
					joined = st.Op
					joined.waiters++
					joined.Prio = max(joined.Prio, SrcPrio(src))
					st.Joining++
				}
			default:
				is := inst.Status()
				fail = &NotUsableError{Name: is.Name, State: is.State, LastError: is.LastError}
			}
		}
		if fail == nil && !counted {
			if st.Waiting >= p.MaxWaiting {
				fail = &TooManyWaitingError{inst.Conf.Name, p.MaxWaiting}
			} else {
				giveWayLocked(st)
				st.Waiting++
				counted = true
				s.reqSeq++
				reqID = s.reqSeq
				if st.arrivals == nil {
					st.arrivals = map[uint64]time.Time{}
				}
				st.arrivals[reqID] = begin
				s.kickLocked() // the waiting count is shown and keeps it from idling out
			}
		}
		if fail != nil {
			leave()
			s.Mu.Unlock()
			return nil, 0, fail
		}
		status := s.waitStatusLocked(inst, st, state, joined)
		kick := s.kick
		var opDone <-chan struct{}
		if joined != nil {
			opDone = joined.done
		}
		s.Mu.Unlock()
		if progress != nil && status.Text != lastText {
			lastText = status.Text
			progress(status)
		}
		select {
		case <-changed:
		case <-kick:
		case <-opDone:
		case <-tick.C:
		case <-ctx.Done():
		}
		s.Mu.Lock()
		if ctx.Err() != nil {
			leave()
			s.Mu.Unlock()
			if parent.Err() != nil {
				return nil, 0, parent.Err()
			}
			return nil, 0, &LoadTimeoutError{inst.Conf.Name, p.LoadTimeout}
		}
	}
}

// admitsLocked reports whether a request that began waiting at arrived may
// use a running instance now: it isn't held for another load, or the request
// was already waiting when the hold began and the batch window is still
// open (it serves the work queued before the swap, not new work).
func admitsLocked(st *OdState, arrived time.Time, p config.OnDemandParams) bool {
	if st.HeldBy == nil {
		return true
	}
	return arrived.Before(st.heldAt) && time.Since(st.heldAt) < p.BatchWindow
}

// batchingLocked reports whether a held instance still has requests from
// before the hold to serve within the batch window.
func batchingLocked(st *OdState, p config.OnDemandParams) bool {
	if st.HeldBy == nil || time.Since(st.heldAt) >= p.BatchWindow {
		return false
	}
	for _, at := range st.arrivals {
		if at.Before(st.heldAt) {
			return true
		}
	}
	return false
}

func (s *loadScheduler) releaser(st *OdState) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			s.Mu.Lock()
			st.Inflight--
			st.LastUsed = time.Now()
			if st.Inflight == 0 {
				s.kickLocked()
			}
			s.Mu.Unlock()
		})
	}
}

// UseRunning is Use only for a model that runs now: it reserves inst for one
// request when it is running and no load or unload holds it, and never
// loads, starts or waits (an admin's eval asking for query plans: a real
// request, but it mustn't load a model behind anyone's back). ok is false
// when inst isn't running.
func (s *loadScheduler) UseRunning(inst *Instance) (func(), bool) {
	s.Mu.Lock()
	st := s.StateLocked(inst)
	if s.closing || inst.State() != StateRunning || st.HeldBy != nil || st.unloading {
		s.Mu.Unlock()
		return nil, false
	}
	giveWayLocked(st)
	st.Inflight++
	st.LastUsed = time.Now()
	s.Mu.Unlock()
	return s.releaser(st), true
}

// UseSpare is Use for background work at the lowest priority (a source's
// summary): it reserves inst only while nothing else wants it — running, no
// request in it or waiting for it, no load holding it, not being unloaded
// and not due to be (idle past its idle_unload). It never loads and never
// waits, and it leaves the idle clock alone, so background work neither
// loads a model nor keeps one loaded. The context it returns ends as soon as
// a request or a load comes for inst, so the work gives way; ok is false
// when inst isn't free now.
func (s *loadScheduler) UseSpare(ctx context.Context, inst *Instance) (context.Context, func(), bool) {
	p := s.mgr.Cfg.OnDemandParams()
	s.Mu.Lock()
	defer s.Mu.Unlock()
	st := s.StateLocked(inst)
	if s.closing || inst.State() != StateRunning || st.Inflight > 0 || st.Waiting > 0 || st.Joining > 0 || st.HeldBy != nil ||
		st.unloading || st.Op != nil || st.Spare != nil {
		return nil, nil, false
	}
	if p.Enabled && inst.Conf.LoadModeOrDefault() == config.LoadOnDemand {
		if limit := p.IdleUnloadFor(inst.Conf); limit > 0 && time.Since(idleSinceLocked(inst, st)) >= limit {
			return nil, nil, false
		}
	}
	cctx, cancel := context.WithCancel(ctx)
	st.Inflight++
	st.Spare = cancel
	var once sync.Once
	return cctx, func() {
		once.Do(func() {
			cancel()
			s.Mu.Lock()
			st.Inflight--
			st.Spare = nil
			if st.Inflight == 0 {
				s.kickLocked()
			}
			s.Mu.Unlock()
		})
	}, true
}

func secs(d time.Duration) int64 { return int64(d.Round(time.Second) / time.Second) }

// opStatusLocked is what a load is doing now.
func opStatusLocked(op *LoadOp) LoadStatus {
	ls := LoadStatus{Phase: op.phase, Text: op.text, ETA: op.eta}
	if op.phase == PhaseLoading {
		ls.Elapsed = time.Since(op.phaseAt)
		name := op.Inst.Conf.Name
		if op.eta > 0 {
			ls.Text = fmt.Sprintf("loading %s (%d s of about %d s)", name, secs(ls.Elapsed), max(1, secs(op.eta)))
		} else {
			ls.Text = fmt.Sprintf("loading %s (%d s)", name, secs(ls.Elapsed))
		}
	}
	return ls
}

// waitStatusLocked is what a request waiting for inst is told.
func (s *loadScheduler) waitStatusLocked(inst *Instance, st *OdState, state InstanceState, joined *LoadOp) LoadStatus {
	name := inst.Conf.Name
	switch {
	case joined != nil:
		return opStatusLocked(joined)
	case st.Op != nil:
		return opStatusLocked(st.Op)
	case state == StateRunning && st.HeldBy != nil:
		return LoadStatus{Phase: phaseWaiting, Text: fmt.Sprintf("waiting: %s is about to be unloaded to load %s", name, st.HeldBy.Inst.Conf.Name)}
	case state == StateRunning && st.unloading:
		return LoadStatus{Phase: phaseWaiting, Text: fmt.Sprintf("waiting: %s is being unloaded", name)}
	}
	el := time.Since(inst.StartedAt())
	return LoadStatus{Phase: PhaseLoading, Elapsed: el, Text: fmt.Sprintf("waiting for %s to finish loading (%d s)", name, secs(el))}
}

func (s *loadScheduler) startOpLocked(inst *Instance, st *OdState, src string, kind opKind, evictAfter time.Duration) *LoadOp {
	ctx, cancel := context.WithCancelCause(context.Background())
	s.seq++
	op := &LoadOp{Inst: inst, st: st, Src: src, kind: kind, evictAfter: evictAfter, Seq: s.seq, Prio: SrcPrio(src), Ctx: ctx, Cancel: cancel,
		start: time.Now(), done: make(chan struct{}), phase: phaseMeasuring, text: "checking how much VRAM " + inst.Conf.Name + " needs", phaseAt: time.Now()}
	st.Op = op
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.finish(op, s.load(op))
	}()
	return op
}

func (s *loadScheduler) setPhase(op *LoadOp, phase, text string) {
	s.Mu.Lock()
	op.phase, op.text, op.phaseAt = phase, text, time.Now()
	s.kickLocked()
	s.Mu.Unlock()
}

func (s *loadScheduler) waitersOf(op *LoadOp) int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return op.waiters
}

func causeOf(ctx context.Context) error {
	if err := context.Cause(ctx); err != nil {
		return err
	}
	return ctx.Err()
}

// Acquire takes the right to plan, unload and start. Loads waiting for it
// get it by priority (chat, LAN API, internet, warm-ups), then arrival.
func (s *loadScheduler) Acquire(op *LoadOp) error {
	s.Mu.Lock()
	if !s.SemHeld && len(s.SemQ) == 0 {
		s.SemHeld = true
		s.Mu.Unlock()
		return nil
	}
	op.semCh, op.semGranted = make(chan struct{}), false
	s.SemQ = append(s.SemQ, op)
	op.phase, op.text, op.phaseAt = phaseQueued, "waiting for another model to finish loading", time.Now()
	s.kickLocked()
	ch := op.semCh
	s.Mu.Unlock()
	select {
	case <-ch:
		return nil
	case <-op.Ctx.Done():
		s.Mu.Lock()
		granted := op.semGranted
		if !granted {
			for i, q := range s.SemQ {
				if q == op {
					s.SemQ = append(s.SemQ[:i], s.SemQ[i+1:]...)
					break
				}
			}
		}
		s.Mu.Unlock()
		if granted {
			s.ReleaseSem()
		}
		return causeOf(op.Ctx)
	}
}

// ReleaseSem hands the right on to the waiting load with the highest
// priority, the earliest first among equals.
func (s *loadScheduler) ReleaseSem() {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	best := -1
	for i, q := range s.SemQ {
		if best < 0 || q.Prio > s.SemQ[best].Prio || (q.Prio == s.SemQ[best].Prio && q.Seq < s.SemQ[best].Seq) {
			best = i
		}
	}
	if best < 0 {
		s.SemHeld = false
		return
	}
	next := s.SemQ[best]
	s.SemQ = append(s.SemQ[:best], s.SemQ[best+1:]...)
	next.semGranted = true
	close(next.semCh)
}

// load runs one load: find out what it needs, make room (waiting for busy
// models when it must), start it and wait until it answers. A model that
// runs out of VRAM starting is tried once more after every idle on-request
// model on its GPUs is unloaded.
func (s *loadScheduler) load(op *LoadOp) error {
	inst := op.Inst
	name := inst.Conf.Name
	s.setPhase(op, phaseMeasuring, "checking how much VRAM "+name+" needs")
	needCtx, cancel := context.WithTimeout(op.Ctx, VramGuardWait)
	need := s.Mem.Need(needCtx, inst)
	cancel()
	if op.Ctx.Err() != nil {
		return causeOf(op.Ctx)
	}
	oomRetry := false
	for {
		if op.kind == opRequest && s.waitersOf(op) == 0 {
			return ErrNoWaiters
		}
		if st := inst.State(); st != StateStopped && st != StateCrashed {
			// Someone started it meanwhile (an admin).
			return s.awaitReady(op)
		}
		if err := s.Acquire(op); err != nil {
			return err
		}
		plan := s.plan(op, need, oomRetry)
		if plan.skip != "" || (plan.noRoom != nil && op.kind == opWarm) {
			// A warm-up that would have to unload a busy or recently used
			// model: unless a request joined it meanwhile (it then goes on
			// as that request's load), it gives up quietly.
			s.ReleaseSem()
			if s.upgrade(op) {
				continue
			}
			if plan.skip == "" {
				return &warmSkippedError{plan.noRoom.Error()}
			}
			return &warmSkippedError{plan.skip}
		}
		if plan.noRoom != nil {
			s.ReleaseSem()
			return plan.noRoom
		}
		if len(plan.wait) > 0 {
			s.ReleaseSem()
			if err := s.awaitRoom(op, plan); err != nil {
				return err
			}
			continue
		}
		if oomRetry && len(plan.victims) == 0 {
			s.ReleaseSem()
			return &LoadFailedError{name, inst.Status().LastError}
		}
		if len(plan.victims) > 0 {
			s.evict(op, plan.victims)
		}
		if err := s.awaitFreed(op, plan.victims, need); err != nil {
			s.ReleaseSem()
			return err
		}
		eta := time.Duration(s.Mem.LoadMs(inst)) * time.Millisecond
		s.Mu.Lock()
		op.eta = eta
		s.Mu.Unlock()
		s.setPhase(op, PhaseLoading, "loading "+name)
		err := s.mgr.startForLoad(name)
		s.ReleaseSem()
		if err != nil {
			if op.Ctx.Err() != nil {
				return causeOf(op.Ctx)
			}
			if st := inst.State(); st == StateStarting || st == StateRunning {
				return s.awaitReady(op) // an admin started it meanwhile
			}
			return &LoadFailedError{name, err.Error()}
		}
		err = s.awaitReady(op)
		var lf *LoadFailedError
		if !oomRetry && errors.As(err, &lf) && inst.OutOfMemory() {
			log.Printf("[%s] out of VRAM while loading on request; unloading the idle on-request models on its GPUs and trying once more", name)
			oomRetry = true
			continue
		}
		return err
	}
}

// upgrade turns a warm-up that requests have joined into their load.
func (s *loadScheduler) upgrade(op *LoadOp) bool {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if op.kind != opWarm || op.waiters == 0 {
		return false
	}
	op.kind = opRequest
	switch op.Prio {
	case SrcPrio(SrcChat):
		op.Src = SrcChat
	case SrcPrio(SrcLAN):
		op.Src = SrcLAN
	case SrcPrio(SrcInternet):
		op.Src = SrcInternet
	}
	return true
}

// awaitReady waits until the started model answers, fails, or the load is
// cancelled.
func (s *loadScheduler) awaitReady(op *LoadOp) error {
	inst := op.Inst
	tick := time.NewTicker(UseTick)
	defer tick.Stop()
	for {
		state, changed := inst.stateAndChanged()
		var supDone <-chan struct{}
		switch state {
		case StateRunning, StateUnhealthy:
			return nil
		case StateCrashed:
			// Its supervisor may still restart it (an admin's start); once it
			// is gone, the crash is final.
			if supDone = s.mgr.supervisorDone(inst); supDone == nil {
				reason := inst.Status().LastError
				if reason == "" {
					reason = "it exited while loading"
				}
				return &LoadFailedError{inst.Conf.Name, reason}
			}
		case StateStopped:
			// A restart passes through stopped while holding opMu; once
			// that's done, stopped is final.
			inst.opMu.Lock()
			now := inst.State()
			inst.opMu.Unlock()
			if now == StateStopped {
				if op.Ctx.Err() != nil {
					return causeOf(op.Ctx)
				}
				return &LoadFailedError{inst.Conf.Name, "it was stopped while loading"}
			}
			continue
		}
		select {
		case <-changed:
		case <-supDone:
		case <-tick.C:
		case <-op.Ctx.Done():
			return causeOf(op.Ctx)
		}
	}
}

// finish ends a load: its waiters hear how it went.
func (s *loadScheduler) finish(op *LoadOp, err error) {
	inst, st := op.Inst, op.st
	name := inst.Conf.Name
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if st.Op == op {
		st.Op = nil
	}
	s.clearHoldsLocked(op, nil)
	op.err = err
	var skipped *warmSkippedError
	switch {
	case err == nil:
		st.LoadedOnDemand, st.LoadedAt = true, time.Now()
		st.AdminStopped = false
		inst.events.Add(EvLoad, name, fmt.Sprintf("loaded %s, %d s", loadForText(op.Src), max(1, secs(time.Since(op.start)))))
	case errors.As(err, &skipped):
		if op.Src == srcPreload {
			// Tried again preload_after later at the earliest.
			st.failAt = time.Now()
			log.Printf("[%s] home model not loaded: %s", name, skipped.reason)
		}
	case errors.Is(err, ErrNoWaiters), errors.Is(err, ErrShuttingDown), errors.Is(err, ErrStoppedByAdmin):
	default:
		var gone *InstanceGoneError
		if errors.As(err, &gone) {
			break
		}
		msg := err.Error()
		if msg != st.failMsg || time.Since(st.failAt) > time.Minute {
			st.failMsg, st.failAt = msg, time.Now()
			inst.events.Add(EvLoadFail, name, "couldn't load "+loadForText(op.Src)+": "+msg)
		}
		log.Printf("[%s] load on request failed: %s", name, msg)
	}
	close(op.done)
	s.kickLocked()
	// The RAM tier counts the loaded model's prompt cache now.
	s.mgr.Ram.Kick()
}

func loadForText(src string) string {
	switch src {
	case SrcChat:
		return "on request for the chat"
	case SrcLAN:
		return "on request for an API request"
	case SrcInternet:
		return "on request for an API request from the internet"
	case srcAdmin:
		return "by an admin, making room"
	case SrcWarm:
		return "ahead of use (picked in the chat)"
	case srcPreload:
		return "as a home model"
	}
	return "on request"
}

// clearHoldsLocked drops op's holds on instances not in keep.
func (s *loadScheduler) clearHoldsLocked(op *LoadOp, keep map[*Instance]bool) bool {
	changed := false
	for inst, st := range s.St {
		if st.HeldBy == op && !keep[inst] {
			st.HeldBy, st.heldAt = nil, time.Time{}
			changed = true
		}
	}
	return changed
}

// loadPlan is what a load must do to fit: unload victims now, or wait for
// the busy or just-loaded models in wait, or give up (noRoom).
type loadPlan struct {
	victims []*Instance
	wait    []*Instance
	// wake is when the first model in wait passes keep_min or ends its
	// batch window.
	wake   time.Time
	noRoom error
	// skip: a warm-up would have to unload a busy or recently used model.
	skip string
}

// plan chooses what to unload for op's model to fit, from the GPUs now.
// Only on-request models of the same kind are ever unloaded (image models
// only for image models, chat models only for chat models). Idle ones go
// first: the set that frees enough room at the lowest reload cost, then
// (waiting) busy or just-loaded ones. A warm-up only unloads models idle for
// its evictAfter and never waits. oomRetry unloads every idle on-request
// model on its GPUs whatever the numbers say.
func (s *loadScheduler) plan(op *LoadOp, need map[int]int64, oomRetry bool) loadPlan {
	target := op.Inst
	view := s.Mem.View(true)
	insts := s.mgr.Instances()
	p := s.mgr.Cfg.OnDemandParams()
	now := time.Now()
	gpus := map[int]bool{}
	for g := range need {
		gpus[g] = true
	}
	if len(gpus) == 0 {
		for _, g := range target.Conf.GPUIDs {
			gpus[g] = true
		}
	}
	shares := func(inst *Instance, on map[int]int64) bool {
		for _, g := range inst.Conf.GPUIDs {
			if _, ok := on[g]; ok {
				return true
			}
		}
		return false
	}
	onGPUs := map[int]int64{}
	for g := range gpus {
		onGPUs[g] = 0
	}
	image := target.Conf.Role == config.RoleImageGen
	sameKind := func(inst *Instance) bool { return (inst.Conf.Role == config.RoleImageGen) == image }
	// Reload costs come from model_runs, read before taking mu.
	costs := map[*Instance]time.Duration{}
	for _, inst := range insts {
		if inst != target && inst.Conf.LoadModeOrDefault() == config.LoadOnDemand && sameKind(inst) && shares(inst, onGPUs) {
			c := time.Duration(s.Mem.LoadMs(inst)) * time.Millisecond
			if c <= 0 {
				c = defaultReloadCost
			}
			costs[inst] = c
		}
	}

	s.Mu.Lock()
	defer s.Mu.Unlock()
	type cand = planCand
	var idle, busy []cand
	onDemand := map[string]bool{}
	for _, inst := range insts {
		if inst == target || inst.Conf.LoadModeOrDefault() != config.LoadOnDemand {
			continue
		}
		onDemand[inst.Conf.Name] = true
		state := inst.State()
		if !sameKind(inst) || !HoldsVRAM(state) || !shares(inst, onGPUs) {
			continue
		}
		st := s.StateLocked(inst)
		c := cand{inst: inst, st: st, idle: idleSinceLocked(inst, st), cost: costs[inst]}
		c.young = now.Sub(upSinceLocked(inst, st)) < p.KeepMin
		// Op may hold it: nobody does, op does, or a load of lower priority
		// does (the chat goes before the API).
		mine := st.HeldBy == nil || st.HeldBy == op || op.Prio > st.HeldBy.Prio
		// Requests waiting for a held model queue behind the swap, except
		// those from before the hold during the batch window.
		queued := st.Waiting == 0 || (st.HeldBy != nil && mine && !batchingLocked(st, p))
		free := (state == StateRunning || state == StateUnhealthy) && st.Op == nil && st.Inflight == 0 && st.Joining == 0 && !st.unloading && mine && queued
		if free && (!c.young || oomRetry) && (op.kind != opWarm || now.Sub(c.idle) >= op.evictAfter) {
			idle = append(idle, c)
		} else {
			busy = append(busy, c)
		}
	}
	byIdle := func(cs []cand) {
		sort.SliceStable(cs, func(i, j int) bool { return cs[i].idle.Before(cs[j].idle) })
	}
	byIdle(idle)
	byIdle(busy)
	hold := func(cs []cand) {
		keep := map[*Instance]bool{}
		changed := false
		for _, c := range cs {
			switch {
			case c.st.HeldBy == nil:
				c.st.HeldBy, c.st.heldAt, changed = op, now, true
			case c.st.HeldBy != op && op.Prio > c.st.HeldBy.Prio:
				c.st.HeldBy, changed = op, true
			}
			if c.st.HeldBy == op {
				keep[c.inst] = true
				giveWayLocked(c.st)
			}
		}
		if s.clearHoldsLocked(op, keep) || changed {
			s.kickLocked()
		}
	}
	insts2 := func(cs []cand) []*Instance {
		out := make([]*Instance, len(cs))
		for i, c := range cs {
			out[i] = c.inst
		}
		return out
	}

	if oomRetry {
		hold(idle)
		return loadPlan{victims: insts2(idle)}
	}
	names := []string{target.Conf.Name}
	fits, short := view.Fits(need, names...)
	if len(need) == 0 || fits == nil || *fits {
		hold(nil)
		return loadPlan{}
	}
	if best := cheapestSet(view, need, names, idle); best != nil {
		hold(best)
		return loadPlan{victims: insts2(best)}
	}
	// No set of idle models is enough on its own (or there were too many to
	// try): unload those on the short GPUs and wait for busy ones.
	var chosen []cand
	for _, c := range idle {
		if fits == nil || *fits {
			break
		}
		if !shares(c.inst, short) {
			continue
		}
		chosen = append(chosen, c)
		names = append(names, c.inst.Conf.Name)
		fits, short = view.Fits(need, names...)
	}
	if fits == nil || *fits {
		hold(chosen)
		return loadPlan{victims: insts2(chosen)}
	}
	all := append([]string{}, names...)
	for _, c := range busy {
		all = append(all, c.inst.Conf.Name)
	}
	if f, shortAll := view.Fits(need, all...); f != nil && !*f {
		hold(nil)
		return loadPlan{noRoom: &NoRoomError{noRoomText(view, need, target.Conf.Name, onDemand, shortAll)}}
	}
	var waitFor []cand
	for _, c := range busy {
		if fits == nil || *fits {
			break
		}
		if !shares(c.inst, short) {
			continue
		}
		waitFor = append(waitFor, c)
		names = append(names, c.inst.Conf.Name)
		fits, short = view.Fits(need, names...)
	}
	if len(waitFor) == 0 {
		hold(nil)
		return loadPlan{noRoom: &NoRoomError{noRoomText(view, need, target.Conf.Name, onDemand, short)}}
	}
	switch op.kind {
	case opWarm:
		hold(nil)
		return loadPlan{skip: warmSkipText(target.Conf.Name, waitFor, p.KeepMin, op.evictAfter, now)}
	case opAdmin:
		hold(nil)
		return loadPlan{noRoom: &NoRoomError{busyText(target.Conf.Name, waitFor, p.KeepMin)}}
	}
	hold(waitFor)
	plan := loadPlan{wait: insts2(waitFor)}
	for _, c := range waitFor {
		var t time.Time
		switch {
		case c.st.HeldBy == op && batchingLocked(c.st, p):
			t = c.st.heldAt.Add(p.BatchWindow)
		case c.young && c.st.Inflight == 0 && c.st.Op == nil:
			t = upSinceLocked(c.inst, c.st).Add(p.KeepMin)
		}
		if !t.IsZero() && (plan.wake.IsZero() || t.Before(plan.wake)) {
			plan.wake = t
		}
	}
	return plan
}

// cheapestSet is the set of idle models whose unloading frees enough room
// for need at the lowest total reload cost; among equal costs, the one whose
// most recently used member was used longest ago, then the smaller one. It
// tries every combination of the maxEvictCands least recently used; nil when
// none is enough.
func cheapestSet(view FitView, need map[int]int64, names []string, idle []planCand) []planCand {
	cands := idle
	if len(cands) > maxEvictCands {
		cands = cands[:maxEvictCands]
	}
	var best []planCand
	var bestCost time.Duration
	var bestNewest time.Time
	for mask := 1; mask < 1<<len(cands); mask++ {
		var set []planCand
		var cost time.Duration
		var newest time.Time
		for i, c := range cands {
			if mask&(1<<i) != 0 {
				set = append(set, c)
				cost += c.cost
				if c.idle.After(newest) {
					newest = c.idle
				}
			}
		}
		better := best == nil || cost < bestCost ||
			(cost == bestCost && (newest.Before(bestNewest) || (newest.Equal(bestNewest) && len(set) < len(best))))
		if !better {
			continue
		}
		victims := append([]string{}, names...)
		for _, c := range set {
			victims = append(victims, c.inst.Conf.Name)
		}
		if f, _ := view.Fits(need, victims...); f != nil && *f {
			best, bestCost, bestNewest = set, cost, newest
		}
	}
	return best
}

// warmSkipText says why a warm-up didn't load.
func warmSkipText(name string, cs []planCand, keepMin, evictAfter time.Duration, now time.Time) string {
	var parts []string
	for _, c := range cs {
		why := whyBusy(c, keepMin)
		if why == "in use" {
			why = "used " + FmtSpan(now.Sub(c.idle)) + " ago"
		}
		parts = append(parts, c.inst.Conf.Name+" is "+why)
	}
	return fmt.Sprintf("%s would only fit by unloading a model in use or used within %s (%s); it loads when a message is sent",
		name, FmtSpan(evictAfter), strings.Join(parts, ", "))
}

// planCand is an on-request model a load might unload.
type planCand struct {
	inst     *Instance
	st       *OdState
	idle     time.Time     // last used
	young    bool          // loaded less than keep_min ago
	cost     time.Duration // how long it takes to load again
	batching bool          // still serving requests from before the hold
}

// whyBusy is why a model can't be unloaded yet: "busy (2 requests)",
// "loading", "loaded 20 s ago".
func whyBusy(c planCand, keepMin time.Duration) string {
	switch {
	case c.st.Op != nil || c.inst.State() == StateStarting || c.inst.State() == StateRestarting:
		return "loading"
	case c.st.unloading:
		return "being unloaded"
	case c.batching && c.st.Inflight == 0:
		return "taking the requests that were waiting for it"
	case c.st.Inflight == 1:
		return "busy (1 request)"
	case c.st.Inflight > 1:
		return fmt.Sprintf("busy (%d requests)", c.st.Inflight)
	case c.st.Joining > 0:
		return fmt.Sprintf("busy (%d waiting)", c.st.Joining)
	case c.st.Waiting > 0 && c.st.HeldBy == nil:
		return fmt.Sprintf("busy (%d waiting)", c.st.Waiting)
	case c.young:
		return fmt.Sprintf("loaded less than %s ago", FmtSpan(keepMin))
	}
	return "in use"
}

// busyText is Make room's refusal when only busy models could make room.
func busyText(name string, cs []planCand, keepMin time.Duration) string {
	var parts []string
	for _, c := range cs {
		parts = append(parts, c.inst.Conf.Name+" is "+whyBusy(c, keepMin))
	}
	return fmt.Sprintf("%s fits only once %s; try again then", name, strings.Join(parts, " and "))
}

// waitText is a load's progress while it waits for busy models.
func waitText(cs []planCand, keepMin time.Duration) string {
	var parts []string
	for _, c := range cs {
		parts = append(parts, c.inst.Conf.Name+", "+whyBusy(c, keepMin))
	}
	return "waiting to unload " + strings.Join(parts, "; ")
}

// noRoomText says why a model can't fit even with every on-request model
// unloaded: "qwen3-32b needs 18.9 GB on GPU 2, which has 32.0 GB with 1.0 GB
// kept free; always-on and manual models use 20.4 GB there (glm-4.5-air),
// other programs 0.3 GB".
func noRoomText(view FitView, need map[int]int64, name string, onDemand map[string]bool, short map[int]int64) string {
	ledger := map[int]GpuLedger{}
	for _, l := range view.Ledger() {
		ledger[l.Index] = l
	}
	gpus := make([]int, 0, len(short))
	for g := range short {
		gpus = append(gpus, g)
	}
	sort.Ints(gpus)
	var parts []string
	for _, g := range gpus {
		l := ledger[g]
		t := fmt.Sprintf("%s needs %s on GPU %d, which has %s", name, gbText(need[g]), g, gbText(l.TotalMB))
		if l.MarginMB > 0 {
			t += " with " + gbText(l.MarginMB) + " kept free"
		}
		var mb int64
		var who []string
		for _, sh := range l.Ours {
			if sh.Instance == name || onDemand[sh.Instance] {
				continue
			}
			mb += sh.MB + sh.ReservedMB
			who = append(who, sh.Instance)
		}
		if len(who) > 0 {
			t += fmt.Sprintf("; always-on and manual models use %s there (%s)", gbText(mb), strings.Join(who, ", "))
		}
		if other := gbText(l.OtherMB); other != gbText(0) {
			t += ", other programs " + other
		}
		parts = append(parts, t)
	}
	if len(parts) == 0 {
		return name + " doesn't fit on its GPUs even with every on-request model unloaded"
	}
	return strings.Join(parts, "; ")
}

// FmtSpan is a short duration for people: "45 s", "30 min", "2 h", "1 h 30 min".
func FmtSpan(d time.Duration) string {
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%d s", secs(d))
	case d < time.Hour:
		return fmt.Sprintf("%d min", int(d.Round(time.Minute)/time.Minute))
	}
	h, m := int(d/time.Hour), int((d%time.Hour).Round(time.Minute)/time.Minute)
	if m == 0 {
		return fmt.Sprintf("%d h", h)
	}
	return fmt.Sprintf("%d h %d min", h, m)
}

// awaitRoom waits for something that may let a waiting load go on: a
// request ending, a model stopping, keep_min passing. With nobody waiting
// for it anymore the load gives up.
func (s *loadScheduler) awaitRoom(op *LoadOp, plan loadPlan) error {
	p := s.mgr.Cfg.OnDemandParams()
	keepMin := p.KeepMin
	s.Mu.Lock()
	cs := make([]planCand, 0, len(plan.wait))
	for _, inst := range plan.wait {
		st := s.StateLocked(inst)
		cs = append(cs, planCand{inst: inst, st: st, young: time.Since(upSinceLocked(inst, st)) < keepMin, batching: batchingLocked(st, p)})
	}
	text := waitText(cs, keepMin)
	if op.phase != phaseWaiting || op.text != text {
		op.phase, op.text, op.phaseAt = phaseWaiting, text, time.Now()
		s.kickLocked()
	}
	kick := s.kick
	waiters := op.waiters
	s.Mu.Unlock()
	if waiters == 0 {
		return ErrNoWaiters
	}
	var wake <-chan time.Time
	if !plan.wake.IsZero() {
		t := time.NewTimer(max(0, time.Until(plan.wake)))
		defer t.Stop()
		wake = t.C
	}
	tick := time.NewTimer(UseTick)
	defer tick.Stop()
	select {
	case <-kick:
	case <-wake:
	case <-tick.C:
	case <-op.Ctx.Done():
		return causeOf(op.Ctx)
	}
	return nil
}

// evict unloads the victims for op's model.
func (s *loadScheduler) evict(op *LoadOp, victims []*Instance) {
	name := op.Inst.Conf.Name
	names := make([]string, len(victims))
	for i, v := range victims {
		names[i] = v.Conf.Name
	}
	s.setPhase(op, phaseMakingRoom, "unloading "+strings.Join(names, ", ")+" to make room")
	for _, v := range victims {
		s.Mu.Lock()
		vst := s.StateLocked(v)
		vst.LoadedOnDemand, vst.LoadedAt = false, time.Time{}
		vst.downAt = time.Now()
		s.Mu.Unlock()
		if err := s.mgr.stopInstance(v.Conf.Name, EvEvict, "unloaded to make room for "+name); err != nil {
			log.Printf("[%s] unloading to make room for %s: %v", v.Conf.Name, name, err)
		}
	}
	s.Mu.Lock()
	s.kickLocked()
	s.Mu.Unlock()
}

// awaitFreed waits until the victims are gone from the per-process use and
// the GPUs show room for need without counting just-stopped models as free
// (the driver can take seconds to release their VRAM); at most roomWait,
// then it goes ahead anyway.
func (s *loadScheduler) awaitFreed(op *LoadOp, victims []*Instance, need map[int]int64) error {
	name := op.Inst.Conf.Name
	names := make([]string, len(victims))
	for i, v := range victims {
		names[i] = v.Conf.Name
	}
	deadline := time.Now().Add(RoomWait)
	for first := true; ; first = false {
		if s.Mem.Gone(names) {
			if f, _ := s.Mem.View(true).FitsReleased(need, name); f == nil || *f {
				return nil
			}
		}
		if time.Now().After(deadline) {
			log.Printf("[%s] the GPU didn't show the room free within %s; starting anyway", name, RoomWait)
			return nil
		}
		if first && len(victims) == 0 {
			s.setPhase(op, phaseMakingRoom, "waiting for the VRAM of an unloaded model to come free")
		}
		t := time.NewTimer(RoomPoll)
		select {
		case <-t.C:
		case <-op.Ctx.Done():
			t.Stop()
			return causeOf(op.Ctx)
		}
	}
}

// stopped fails everything waiting for inst with err and cancels its load
// (an admin stopped it).
func (s *loadScheduler) stopped(inst *Instance, err error) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	st := s.St[inst]
	if st == nil {
		return
	}
	st.stopGen++
	st.stopErr = err
	if errors.Is(err, ErrStoppedByAdmin) {
		st.AdminStopped, st.downAt = true, time.Now()
	}
	if st.Op != nil {
		st.Op.Cancel(err)
	}
	s.kickLocked()
}

// forget drops a removed or replaced instance: its load is cancelled and
// its waiters fail.
func (s *loadScheduler) forget(inst *Instance) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if st := s.St[inst]; st != nil {
		if st.Op != nil {
			st.Op.Cancel(&InstanceGoneError{inst.Conf.Name})
		}
		delete(s.St, inst)
	}
	s.kickLocked()
}

// shutdown fails every waiting request and cancels the loads.
func (s *loadScheduler) shutdown() {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.closing {
		return
	}
	s.closing = true
	close(s.quit)
	for _, st := range s.St {
		if st.Op != nil {
			st.Op.Cancel(ErrShuttingDown)
		}
	}
	s.kickLocked()
}

// wait returns once the loads and the idle unloader have ended.
func (s *loadScheduler) wait() { s.wg.Wait() }

// StartIdleLoop unloads idle on-request models every idleCheckEvery until
// shutdown.
func (s *loadScheduler) StartIdleLoop() {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.closing || s.idleOn {
		return
	}
	s.idleOn = true
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		t := time.NewTicker(IdleCheckEvery)
		defer t.Stop()
		for {
			select {
			case <-s.quit:
				return
			case now := <-t.C:
				s.CheckIdle(now)
			}
		}
	}()
}

// CheckIdle unloads the on-request models idle for their idle_unload: no
// request running or waiting, no load waiting for them. It applies however
// they were started.
func (s *loadScheduler) CheckIdle(now time.Time) {
	p := s.mgr.Cfg.OnDemandParams()
	if !p.Enabled {
		return
	}
	type unload struct {
		inst *Instance
		st   *OdState
		idle time.Duration
	}
	var todo []unload
	insts := s.mgr.Instances()
	s.Mu.Lock()
	if s.closing {
		s.Mu.Unlock()
		return
	}
	for _, inst := range insts {
		if inst.Conf.LoadModeOrDefault() != config.LoadOnDemand {
			continue
		}
		limit := p.IdleUnloadFor(inst.Conf)
		if limit <= 0 || inst.State() != StateRunning {
			continue
		}
		st := s.StateLocked(inst)
		if st.Inflight > 0 || st.Waiting > 0 || st.Op != nil || st.HeldBy != nil || st.unloading {
			continue
		}
		if now.Sub(idleSinceLocked(inst, st)) < limit {
			continue
		}
		st.unloading = true
		todo = append(todo, unload{inst, st, limit})
	}
	s.Mu.Unlock()
	for _, u := range todo {
		name := u.inst.Conf.Name
		log.Printf("[%s] idle for %s, unloading", name, FmtSpan(u.idle))
		if err := s.mgr.stopInstance(name, EvIdleUnload, "unloaded after "+FmtSpan(u.idle)+" idle"); err != nil {
			log.Printf("[%s] idle unload: %v", name, err)
		}
		s.Mu.Lock()
		u.st.unloading = false
		u.st.LoadedOnDemand, u.st.LoadedAt = false, time.Time{}
		u.st.downAt = time.Now()
		s.kickLocked()
		s.Mu.Unlock()
	}
	s.checkPreload(now, p, insts)
}

// checkPreload loads the home models (preload) that are down, once their
// GPUs have been free of other on-request work for preload_after: no other
// on-request model of the same kind there is busy, loading or was used
// within it. A home model an admin stopped stays down until it is used or
// started again; one that couldn't load waits preload_after to try again.
func (s *loadScheduler) checkPreload(now time.Time, p config.OnDemandParams, insts []*Instance) {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.closing {
		return
	}
	shares := func(a, b *Instance) bool {
		for _, g := range a.Conf.GPUIDs {
			if slices.Contains(b.Conf.GPUIDs, g) {
				return true
			}
		}
		return false
	}
	for _, inst := range insts {
		if !inst.Conf.Preload || inst.Conf.LoadModeOrDefault() != config.LoadOnDemand {
			continue
		}
		st := s.StateLocked(inst)
		state := inst.State()
		if state != StateStopped && state != StateCrashed {
			st.AdminStopped = false
			continue
		}
		if st.Op != nil || st.AdminStopped || inst.OutOfMemory() || now.Sub(st.downAt) < p.PreloadAfter ||
			(!st.failAt.IsZero() && now.Sub(st.failAt) < p.PreloadAfter) {
			continue
		}
		free := true
		for _, o := range insts {
			if o == inst || o.Conf.LoadModeOrDefault() != config.LoadOnDemand || (o.Conf.Role == config.RoleImageGen) != (inst.Conf.Role == config.RoleImageGen) || !shares(o, inst) {
				continue
			}
			ost := s.St[o]
			if ost == nil {
				if os := o.State(); os == StateStarting || os == StateRestarting || (os == StateRunning && now.Sub(o.StartedAt()) < p.PreloadAfter) {
					free = false
				}
				continue
			}
			last := idleSinceLocked(o, ost)
			if !HoldsVRAM(o.State()) {
				last = ost.LastUsed
				if ost.LoadedAt.After(last) {
					last = ost.LoadedAt
				}
			}
			if ost.Inflight > 0 || ost.Waiting > 0 || ost.Op != nil || now.Sub(last) < p.PreloadAfter {
				free = false
				break
			}
		}
		if free {
			s.startOpLocked(inst, st, srcPreload, opWarm, p.PreloadAfter)
		}
	}
}

// PreloadAtBoot starts loading the home models when AI Hub starts
// (with load on request on), one after another; one that doesn't fit next
// to the always-on models is tried again by checkPreload.
func (s *loadScheduler) PreloadAtBoot() {
	p := s.mgr.Cfg.OnDemandParams()
	if !p.Enabled {
		return
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	if s.closing {
		return
	}
	for _, inst := range s.mgr.Instances() {
		if !inst.Conf.Preload || inst.Conf.LoadModeOrDefault() != config.LoadOnDemand {
			continue
		}
		st := s.StateLocked(inst)
		if state := inst.State(); st.Op == nil && (state == StateStopped || state == StateCrashed) {
			s.startOpLocked(inst, st, srcPreload, opWarm, p.PreloadAfter)
		}
	}
}

// Warm loads an on-request model before it's needed (picked in the chat
// picker, or its chat opened), but only if it fits without unloading a busy
// model or one used within warm_evict_after; it never waits for anything.
// It answers once the model is loading ("warming"), when it's already up or
// loading ("running"), or when it won't load now ("skipped", with why).
func (s *loadScheduler) Warm(ctx context.Context, inst *Instance) (status, reason string, err error) {
	p := s.mgr.Cfg.OnDemandParams()
	if !p.Enabled {
		return "", "", errors.New("load on request is off (Settings)")
	}
	if inst.Conf.LoadModeOrDefault() != config.LoadOnDemand {
		return "", "", fmt.Errorf("%s isn't loaded on request", inst.Conf.Name)
	}
	s.Mu.Lock()
	if s.closing {
		s.Mu.Unlock()
		return "", "", ErrShuttingDown
	}
	st := s.StateLocked(inst)
	if state := inst.State(); st.Op != nil || (state != StateStopped && state != StateCrashed) {
		s.Mu.Unlock()
		return "running", "", nil
	}
	op := s.startOpLocked(inst, st, SrcWarm, opWarm, p.WarmEvictAfter)
	s.Mu.Unlock()
	for {
		s.Mu.Lock()
		phase, kick := op.phase, s.kick
		s.Mu.Unlock()
		select {
		case <-op.done:
			var skip *warmSkippedError
			switch {
			case op.err == nil:
				return "running", "", nil
			case errors.As(op.err, &skip):
				return "skipped", skip.reason, nil
			}
			return "skipped", op.err.Error(), nil
		default:
		}
		if phase == PhaseLoading {
			return "warming", "", nil
		}
		select {
		case <-op.done:
		case <-kick:
		case <-ctx.Done():
			return "warming", "", nil
		}
	}
}

// MakeRoom is an admin's start of an on-request model that doesn't fit:
// idle on-request models on its GPUs are unloaded (never busy ones) and it
// starts. It returns once the model is starting, or why it can't.
func (s *loadScheduler) MakeRoom(ctx context.Context, inst *Instance) error {
	if !s.mgr.Cfg.OnDemandParams().Enabled {
		return errors.New("load on request is off (Settings)")
	}
	if inst.Conf.LoadModeOrDefault() != config.LoadOnDemand {
		return fmt.Errorf("%s isn't loaded on request; only on-request models are unloaded to make room", inst.Conf.Name)
	}
	s.Mu.Lock()
	if s.closing {
		s.Mu.Unlock()
		return ErrShuttingDown
	}
	st := s.StateLocked(inst)
	if st.Op != nil || inst.State() != StateStopped && inst.State() != StateCrashed {
		s.Mu.Unlock()
		return nil // already loading or up
	}
	op := s.startOpLocked(inst, st, srcAdmin, opAdmin, 0)
	s.Mu.Unlock()
	for {
		s.Mu.Lock()
		phase, kick := op.phase, s.kick
		s.Mu.Unlock()
		select {
		case <-op.done:
			return op.err
		default:
		}
		if phase == PhaseLoading {
			return nil
		}
		select {
		case <-op.done:
		case <-kick:
		case <-ctx.Done():
			return nil // the load goes on
		}
	}
}

// fill adds the load-on-request fields to an instance's status.
func (s *loadScheduler) fill(inst *Instance, out *InstanceStatus) {
	p := s.mgr.Cfg.OnDemandParams()
	out.Load = inst.Conf.LoadModeOrDefault()
	out.Usable = usableState(inst.Conf, out.State, p)
	if out.Load == config.LoadOnDemand {
		if ms := s.Mem.LoadMs(inst); ms > 0 {
			sec := max(1, secs(time.Duration(ms)*time.Millisecond))
			out.LoadSec = &sec
		}
	}
	s.Mu.Lock()
	defer s.Mu.Unlock()
	st := s.St[inst]
	if st == nil {
		st = &OdState{}
	}
	out.Inflight, out.Waiting = st.Inflight, st.Waiting
	out.Preload = inst.Conf.Preload && out.Load == config.LoadOnDemand
	if op := st.Op; op != nil {
		ls := opStatusLocked(op)
		out.LoadPhase, out.LoadText = ls.Phase, ls.Text
		out.Warming = op.kind == opWarm && op.waiters == 0
		if ls.Phase == PhaseLoading && op.eta > 0 {
			left := max(0, secs(op.eta-ls.Elapsed))
			out.LoadingETASec = &left
		}
	} else if out.State == StateRunning && (st.HeldBy != nil || st.unloading) {
		ls := s.waitStatusLocked(inst, st, out.State, nil)
		out.LoadPhase, out.LoadText = ls.Phase, ls.Text
	}
	if out.State == StateRunning && st.Inflight == 0 && out.Load == config.LoadOnDemand {
		idle := time.Since(idleSinceLocked(inst, st))
		idleSec := secs(idle)
		out.IdleForSec = &idleSec
		if limit := p.IdleUnloadFor(inst.Conf); p.Enabled && limit > 0 && st.Waiting == 0 {
			left := max(0, secs(limit-idle))
			out.UnloadInSec = &left
		}
	}
}

// Status is inst's status with the load-on-request fields.
func (m *Manager) Status(inst *Instance) InstanceStatus {
	st := inst.Status()
	m.Sched.fill(inst, &st)
	return st
}

// WarmEvery is the most often one user (or, without accounts, one address)
// may ask for a warm-up.
var WarmEvery = 10 * time.Second

// WarmLimiter rate-limits warm-ups per user.
type WarmLimiter struct {
	mu   sync.Mutex
	last map[string]time.Time
}

func (l *WarmLimiter) Allow(key string, now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = map[string]time.Time{}
	}
	if t, ok := l.last[key]; ok && now.Sub(t) < WarmEvery {
		return false
	}
	if len(l.last) > 1000 {
		for k, t := range l.last {
			if now.Sub(t) >= WarmEvery {
				delete(l.last, k)
			}
		}
	}
	l.last[key] = now
	return true
}
