package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/cloud"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

// cloudRig is a chat rig with a fake cloud; the local instance c answers
// "local".
type cloudRig struct {
	*chatAPIRig
	fc    *fakes.FakeCloud
	local func() int // requests the local model got
}

func newCloudRig(t *testing.T) *cloudRig {
	t.Helper()
	localN := 0
	rig := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		localN++
		if body["stream"] != true {
			fakes.TitleReply(w, "A title")
			return
		}
		sse(w, delta("content", "local"), finalChunk, "[DONE]")
	})
	fc := &fakes.FakeCloud{}
	srv := httptest.NewServer(fc)
	t.Cleanup(srv.Close)
	rig.ws.cloud = cloud.New(config.CloudConf{BaseURL: srv.URL + "/v1"}, rig.ws.Chats.Store)
	return &cloudRig{chatAPIRig: rig, fc: fc, local: func() int { return localN }}
}

func (rig *cloudRig) connect(t *testing.T) {
	t.Helper()
	if resp, b := rig.do(t, "PUT", "/api/cloud/key", map[string]string{"key": fakes.FakeCloudKey}); resp.StatusCode != http.StatusOK {
		t.Fatalf("connect: %d %s", resp.StatusCode, b)
	}
}

func (rig *cloudRig) cloudChat(t *testing.T, model, params string) store.Chat {
	t.Helper()
	resp, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": cloud.Prefix + model, "params": json.RawMessage(params)})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create chat: %d %s", resp.StatusCode, b)
	}
	var c store.Chat
	json.Unmarshal(b, &c)
	return c
}

