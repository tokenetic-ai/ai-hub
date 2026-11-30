package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/modelcheck"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// The capability check: the first time a chat model is ready with a launch
// configuration, AI Hub asks it a few short questions (internal/modelcheck)
// to learn whether it really uses tools, sees pictures and how fast it
// writes, and keeps the answer per configuration in chats.db. It runs only
// while the model has nothing else to do (UseSpare): it never loads one,
// never keeps one loaded, and stops the moment someone starts chatting,
// trying again later. Test again (Instances page) runs it on demand.

var (
	// checkSettle is how long after ready the first try waits, so a request
	// that woke the model goes first; checkRetry between tries.
	checkSettle = 5 * time.Second
	checkRetry  = 30 * time.Second
	checkTries  = 5
	// checksKeep is how long a result for a configuration no longer used
	// stays, like model_runs.
	checksKeep = 180 * 24 * time.Hour
)

type checkRunner struct {
	ctx    context.Context
	cancel context.CancelFunc

	mu       sync.Mutex
	checking map[string]bool               // by instance name
	errs     map[string]string             // the last try's trouble, by instance name
	cache    map[string]*modelcheck.Result // by config hash; nil = known unchecked
}

func newCheckRunner() *checkRunner {
	ctx, cancel := context.WithCancel(context.Background())
	return &checkRunner{ctx: ctx, cancel: cancel, checking: map[string]bool{}, errs: map[string]string{}, cache: map[string]*modelcheck.Result{}}
}

// checkable: a chat model on this machine (not an image, voice, Docs or
// reader model, nor a cloud one).
func checkable(inst *supervisor.Instance) bool {
	return inst != nil && inst.Remote == nil && inst.Conf.Role == ""
}

// checkHash is the launch configuration's identity, as model_runs keys it.
func (ws *WebServer) checkHash(inst *supervisor.Instance) (string, bool) {
	id := supervisor.Identify(inst.Conf, ws.Cfg)
	return id.Hash, id.Ok && id.Hash != ""
}

// checkResult is the stored result for hash, if any.
func (ws *WebServer) checkResult(hash string) *modelcheck.Result {
	c := ws.checks
	c.mu.Lock()
	r, known := c.cache[hash]
	c.mu.Unlock()
	if known {
		return r
	}
	if ws.Chats == nil || ws.Chats.Store == nil {
		return nil
	}
	b, ok, err := ws.Chats.Store.ModelCheck(hash)
	if err != nil {
		return nil
	}
	if ok {
		var res modelcheck.Result
		if json.Unmarshal(b, &res) == nil {
			r = &res
		}
	}
	c.mu.Lock()
	c.cache[hash] = r
	c.mu.Unlock()
	return r
}

// onInstanceReady is the manager's OnReady: a configuration seen for the
// first time gets checked.
func (ws *WebServer) onInstanceReady(inst *supervisor.Instance) {
	if !checkable(inst) {
		return
	}
	hash, ok := ws.checkHash(inst)
	if !ok || ws.checkResult(hash) != nil {
		return
	}
	ws.runCheck(inst, hash, false)
}

// runCheck tries the check up to checkTries times while inst stays
// running; now skips the first wait (Test again). It returns at once if one
// is already running for inst.
func (ws *WebServer) runCheck(inst *supervisor.Instance, hash string, now bool) {
	c, name := ws.checks, inst.Conf.Name
	c.mu.Lock()
	if c.checking[name] {
		c.mu.Unlock()
		return
	}
	c.checking[name] = true
	delete(c.errs, name)
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.checking, name)
		c.mu.Unlock()
	}()
	fail := func(msg string) {
		c.mu.Lock()
		c.errs[name] = msg
		c.mu.Unlock()
	}
	for try := 0; try < checkTries; try++ {
		wait := checkRetry
		if try == 0 {
			wait = checkSettle
			if now {
				wait = 0
			}
		}
		select {
		case <-c.ctx.Done():
			return
		case <-time.After(wait):
		}
		if inst.State() != supervisor.StateRunning {
			fail("the model stopped before it could be checked")
			return // its next start tries again
		}
		ctx, release, ok := ws.Mgr.Sched.UseSpare(c.ctx, inst)
		if !ok {
			fail("the model was busy; trying again")
			continue
		}
		props, _ := inst.Props(ctx)
		res, err := modelcheck.Run(ctx, inst.HTTPClient(llm.ChatClient), inst.BaseURL(), modelcheck.Props{Vision: props.Vision, Thinking: props.Thinking})
		release()
		if err != nil {
			if c.ctx.Err() != nil {
				return
			}
			if errors.Is(err, context.Canceled) {
				fail("someone started chatting; trying again later")
			} else {
				fail(err.Error())
			}
			continue
		}
		ws.saveCheck(inst, hash, res)
		return
	}
}

