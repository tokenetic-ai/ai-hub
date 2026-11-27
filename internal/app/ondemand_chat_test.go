package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// newOnDemandChatRig is the chat over real HTTP with one on-request model
// "od": a fake llama-server that answers "Hello from the model." once it
// has "loaded" for loadDelay.
func newOnDemandChatRig(t *testing.T, loadDelay string, needMB int64) (*chatAPIRig, *schedRig) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "reply.txt")
	if err := os.WriteFile(file, []byte("Hello from the model."), 0o644); err != nil {
		t.Fatal(err)
	}
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "od", load: config.LoadOnDemand, needMB: needMB,
		extra: []string{"--fake-reply-file", file, "--fake-reply-delay", "1ms", "--fake-load-delay", loadDelay}})
	ws := r.web()
	ws.Cfg.Mu.Lock()
	ws.Cfg.AllowedHosts = append(ws.Cfg.AllowedHosts, "127.0.0.1")
	ws.Cfg.Mu.Unlock()
	chatStore, err := store.OpenChatStore(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	ws.Chats = chat.NewChatService(chatStore, r.mgr)
	rig := &chatAPIRig{ws: ws, srv: httptest.NewServer(ws)}
	t.Cleanup(func() {
		rig.srv.Close()
		ws.Chats.Shutdown(5 * time.Second)
		chatStore.Close()
	})
	return rig, r
}

func (rig *chatAPIRig) chatWith(t *testing.T, instance string) store.Chat {
	t.Helper()
	resp, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": instance})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create chat: %d %s", resp.StatusCode, b)
	}
	var c store.Chat
	json.Unmarshal(b, &c)
	return c
}

// statuses follows the chat's reply and returns every status line it shows.
func (rig *chatAPIRig) statuses(t *testing.T, chatID string) <-chan []string {
	t.Helper()
	snap, ch, unsub, ok := rig.ws.Chats.Subscribe(chatID)
	if !ok {
		t.Fatal("no reply running")
	}
	out := make(chan []string, 1)
	go func() {
		defer unsub()
		got := []string{snap.Status}
		for ev := range ch {
			if ev.Type == "status" {
				got = append(got, ev.Data.(map[string]string)["text"])
			}
			if ev.Type == "done" {
				break
			}
		}
		out <- got
	}()
	return out
}

func TestChatLoadsASleepingModel(t *testing.T) {
	rig, r := newOnDemandChatRig(t, "300ms", 1000)
	c := rig.chatWith(t, "od")
	resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("send to a sleeping model: %d %s", resp.StatusCode, b)
	}
	statusCh := rig.statuses(t, c.ID)
	v := rig.waitReply(t, c.ID)
	if v.Status != store.VariantDone || v.Content != "Hello from the model." {
		t.Fatalf("reply: %+v", v)
	}
	shown := <-statusCh
	if !strings.Contains(strings.Join(shown, "|"), "loading od (") || shown[len(shown)-1] != "" {
		t.Errorf("status lines: %q", shown)
	}
	var st chat.ReplyStats
	json.Unmarshal(v.Stats, &st)
	if st.WaitMs < 300 || st.TTFTMs >= st.WaitMs || st.TotalMs >= st.WaitMs {
		t.Errorf("the wait must be apart from the TTFT and the total: %+v", st)
	}
	if s := r.odState("od"); s.Inflight != 0 || s.Waiting != 0 {
		t.Errorf("after the reply: %+v", s)
	}

	// The model is up now: no wait.
	rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "again"})
	v = rig.waitReply(t, c.ID)
	var st2 chat.ReplyStats
	json.Unmarshal(v.Stats, &st2)
	if v.Status != store.VariantDone || st2.WaitMs != 0 {
		t.Errorf("second reply: %s %+v", v.Status, st2)
	}

	d := rig.ws.dashboard("1h", time.Now())
	if d.Cards.Waited != 1 || d.Cards.WaitMs < 300 || d.Cards.Requests < 2 {
		t.Errorf("cards: %+v", d.Cards)
	}
	var od *dashModel
	for i := range d.Models {
		if d.Models[i].Name == "od" {
			od = &d.Models[i]
		}
	}
	if od == nil || od.Load != config.LoadOnDemand || od.Waited != 1 || od.Loads != 1 || od.LoadAvgMs <= 0 {
		t.Errorf("models row: %+v", od)
	}
	if ev := r.events(supervisor.EvLoad); len(ev) != 1 || !strings.HasPrefix(ev[0].Msg, "loaded on request for the chat, ") {
		t.Errorf("load events: %+v", ev)
	}
}

func TestChatStopWhileWaitingForAModel(t *testing.T) {
	rig, r := newOnDemandChatRig(t, "1h", 1000)
	c := rig.chatWith(t, "od")
	rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi"})
	fakes.WaitFor(t, 10*time.Second, "the reply to wait for the load", func() bool {
		snap, _, unsub, ok := rig.ws.Chats.Subscribe(c.ID)
		if !ok {
			return false
		}
		unsub()
		return strings.HasPrefix(snap.Status, "loading od")
	})
	if resp, _ := rig.do(t, "POST", "/api/chats/"+c.ID+"/stop", nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("stop: %d", resp.StatusCode)
	}
	v := rig.waitReply(t, c.ID)
	if v.Status != store.VariantStopped || v.Error != "" {
		t.Errorf("reply: %+v", v)
	}
	if s := r.odState("od"); s.Waiting != 0 || s.Inflight != 0 {
		t.Errorf("after stop: %+v", s)
	}
	// The status says "loading" just before the process is spawned, so on a
	// busy machine the stop can land first: the load still goes on.
	fakes.WaitFor(t, 5*time.Second, "the load to go on", func() bool { return r.state("od") == supervisor.StateStarting })
	d := rig.ws.dashboard("1h", time.Now())
	if d.Cards.Requests != 1 || d.Cards.Errors != 0 || d.Cards.Waited != 1 {
		t.Errorf("cards: %+v", d.Cards)
	}
}