func (rig *cloudRig) say(t *testing.T, chatID, text string) store.Variant {
	t.Helper()
	if resp, b := rig.do(t, "POST", "/api/chats/"+chatID+"/messages", map[string]any{"content": text}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	return rig.waitReply(t, chatID)
}

func (rig *cloudRig) view(t *testing.T) cloud.View {
	t.Helper()
	_, b := rig.do(t, "GET", "/api/cloud", nil)
	var v cloud.View
	if err := json.Unmarshal(b, &v); err != nil {
		t.Fatalf("view: %v %s", err, b)
	}
	return v
}

func TestCloudConnectAndReply(t *testing.T) {
	rig := newCloudRig(t)
	if v := rig.view(t); !v.Available || v.Connected || len(v.Models) != 0 {
		t.Fatalf("before connecting: %+v", v)
	}
	if resp, b := rig.do(t, "PUT", "/api/cloud/key", map[string]string{"key": "ai-ffffffffffffffffffffffffffffffff"}); resp.StatusCode != http.StatusBadRequest || rig.view(t).Connected {
		t.Fatalf("a refused key must not be stored: %d %s", resp.StatusCode, b)
	}
	c := rig.cloudChat(t, "glm-5", `{}`)
	if resp, _ := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi"}); resp.StatusCode != http.StatusConflict {
		t.Fatalf("not connected: %d", resp.StatusCode)
	}
	rig.connect(t)
	v := rig.view(t)
	if !v.Connected || v.Key != "ai-0123…cdef" || len(v.Models) != 3 || v.State != "ok" {
		t.Fatalf("connected: %+v", v)
	}
	if _, b := rig.do(t, "GET", "/api/cloud", nil); strings.Contains(string(b), fakes.FakeCloudKey) {
		t.Fatalf("the key is in the API's answer: %s", b)
	}
	byID := map[string]cloud.Model{}
	for _, m := range v.Models {
		byID[m.ID] = m
	}
	if m := byID["glm-5"]; m.Name != "GLM-5" || m.Context != 204800 || m.MaxOutput != 131072 || !m.Vision || !m.Tools || !m.Reasoning {
		t.Errorf("glm-5: %+v", m)
	}
	if m := byID["gpt-oss-120b"]; m.Vision || m.Tools || !m.Reasoning {
		t.Errorf("gpt-oss-120b: %+v", m)
	}
	if m := byID["plain-1"]; m.Name != "plain-1" || m.Context != 32768 || m.Vision || m.Tools || !m.Reasoning {
		t.Errorf("a model that lists nothing: %+v", m)
	}

	got := rig.say(t, c.ID, "hi")
	if got.Status != store.VariantDone || got.Content != "Hello from glm-5." || got.Reasoning != "The user said hello." {
		t.Fatalf("reply: %+v", got)
	}
	var stats chat.ReplyStats
	json.Unmarshal(got.Stats, &stats)
	if stats.Tokens != 8 || stats.PromptTok != 20 || stats.TPS <= 0 {
		t.Errorf("stats: %+v", stats)
	}
	fakes.WaitFor(t, 5*time.Second, "the title", func() bool { return rig.detail(t, c.ID).Chat.Title == "A cloud title" })
	if rig.local() != 0 {
		t.Errorf("the local model got %d requests", rig.local())
	}
	bodies := rig.fc.Bodies()
	if len(bodies) != 2 {
		t.Fatalf("cloud requests: %d", len(bodies))
	}
	b := bodies[0]
	if b["model"] != "glm-5" || b["stream"] != true {
		t.Errorf("body: %v", b)
	}
	for _, k := range []string{"cache_prompt", "chat_template_kwargs", "reasoning_effort", "min_p", "top_k", "repeat_penalty"} {
		if _, has := b[k]; has {
			t.Errorf("llama-server's %s went to the cloud", k)
		}
	}
	if rs, _ := bodies[1]["reasoning"].(map[string]any); rs["enabled"] != false {
		t.Errorf("the title must be asked without reasoning: %v", bodies[1])
	}
	for _, p := range rig.fc.Paths() {
		if p != "GET /v1/models" && p != "POST /v1/chat/completions" {
			t.Errorf("unexpected cloud request %s", p)
		}
	}
	// Both requests are counted for the budget: 2 × (20 + 8).
	fakes.WaitFor(t, 5*time.Second, "usage", func() bool { return rig.view(t).Server.Used == 56 })
	_, ub := rig.do(t, "GET", "/api/cloud/usage?period=day", nil)
	if !strings.Contains(string(ub), `"requests":2`) || !strings.Contains(string(ub), `"model":"glm-5"`) {
		t.Errorf("usage: %s", ub)
	}

	// A model that isn't in the list answers like one that isn't allowed.
	c2 := rig.cloudChat(t, "nope", `{}`)
	if resp, _ := rig.do(t, "POST", "/api/chats/"+c2.ID+"/messages", map[string]any{"content": "hi"}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("unknown cloud model: %d", resp.StatusCode)
	}

	if resp, _ := rig.do(t, "DELETE", "/api/cloud/key", nil); resp.StatusCode != http.StatusOK || rig.view(t).Connected {
		t.Fatalf("disconnect: %d", resp.StatusCode)
	}
	if resp, _ := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "again"}); resp.StatusCode != http.StatusConflict {
		t.Errorf("after disconnecting: %d", resp.StatusCode)
	}
}

func TestCloudThinkingOffAndParams(t *testing.T) {
	rig := newCloudRig(t)
	rig.connect(t)
	c := rig.cloudChat(t, "glm-5", `{"think": false, "temp": 0.4, "top_k": 30, "max": 500000}`)
	got := rig.say(t, c.ID, "hi")
	if got.Status != store.VariantDone || got.Reasoning != "" {
		t.Fatalf("reply: %+v", got)
	}
	b := rig.fc.Bodies()[0]
	if rs, _ := b["reasoning"].(map[string]any); rs["enabled"] != false {
		t.Errorf("thinking off: %v", b["reasoning"])
	}
	if b["temperature"] != 0.4 || b["top_k"] != nil {
		t.Errorf("sampling: %v", b)
	}
	if b["max_tokens"] != float64(131072) {
		t.Errorf("max_tokens above the model's maximum must be lowered to it: %v", b["max_tokens"])
	}
}