func (ws *WebServer) saveCheck(inst *supervisor.Instance, hash string, res modelcheck.Result) {
	c := ws.checks
	c.mu.Lock()
	c.cache[hash] = &res
	delete(c.errs, inst.Conf.Name)
	c.mu.Unlock()
	if ws.Chats != nil && ws.Chats.Store != nil {
		b, _ := json.Marshal(res)
		if err := ws.Chats.Store.SaveModelCheck(hash, inst.Conf.Name, b, buildInfo.Version, res.At); err != nil {
			log.Printf("[%s] keeping the capability check: %v", inst.Conf.Name, err)
		}
		_ = ws.Chats.Store.PruneModelChecks(time.Now().Add(-checksKeep))
	}
	msg := "checked: " + checkSummary(res)
	log.Printf("[%s] %s", inst.Conf.Name, msg)
	ws.Mgr.Events.Add(supervisor.EvReady, inst.Conf.Name, msg)
}

// checkSummary is the result in a line, for the log and the dashboard.
func checkSummary(r modelcheck.Result) string {
	mark := func(o modelcheck.Outcome) string {
		switch o.Status {
		case modelcheck.Pass:
			return "✓"
		case modelcheck.Fail:
			return "✗"
		}
		return "–"
	}
	tools := modelcheck.Outcome{Status: modelcheck.Fail}
	if r.UsesTools() {
		tools.Status = modelcheck.Pass
	}
	parts := []string{"uses tools " + mark(tools)}
	if r.Vision.Status != modelcheck.Skip {
		parts = append(parts, "sees pictures "+mark(r.Vision))
	}
	if r.TokS > 0 {
		parts = append(parts, fmt.Sprintf("%.0f tokens/s", r.TokS))
	}
	if r.Answers.Status == modelcheck.Fail {
		parts = append([]string{"didn't answer: " + r.Answers.Why}, parts...)
	}
	return strings.Join(parts, ", ")
}

// checkStatus is inst's check for the UI; nil for a model that isn't
// checked (an image model, a cloud one).
func (ws *WebServer) checkStatus(inst *supervisor.Instance) *supervisor.CheckStatus {
	if !checkable(inst) {
		return nil
	}
	st := &supervisor.CheckStatus{}
	if hash, ok := ws.checkHash(inst); ok {
		st.Result = ws.checkResult(hash)
	}
	c := ws.checks
	c.mu.Lock()
	st.Checking, st.Error = c.checking[inst.Conf.Name], c.errs[inst.Conf.Name]
	c.mu.Unlock()
	return st
}

// handleCheckAgain is POST /api/instances/{name}/check: test a running
// model now (in the background; the Instances page shows when it's done).
func (ws *WebServer) handleCheckAgain(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !checkable(inst) {
		http.Error(w, "Only chat models on this machine are checked.", http.StatusBadRequest)
		return
	}
	if inst.State() != supervisor.StateRunning {
		http.Error(w, "Start the model first, then test it.", http.StatusConflict)
		return
	}
	hash, ok := ws.checkHash(inst)
	if !ok {
		http.Error(w, "This model's settings can't be read.", http.StatusConflict)
		return
	}
	go ws.runCheck(inst, hash, true)
	httpx.WriteJSON(w, http.StatusAccepted, map[string]bool{"checking": true})
}

// checkedProps is /props with the check's result, for the chat.
type checkedProps struct {
	supervisor.InstanceProps
	Check *modelcheck.Result `json:"check,omitempty"`
}

func (ws *WebServer) withCheck(inst *supervisor.Instance, p supervisor.InstanceProps) checkedProps {
	out := checkedProps{InstanceProps: p}
	if checkable(inst) {
		if hash, ok := ws.checkHash(inst); ok {
			out.Check = ws.checkResult(hash)
		}
	}
	return out
}