func TestChatSleepingModelWithTheSwitchOff(t *testing.T) {
	rig, r := newOnDemandChatRig(t, "0s", 1000)
	c := rig.chatWith(t, "od")
	r.setOnDemand(func(c *config.OnDemandConf) { c.Enabled = false })
	resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi"})
	if resp.StatusCode != http.StatusConflict || strings.TrimSpace(string(b)) != "od is stopped; start it to get a reply" {
		t.Errorf("switch off: %d %s", resp.StatusCode, b)
	}
	if r.starts("od") != 0 {
		t.Error("nothing may start with the switch off")
	}
}

func TestChatModelThatCannotFit(t *testing.T) {
	rig, r := newOnDemandChatRig(t, "0s", 40000)
	c := rig.chatWith(t, "od")
	rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi"})
	v := rig.waitReply(t, c.ID)
	if v.Status != store.VariantError || !strings.Contains(v.Error, "od needs 39.1 GB on GPU 0, which has 31.3 GB") {
		t.Errorf("reply: %+v", v)
	}
	if r.starts("od") != 0 || len(r.events(supervisor.EvLoadFail)) != 1 {
		t.Errorf("starts %d, load_fail %v", r.starts("od"), r.events(supervisor.EvLoadFail))
	}
	if d := rig.ws.dashboard("1h", time.Now()); d.Cards.Errors != 1 {
		t.Errorf("cards: %+v", d.Cards)
	}
}

// TestUserChatLoadsASleepingModel: a user's chat loads a sleeping model, and
// sees it as usable, but the user still can't start, stop or make room.
func TestUserChatLoadsASleepingModel(t *testing.T) {
	rig, r := newOnDemandChatRig(t, "200ms", 1000)
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	_, bob, _ := withAdminAndUser(t, rig)
	r.mem.mu.Lock()
	r.mem.loadETA = 25000
	r.mem.mu.Unlock()

	code, out := bob.do("GET", "/api/instances", nil)
	var sts []supervisor.InstanceStatus
	if code != http.StatusOK || json.Unmarshal(out, &sts) != nil || len(sts) != 1 {
		t.Fatalf("instances for a user: %d %s", code, out)
	}
	if st := sts[0]; st.Name != "od" || st.State != supervisor.StateStopped || st.Load != config.LoadOnDemand || !st.Usable || st.VRAM != nil || st.LoadSec == nil || *st.LoadSec != 25 {
		t.Errorf("a user sees the sleeping model as usable, with its usual load time: %+v", st)
	}
	if _, out := bob.do("GET", "/api/status", nil); !strings.Contains(string(out), `"on_demand":true`) {
		t.Errorf("status for a user: %s", out)
	}
	for _, p := range []string{"/api/instances/od/start", "/api/instances/od/start?make_room=1", "/api/instances/od/stop", "/api/instances/od/restart", "/api/instances/all/start"} {
		if code, out := bob.do("POST", p, nil); code != http.StatusForbidden {
			t.Errorf("POST %s by a user: %d %s", p, code, out)
		}
	}
	if code, out := bob.do("PUT", "/api/settings", map[string]any{"on_demand": map[string]any{"enabled": false}}); code != http.StatusForbidden {
		t.Errorf("a user turning load on request off: %d %s", code, out)
	}
	if _, out := bob.do("GET", "/api/settings", nil); strings.Contains(string(out), "on_demand") {
		t.Errorf("a user's settings: %s", out)
	}
	if r.starts("od") != 0 {
		t.Fatal("started without a chat")
	}

	code, out = bob.do("POST", "/api/chats", map[string]any{"instance": "od"})
	var c store.Chat
	if code != http.StatusCreated || json.Unmarshal(out, &c) != nil {
		t.Fatalf("create chat: %d %s", code, out)
	}
	if code, out := bob.do("POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi"}); code != http.StatusCreated {
		t.Fatalf("send: %d %s", code, out)
	}
	var v store.Variant
	fakes.WaitFor(t, 5*time.Second, "the reply", func() bool {
		_, out := bob.do("GET", "/api/chats/"+c.ID, nil)
		var d chatDetail
		if json.Unmarshal(out, &d) != nil || len(d.Messages) < 2 {
			return false
		}
		last := d.Messages[len(d.Messages)-1]
		v = last.Variants[last.VI]
		return v.Status != store.VariantStreaming && !rig.ws.Chats.Active(c.ID)
	})
	if v.Status != store.VariantDone || v.Content != "Hello from the model." || r.starts("od") != 1 {
		t.Errorf("reply %+v, %d starts", v, r.starts("od"))
	}

	// With the switch off the user is told it isn't running.
	r.mgr.StopInstance("od")
	r.setOnDemand(func(c *config.OnDemandConf) { c.Enabled = false })
	code, out = bob.do("POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "again"})
	if code != http.StatusConflict || !strings.Contains(string(out), "od is stopped") || r.starts("od") != 1 {
		t.Errorf("switch off: %d %s", code, out)
	}
	if _, out := bob.do("GET", "/api/instances", nil); !strings.Contains(string(out), `"usable":false`) {
		t.Errorf("switch off: %s", out)
	}
}
