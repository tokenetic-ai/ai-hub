package app

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/modelcheck"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// checkRig is signed-in accounts and a running chat model "m" (a real file,
// so its configuration has an identity) whose fake server answers the
// capability check as fc says; n counts the check's requests.
func checkRig(t *testing.T, fc fakes.FakeCheck) (*chatAPIRig, *supervisor.Instance, *atomic.Int32) {
	t.Helper()
	oldSettle, oldRetry := checkSettle, checkRetry
	checkSettle, checkRetry = 0, 20*time.Millisecond
	t.Cleanup(func() { checkSettle, checkRetry = oldSettle, oldRetry })
	rig := newUsersRig(t)
	var n atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"total_slots": 1, "modalities": map[string]bool{"vision": fc.Sees},
				"chat_template_caps": map[string]bool{"supports_tool_calls": true}})
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if fakes.IsCheck(r) {
			n.Add(1)
		}
		if !fc.Answer(w, r, body) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)
	_, portStr, _ := net.SplitHostPort(strings.TrimPrefix(up.URL, "http://"))
	port, _ := strconv.Atoi(portStr)
	model := filepath.Join(t.TempDir(), "m.gguf")
	os.WriteFile(model, []byte("GGUF fake model"), 0o644)
	if err := rig.ws.Mgr.AddInstance(config.InstanceConf{Name: "m", Model: model, Port: port, GPUIDs: []int{0}}); err != nil {
		t.Fatal(err)
	}
	inst := rig.ws.Mgr.Get("m")
	inst.Mu.Lock()
	inst.RawState = supervisor.StateRunning
	inst.Mu.Unlock()
	if _, ok := rig.ws.checkHash(inst); !ok {
		t.Fatal("the test model's configuration has no identity")
	}
	return rig, inst, &n
}

func waitCheck(t *testing.T, ws *WebServer, inst *supervisor.Instance) *modelcheck.Result {
	t.Helper()
	var r *modelcheck.Result
	fakes.WaitFor(t, 5*time.Second, "the capability check's result", func() bool {
		st := ws.checkStatus(inst)
		r = st.Result
		return r != nil && !st.Checking
	})
	return r
}

// TestCheckOncePerConfig: a model's first ready runs the check; the next
// ready with the same configuration doesn't; another configuration does.
// The result is kept in chats.db.
func TestCheckOncePerConfig(t *testing.T) {
	rig, inst, n := checkRig(t, fakes.FakeCheck{Sees: true, TokS: 33})
	rig.ws.onInstanceReady(inst)
	r := waitCheck(t, rig.ws, inst)
	if !r.UsesTools() || r.Vision.Status != modelcheck.Pass || r.TokS != 33 {
		t.Errorf("result %+v", r)
	}
	first := n.Load()
	if first < 4 {
		t.Fatalf("%d check requests", first)
	}
	rig.ws.onInstanceReady(inst)
	if n.Load() != first {
		t.Error("checked the same configuration again")
	}
	hash, _ := rig.ws.checkHash(inst)
	if b, ok, err := rig.ws.Chats.Store.ModelCheck(hash); !ok || err != nil || !strings.Contains(string(b), `"tok_s":33`) {
		t.Errorf("stored: %s %v %v", b, ok, err)
	}
	ctx := 4096
	inst.Conf.ContextLength = &ctx // another configuration
	rig.ws.onInstanceReady(inst)
	fakes.WaitFor(t, 5*time.Second, "a check of the new configuration", func() bool { return n.Load() > first })
	if !strings.Contains(eventsText(rig), "checked: uses tools ✓, sees pictures ✓, 33 tokens/s") {
		t.Errorf("events: %s", eventsText(rig))
	}
}

// TestCheckGivesWay: while the model is busy (someone is chatting), the
// check waits and tries again; it never loads a stopped model.
func TestCheckGivesWay(t *testing.T) {
	rig, inst, n := checkRig(t, fakes.FakeCheck{})
	release, _, err := rig.ws.Mgr.Sched.Use(context.Background(), inst, supervisor.SrcLAN, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { rig.ws.onInstanceReady(inst); close(done) }()
	fakes.WaitFor(t, 3*time.Second, "the check to see the model is busy", func() bool {
		return strings.Contains(rig.ws.checkStatus(inst).Error, "busy")
	})
	if n.Load() != 0 {
		t.Error("asked a busy model")
	}
	release()
	<-done
	if r := waitCheck(t, rig.ws, inst); !r.UsesTools() {
		t.Errorf("result %+v", r)
	}

	rig2, inst2, n2 := checkRig(t, fakes.FakeCheck{})
	inst2.Mu.Lock()
	inst2.RawState = supervisor.StateStopped
	inst2.Mu.Unlock()
	rig2.ws.onInstanceReady(inst2)
	if n2.Load() != 0 || rig2.ws.checkStatus(inst2).Result != nil {
		t.Error("checked a stopped model")
	}
}

// TestCheckToolsFail: a model whose tool calls don't work says so.
func TestCheckToolsFail(t *testing.T) {
	rig, inst, _ := checkRig(t, fakes.FakeCheck{Tools: "broken"})
	rig.ws.onInstanceReady(inst)
	r := waitCheck(t, rig.ws, inst)
	if r.UsesTools() || r.Tools.Status != modelcheck.Fail || r.Answers.Status != modelcheck.Pass {
		t.Errorf("result %+v", r)
	}
}

// TestCheckAgain: an admin tests a model again from the Instances page;
// users can't, but the chat's props tell them the result.
func TestCheckAgain(t *testing.T) {
	rig, inst, n := checkRig(t, fakes.FakeCheck{})
	admin, bob, _ := withAdminAndUser(t, rig)
	if code, _ := bob.do("POST", "/api/instances/m/check", nil); code != http.StatusForbidden {
		t.Errorf("a user tested the model: %d", code)
	}
	if code, out := admin.do("POST", "/api/instances/m/check", nil); code != http.StatusAccepted {
		t.Fatalf("%d %s", code, out)
	}
	waitCheck(t, rig.ws, inst)
	before := n.Load()
	if code, _ := admin.do("POST", "/api/instances/m/check", nil); code != http.StatusAccepted {
		t.Fatal("again")
	}
	fakes.WaitFor(t, 5*time.Second, "a second check", func() bool { return n.Load() > before && !rig.ws.checkStatus(inst).Checking })
	var props struct {
		Check *modelcheck.Result `json:"check"`
	}
	_, out := bob.do("GET", "/api/instances/m/props", nil)
	json.Unmarshal(out, &props)
	if props.Check == nil || !props.Check.UsesTools() {
		t.Errorf("props for the chat: %s", out)
	}
	var insts []supervisor.InstanceStatus
	_, out = admin.do("GET", "/api/instances", nil)
	json.Unmarshal(out, &insts)
	found := false
	for _, s := range insts {
		if s.Name == "m" {
			found = s.Check != nil && s.Check.Result != nil
		}
	}
	if !found {
		t.Errorf("the Instances page lacks the check: %s", out)
	}
	inst.Mu.Lock()
	inst.RawState = supervisor.StateStopped
	inst.Mu.Unlock()
	if code, out := admin.do("POST", "/api/instances/m/check", nil); code != http.StatusConflict || !strings.Contains(string(out), "Start the model") {
		t.Errorf("a stopped model: %d %s", code, out)
	}
}