func TestCloudErrorsAreFixedSentences(t *testing.T) {
	rig := newCloudRig(t)
	rig.connect(t)
	for said, want := range map[string]string{
		"cloud-402":      "out of credit",
		"cloud-500":      "couldn't answer right now",
		"cloud-overflow": "no longer fits this model's context",
		"cloud-cut":      "ended the reply early",
		"cloud-error":    "stopped with an error",
	} {
		c := rig.cloudChat(t, "glm-5", `{}`)
		got := rig.say(t, c.ID, said)
		if got.Status != store.VariantError || !strings.Contains(got.Error, want) {
			t.Errorf("%s: %s %q", said, got.Status, got.Error)
		}
		if strings.Contains(got.Error, "secret") || strings.Contains(got.Error, fakes.FakeCloudKey) {
			t.Errorf("%s: the cloud's own words reached the reply: %q", said, got.Error)
		}
	}
	// A cut stream has no usage: an estimate is counted.
	if v := rig.view(t); v.Server.Used <= 0 {
		t.Errorf("nothing counted for the cut stream: %+v", v.Server)
	}
}

func TestCloudAccessAndBudgets(t *testing.T) {
	rig := newCloudRig(t)
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	admin := rig.browser(t)
	if code, b := admin.do("POST", "/api/users", map[string]string{"name": "root", "password": "secret-pass-1", "role": "admin"}); code != http.StatusCreated {
		t.Fatalf("admin: %d %s", code, b)
	}
	admin.login("root", "secret-pass-1")
	code, b := admin.do("POST", "/api/users", map[string]string{"name": "ann", "password": "secret-pass-2", "role": "user"})
	if code != http.StatusCreated {
		t.Fatalf("user: %d %s", code, b)
	}
	var ann auth.User
	json.Unmarshal(b, &ann)
	user := rig.browser(t)
	user.login("ann", "secret-pass-2")

	if code, b := admin.do("PUT", "/api/cloud/key", map[string]string{"key": fakes.FakeCloudKey}); code != http.StatusOK {
		t.Fatalf("connect: %d %s", code, b)
	}
	view := func(br *browser) cloud.View {
		_, b := br.do("GET", "/api/cloud", nil)
		var v cloud.View
		json.Unmarshal(b, &v)
		return v
	}
	chatOn := func(br *browser, model string) string {
		code, b := br.do("POST", "/api/chats", map[string]any{"instance": cloud.Prefix + model})
		if code != http.StatusCreated {
			t.Fatalf("chat: %d %s", code, b)
		}
		var c store.Chat
		json.Unmarshal(b, &c)
		return c.ID
	}
	send := func(br *browser, id, text string) (int, string) {
		code, b := br.do("POST", "/api/chats/"+id+"/messages", map[string]any{"content": text})
		return code, string(b)
	}
	wait := func(br *browser, id string) store.Variant {
		var v store.Variant
		fakes.WaitFor(t, 5*time.Second, "reply", func() bool {
			_, b := br.do("GET", "/api/chats/"+id, nil)
			var d chatDetail
			json.Unmarshal(b, &d)
			last := d.Messages[len(d.Messages)-1]
			v = last.Variants[last.VI]
			return v.Status != store.VariantStreaming && !rig.ws.Chats.Active(id)
		})
		return v
	}

	// A user without access sees nothing and can't use a model or the settings.
	if v := view(user); v.Available || v.Connected || len(v.Models) != 0 || v.Key != "" {
		t.Fatalf("user without access: %+v", v)
	}
	uc := chatOn(user, "glm-5")
	if code, _ := send(user, uc, "hi"); code != http.StatusNotFound {
		t.Errorf("user without access: %d", code)
	}
	for _, p := range []string{"key", "models", "budget", "access/" + ann.ID} {
		if code, _ := user.do("PUT", "/api/cloud/"+p, map[string]any{}); code != http.StatusForbidden {
			t.Errorf("user PUT /api/cloud/%s: %d", p, code)
		}
	}
	if code, _ := user.do("GET", "/api/cloud/usage", nil); code != http.StatusForbidden {
		t.Errorf("user GET usage: %d", code)
	}

	// Access on, but no model is on for users yet: a new model is off.
	limit := int64(100)
	if code, b := admin.do("PUT", "/api/cloud/access/"+ann.ID, map[string]any{"enabled": true, "limit_tokens": limit, "limit_period": "week"}); code != http.StatusOK {
		t.Fatalf("access: %d %s", code, b)
	}
	if v := view(user); !v.Available || len(v.Models) != 0 || v.Mine == nil || v.Mine.Tokens != 100 || v.Key != "" || v.Server != nil || v.Access != nil {
		t.Fatalf("user with access, no models: %+v", v)
	}
	if code, _ := send(user, uc, "hi"); code != http.StatusNotFound {
		t.Errorf("a model that is off for users: %d", code)
	}
	if code, b := admin.do("PUT", "/api/cloud/models", map[string]bool{"glm-5": true}); code != http.StatusOK {
		t.Fatalf("models: %d %s", code, b)
	}
	if v := view(user); len(v.Models) != 1 || v.Models[0].ID != "glm-5" {
		t.Fatalf("user's models: %+v", v.Models)
	}
	other := chatOn(user, "gpt-oss-120b")
	if code, _ := send(user, other, "hi"); code != http.StatusNotFound {
		t.Errorf("a model the admin didn't switch on: %d", code)
	}

	// The reply is counted against the user's limit and max_tokens is
	// lowered to what is left (never under 256).
	if code, b := send(user, uc, "hi"); code != http.StatusCreated {
		t.Fatalf("user with access: %d %s", code, b)
	}
	if v := wait(user, uc); v.Status != store.VariantDone {
		t.Fatalf("reply: %+v", v)
	}
	if mt := rig.fc.Bodies()[0]["max_tokens"]; mt != float64(256) {
		t.Errorf("max_tokens with 100 left: %v", mt)
	}
	fakes.WaitFor(t, 5*time.Second, "title counted", func() bool { return view(user).Mine.Used == 56 })
	// 56 of 100 used: the next reply (28 more with its title... ) still runs,
	// then the limit is reached and nothing is sent.
	uc2 := chatOn(user, "glm-5")
	send(user, uc2, "hi")
	wait(user, uc2)
	fakes.WaitFor(t, 5*time.Second, "second reply counted", func() bool { return view(user).Mine.Used >= 100 })
	before := len(rig.fc.Bodies())
	code, msg := send(user, uc2, "more")
	if code != http.StatusTooManyRequests || !strings.Contains(msg, "You've used your 100 cloud tokens for this week") || !strings.Contains(msg, "on Monday") {
		t.Errorf("over the limit: %d %s", code, msg)
	}
	if len(rig.fc.Bodies()) != before {
		t.Error("a request went out over the limit")
	}
	if v := view(user); v.Left == nil || *v.Left != 0 {
		t.Errorf("left: %+v", v.Left)
	}
	// The local model still works.
	lc := user.newChat()
	if code, _ := user.do("POST", "/api/chats/"+lc.ID+"/messages", map[string]any{"content": "hi"}); code != http.StatusCreated {
		t.Errorf("local model over the cloud limit: %d", code)
	}

	// A new week starts the limit again.
	rig.ws.cloud.Now = func() time.Time { return time.Now().AddDate(0, 0, 8) }
	if code, _ := send(user, uc2, "more"); code != http.StatusCreated {
		t.Errorf("new period: %d", code)
	}
	wait(user, uc2)
	rig.ws.cloud.Now = time.Now

	// The admin has no limit of their own, but the server's budget stops them too.
	ac := chatOn(admin, "gpt-oss-120b")
	if code, b := send(admin, ac, "hi"); code != http.StatusCreated {
		t.Fatalf("admin: %d %s", code, b)
	}
	wait(admin, ac)
	if code, b := admin.do("PUT", "/api/cloud/budget", map[string]any{"limit_tokens": 10, "limit_period": "month", "user_tokens": 5000, "user_period": "day"}); code != http.StatusOK {
		t.Fatalf("budget: %d %s", code, b)
	}
	code, msg = send(admin, ac, "more")
	if code != http.StatusTooManyRequests || !strings.Contains(msg, "This server's cloud budget") {
		t.Errorf("server budget: %d %s", code, msg)
	}
	av := view(admin)
	if av.Server == nil || av.Server.Tokens != 10 || av.UserTokens != 5000 || av.UserPeriod != "day" || !av.Access[ann.ID].Enabled || av.Access[ann.ID].Tokens != 100 {
		t.Errorf("admin view: %+v", av)
	}
	if code, _ := admin.do("PUT", "/api/cloud/budget", map[string]any{"limit_tokens": 0, "limit_period": "year"}); code != http.StatusBadRequest {
		t.Errorf("a bad period: %d", code)
	}

	// Access off again; a removed account takes its access row with it.
	if code, _ := admin.do("PUT", "/api/cloud/access/"+ann.ID, map[string]any{"enabled": false}); code != http.StatusOK {
		t.Fatal("access off")
	}
	if v := view(user); v.Available {
		t.Errorf("after access was taken away: %+v", v)
	}
	if code, _ := admin.do("DELETE", "/api/users/"+ann.ID, nil); code != http.StatusOK && code != http.StatusNoContent {
		t.Fatalf("remove account: %d", code)
	}
	if list, err := rig.ws.Chats.Store.CloudAccessList(); err != nil || len(list) != 0 {
		t.Errorf("access rows after the account was removed: %v %v", list, err)
	}
}

// TestCloudChangesOnlyThroughItsSection: the general settings call can't
// change the cloud; Settings' cloud section and an import can (with
// accounts, a new address needs the admin's password:
// TestSensitiveChangesNeedThePassword).
func TestCloudChangesOnlyThroughItsSection(t *testing.T) {
	ws, cfg := newTestServer(t)
	req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"ngl":5,"cloud":{"base_url":"https://evil.example/v1"}}`))
	ws.ServeHTTP(httptest.NewRecorder(), req)
	if cfg.Cloud != (config.CloudConf{}) {
		t.Errorf("settings API changed cloud: %+v", cfg.Cloud)
	}
	rr := postImport(t, ws, "server_bin: /bin/true\nallowed_hosts: [example.com]\ncloud:\n  base_url: https://other.example/v1\n")
	if rr.Code != http.StatusOK || cfg.Cloud.BaseURL != "https://other.example/v1" {
		t.Errorf("an import sets the cloud section: %d %s, cloud %+v", rr.Code, rr.Body, cfg.Cloud)
	}
	if rr := postImport(t, ws, "server_bin: /bin/true\nallowed_hosts: [example.com]\n"); rr.Code != http.StatusOK {
		t.Errorf("an import with the same cloud section should work: %d %s", rr.Code, rr.Body)
	}
	for in, ok := range map[string]bool{
		"https://api.tokenetic.ai/v1":     true,
		"https://openrouter.ai/api/v1":    true,
		"http://127.0.0.1:9000/v1":        true,
		"http://api.tokenetic.ai/v1":      false,
		"https://api.tokenetic.ai":        false,
		"https://u:p@api.tokenetic.ai/v1": false,
		"https://api.tokenetic.ai/v1?x=1": false,
		"ftp://api.tokenetic.ai/v1":       false,
	} {
		if err := (config.CloudConf{BaseURL: in}).Check(); (err == nil) != ok {
			t.Errorf("base_url %s: %v", in, err)
		}
	}
}

// A cloud model calls a tool: the tools go out in the cloud's form, and the
// next round sends the assistant's turn back with its reasoning_details as
// one item (the pieces of the stream joined, the signature kept).
func TestCloudToolRoundSendsReasoningDetailsBack(t *testing.T) {
	rig := newCloudRig(t)
	rig.ws.Chats.Tools.Add(testTools{tools: []tools.ChatTool{echoTool(config.ApproveAuto)}})
	rig.connect(t)
	round := 0
	rig.fc.Reply = func(w http.ResponseWriter, body map[string]any) bool {
		if body["stream"] != true {
			return false
		}
		round++
		if round > 1 {
			return false
		}
		piece := func(text, sig string) map[string]any {
			d := map[string]any{"type": "reasoning.text", "text": text, "format": "anthropic-claude-v1", "index": 0}
			if sig != "" {
				d["signature"] = sig
			}
			return map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{"reasoning": text, "reasoning_details": []any{d}}}}}
		}
		call := map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{"tool_calls": []map[string]any{
			{"index": 0, "id": "call_1", "type": "function", "function": map[string]any{"name": "echo", "arguments": `{"text":"hi"}`}}}}}}}
		fin := map[string]any{"choices": []map[string]any{{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}},
			"usage": map[string]any{"prompt_tokens": 30, "completion_tokens": 9}}
		var chunks []string
		for _, c := range []any{piece("I should ", ""), piece("call echo.", "sig-abc"), call, fin} {
			b, _ := json.Marshal(c)
			chunks = append(chunks, string(b))
		}
		sse(w, append(chunks, "[DONE]")...)
		return true
	}
	c := rig.cloudChat(t, "glm-5", `{"tools": {"test": true}}`)
	got := rig.say(t, c.ID, "use the tool")
	if got.Status != store.VariantDone || got.Content != "Hello from glm-5." || len(got.Steps) != 1 || got.Steps[0].Calls[0].Result != "echo: hi" {
		t.Fatalf("reply: %+v", got)
	}
	var streamed []map[string]any
	for _, b := range rig.fc.Bodies() {
		if b["stream"] == true {
			streamed = append(streamed, b)
		}
	}
	if len(streamed) != 2 {
		t.Fatalf("rounds: %d", len(streamed))
	}
	if tl, _ := streamed[0]["tools"].([]any); len(tl) != 1 {
		t.Errorf("tools in round one: %v", streamed[0]["tools"])
	}
	msgs, _ := streamed[1]["messages"].([]any)
	var asst map[string]any
	for _, m := range msgs {
		if mm, _ := m.(map[string]any); mm["role"] == "assistant" {
			asst = mm
		}
	}
	details, _ := asst["reasoning_details"].([]any)
	if len(details) != 1 {
		t.Fatalf("reasoning_details sent back: %v", asst)
	}
	d, _ := details[0].(map[string]any)
	if d["text"] != "I should call echo." || d["signature"] != "sig-abc" || d["type"] != "reasoning.text" || d["format"] != "anthropic-claude-v1" {
		t.Errorf("the item: %v", d)
	}
	if _, has := asst["reasoning_content"]; has {
		t.Errorf("llama-server's reasoning_content went to the cloud: %v", asst)
	}
	var stats chat.ReplyStats
	json.Unmarshal(got.Stats, &stats)
	if stats.Rounds != 2 || stats.Tokens != 17 {
		t.Errorf("stats: %+v", stats)
	}
}

// A project chat on a cloud model: the sources go with the chat request,
// and nothing is sent to the cloud just to be counted.
func TestCloudProjectChatNeverTokenizesInTheCloud(t *testing.T) {
	rig, tokenizes := newProjectRig(t, config.DocsConf{Enabled: true}, nil, 8192)
	fc := &fakes.FakeCloud{}
	srv := httptest.NewServer(fc)
	t.Cleanup(srv.Close)
	rig.ws.cloud = cloud.New(config.CloudConf{BaseURL: srv.URL + "/v1"}, rig.ws.Chats.Store)
	if resp, b := rig.do(t, "PUT", "/api/cloud/key", map[string]string{"key": fakes.FakeCloudKey}); resp.StatusCode != http.StatusOK {
		t.Fatalf("connect: %d %s", resp.StatusCode, b)
	}
	p := rig.mkProject(t, "Notes")
	text := "The MI50 has 32 GB of HBM2 memory. " + strings.Repeat("It runs llama.cpp well. ", 40)
	d := rig.addDoc(t, p.ID, docForm{name: "mi50.md", mime: "text/markdown", data: []byte(text)})
	rig.waitDoc(t, p.ID, d.ID)
	resp, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": cloud.Prefix + "glm-5", "project_id": p.ID})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("chat: %d %s", resp.StatusCode, b)
	}
	var c store.Chat
	json.Unmarshal(b, &c)
	if resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "How much memory?"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	if got := rig.waitReply(t, c.ID); got.Status != store.VariantDone {
		t.Fatalf("reply: %+v", got)
	}
	if n := tokenizes.Load(); n != 0 {
		t.Errorf("the local model tokenized %d times for a cloud reply", n)
	}
	for _, p := range fc.Paths() {
		if p != "GET /v1/models" && p != "POST /v1/chat/completions" {
			t.Errorf("unexpected cloud request %s", p)
		}
	}
	sent, _ := json.Marshal(fc.Bodies()[0])
	if !strings.Contains(string(sent), "32 GB of HBM2") {
		t.Errorf("the source didn't go with the request: %.300s", sent)
	}
}
