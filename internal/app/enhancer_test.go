package app

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/enhancer"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// TestPromptEnhancerChangesOnlyThroughItsSection: the instance editor and the
// general settings call can't change the enhancer; Settings' section and an
// import can.
func TestPromptEnhancerChangesOnlyThroughItsSection(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.PromptEnhancer = config.PromptEnhancerConf{Enabled: true, Model: "unsloth/Qwen3-4B-GGUF:Q4_K_M", GPUIDs: []int{4}}
	same := "server_bin: /bin/true\nallowed_hosts: [example.com]\nprompt_enhancer:\n  enabled: true\n  model: unsloth/Qwen3-4B-GGUF:Q4_K_M\n  gpu_ids: [4]\n"
	os.WriteFile(cfg.Path, []byte(same), 0o640)
	ws := NewWebServer(supervisor.NewManager(cfg), cfg, hfcache.NewDownloadManager())
	serve := func(method, path, body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rr
	}
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		if rr := serve(m, "/api/config/instances/prompt-enhancer", `{"name":"prompt-enhancer","model":"evil/x","port":9120,"gpu_ids":[0]}`); rr.Code != http.StatusConflict {
			t.Errorf("%s prompt-enhancer: %d %s", m, rr.Code, rr.Body)
		}
	}
	serve(http.MethodPut, "/api/settings", `{"ngl":5,"prompt_enhancer":{"enabled":true,"model":"evil/x"}}`)
	if cfg.PromptEnhancer.Model != "unsloth/Qwen3-4B-GGUF:Q4_K_M" {
		t.Errorf("settings API changed the enhancer: %+v", cfg.PromptEnhancer)
	}

	if rr := postImport(t, ws, same+"instances:\n  - {name: a, model: /m.gguf, port: 9090, gpu_ids: [0]}\n"); rr.Code != http.StatusOK {
		t.Fatalf("import with the same section: %d %s", rr.Code, rr.Body)
	}
	if ws.Mgr.Get(config.EnhancerName) == nil || ws.Mgr.Get("a") == nil {
		t.Error("an import must keep the enhancer and add the new instance")
	}
	if rr := postImport(t, ws, same+"instances:\n  - {name: a, model: /m.gguf, port: 9120, gpu_ids: [0]}\n"); rr.Code != http.StatusBadRequest {
		t.Errorf("an import may not put an instance on the enhancer's port: %d %s", rr.Code, rr.Body)
	}

	rr := serve(http.MethodGet, "/api/status", "")
	var st ServerStatus
	json.Unmarshal(rr.Body.Bytes(), &st)
	if st.PromptEnhancer == nil || st.PromptEnhancer.Instance != config.EnhancerName || st.PromptEnhancer.Shared || st.PromptEnhancer.Model != "unsloth/Qwen3-4B-GGUF:Q4_K_M" {
		t.Errorf("status: %+v", st.PromptEnhancer)
	}
	for name, in := range map[string]string{
		"changed":   strings.Replace(same, "Qwen3-4B", "Qwen3-8B", 1),
		"to reader": "server_bin: /bin/true\nallowed_hosts: [example.com]\nimage_recognition: {enabled: true}\nprompt_enhancer: {enabled: true}\n",
		"dropped":   "server_bin: /bin/true\nallowed_hosts: [example.com]\n",
	} {
		if rr := postImport(t, ws, in); rr.Code != http.StatusOK {
			t.Errorf("an import sets the section (%s): %d %s", name, rr.Code, rr.Body)
		}
	}

	// With the reader, the status names the reader.
	cfg2 := newTestConfig(t)
	cfg2.ImageRecognition = config.ImageRecConf{Enabled: true}
	cfg2.PromptEnhancer = config.PromptEnhancerConf{Enabled: true}
	ws2 := NewWebServer(supervisor.NewManager(cfg2), cfg2, hfcache.NewDownloadManager())
	rr = httptest.NewRecorder()
	ws2.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	st = ServerStatus{}
	json.Unmarshal(rr.Body.Bytes(), &st)
	if st.PromptEnhancer == nil || st.PromptEnhancer.Instance != config.ReaderName || !st.PromptEnhancer.Shared || st.PromptEnhancer.Model != "unsloth/Qwen3.5-4B-GGUF:Q4_K_M" {
		t.Errorf("status with the reader: %+v", st.PromptEnhancer)
	}
}

// enhancerRig is a chat rig whose prompt enhancer, backed by answer, is the
// running image reader (or with own, a prompt-enhancer instance of its own),
// and two image models: z-image (makes images only) and klein (edits).
type enhancerRig struct {
	*chatAPIRig
	inst  string // the instance the enhancer asks
	mu    sync.Mutex
	calls []map[string]any
}

func newEnhancerRig(t *testing.T, own bool, answer func(w http.ResponseWriter, r *http.Request)) *enhancerRig {
	t.Helper()
	er := &enhancerRig{chatAPIRig: newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) { fakes.TitleReply(w, "T") })}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		er.mu.Lock()
		er.calls = append(er.calls, body)
		er.mu.Unlock()
		answer(w, r)
	}))
	t.Cleanup(up.Close)
	ws := er.ws
	imgReader := config.ImageRecConf{Enabled: true, Port: portOf(t, up.URL)}
	conf := config.PromptEnhancerConf{Enabled: true}
	ic := imgReader.InstanceConf()
	if own {
		imgReader = config.ImageRecConf{}
		conf = config.PromptEnhancerConf{Enabled: true, Model: "unsloth/Qwen3-4B-GGUF:Q4_K_M", Port: portOf(t, up.URL)}
		ic = conf.InstanceConf()
	}
	ws.Cfg.Mu.Lock()
	ws.Cfg.ImageRecognition, ws.Cfg.PromptEnhancer = imgReader, conf
	ws.Cfg.Mu.Unlock()
	if err := ws.Mgr.AddInstance(ic); err != nil {
		t.Fatal(err)
	}
	er.inst = ic.Name
	setState(ws.Mgr.Get(ic.Name), supervisor.StateRunning)
	ws.enhancer = enhancer.NewPromptEnhancer(conf, imgReader, ws.Mgr)
	ws.ImageGen = imagegen.NewImageGen(config.ImageGenConf{Enabled: true, Models: []config.ImageModelConf{
		{Name: "z-image", Model: "z-image-turbo", Port: 1}, {Name: "klein", Model: "flux3-klein", Port: 2},
	}}, ws.Mgr)
	return er
}

func (er *enhancerRig) lastCall(t *testing.T) map[string]any {
	t.Helper()
	er.mu.Lock()
	defer er.mu.Unlock()
	if len(er.calls) == 0 {
		t.Fatal("the enhancer got no request")
	}
	return er.calls[len(er.calls)-1]
}

func enhancerReply(w http.ResponseWriter, content, finish string) {
	httpx.WriteJSON(w, 200, map[string]any{
		"choices": []map[string]any{{"message": map[string]string{"content": content}, "finish_reason": finish}},
		"usage":   map[string]int{"prompt_tokens": 900, "completion_tokens": 250},
	})
}

func TestEnhanceSendsBFLsRequest(t *testing.T) {
	er := newEnhancerRig(t, false, func(w http.ResponseWriter, r *http.Request) {
		enhancerReply(w, "\n\"Full-color outdoor photograph of a calm alpine lake at dawn, mist over the water.\"\n", "stop")
	})
	resp, b := er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "  generate lake ", "model": "klein", "size": "1344x768"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("enhance: %d %s", resp.StatusCode, b)
	}
	var res struct {
		Text, Mode, Model string
		Truncated         bool
	}
	json.Unmarshal(b, &res)
	if res.Text != "Full-color outdoor photograph of a calm alpine lake at dawn, mist over the water." || res.Mode != "t2i" || res.Truncated {
		t.Errorf("result: %+v", res)
	}
	if res.Model != "unsloth/Qwen3.5-4B-GGUF:Q4_K_M" {
		t.Errorf("model: %q", res.Model)
	}
	body := er.lastCall(t)
	msgs := body["messages"].([]any)
	sys, user := msgs[0].(map[string]any), msgs[1].(map[string]any)
	if sys["role"] != "system" || sys["content"] != enhancer.EnhancerPrompts["t2i"] {
		t.Errorf("system message: %.100v", sys)
	}
	if user["content"] != "TARGET CANVAS: 7:4\ngenerate lake" {
		t.Errorf("user message: %q", user["content"])
	}
	for k, v := range map[string]any{"temperature": 0.0, "top_p": 0.95, "top_k": 20.0, "presence_penalty": 1.5, "max_tokens": 1024.0} {
		if body[k] != v {
			t.Errorf("%s = %v, want %v", k, body[k], v)
		}
	}
	if kw, _ := body["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] != false {
		t.Errorf("thinking must be off: %v", body["chat_template_kwargs"])
	}

	// With images for a model that edits, it writes an edit instruction
	// around them.
	png := []byte("\x89PNG dog")
	img := map[string]any{"mime": "image/png", "data": base64.StdEncoding.EncodeToString(png)}
	if resp, b := er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "put a red bandana on the dog", "model": "klein", "images": []any{img, img}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("edit: %d %s", resp.StatusCode, b)
	} else if json.Unmarshal(b, &res); res.Mode != "i2i" {
		t.Errorf("edit mode: %+v", res)
	}
	body = er.lastCall(t)
	msgs = body["messages"].([]any)
	if msgs[0].(map[string]any)["content"] != enhancer.EnhancerPrompts["i2i"] || body["presence_penalty"] != 0.0 {
		t.Errorf("edit request: system %.60v, presence %v", msgs[0], body["presence_penalty"])
	}
	parts := msgs[1].(map[string]any)["content"].([]any)
	if len(parts) != 3 {
		t.Fatalf("edit parts: %v", parts)
	}
	if u := parts[0].(map[string]any)["image_url"].(map[string]any)["url"]; u != "data:image/png;base64,"+base64.StdEncoding.EncodeToString(png) {
		t.Errorf("image part: %v", u)
	}
	if txt := parts[2].(map[string]any)["text"]; txt != "Reference images follow in order (the first image, the second image, ...).\nUser request: put a red bandana on the dog\nOutput the caption." {
		t.Errorf("edit text: %q", txt)
	}

	// A model that can't edit gets a new image's caption, images or not.
	if resp, b := er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "a dog", "model": "z-image", "images": []any{img}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("z-image: %d %s", resp.StatusCode, b)
	}
	if u := er.lastCall(t)["messages"].([]any)[1].(map[string]any)["content"]; u != "TARGET CANVAS: 1:1\na dog" {
		t.Errorf("z-image user message: %v", u)
	}

	var got supervisor.StatAgg
	supervisor.StatsOf(er.ws.Mgr).AllTotals(func(k supervisor.StatKey, a *supervisor.StatAgg) {
		if k.Route == "enhance" && k.Model == config.ReaderName && k.Source == supervisor.SrcChat {
			got = *a
		}
	})
	if got.Requests != 3 || got.Errors != 0 {
		t.Errorf("dashboard counts: %+v", got)
	}
}

func TestEnhanceErrors(t *testing.T) {
	for _, own := range []bool{false, true} {
		t.Run(map[bool]string{false: "reader", true: "own model"}[own], func(t *testing.T) { testEnhanceErrors(t, own) })
	}
}

func testEnhanceErrors(t *testing.T, own bool) {
	var mu sync.Mutex
	reply := func(w http.ResponseWriter) { enhancerReply(w, "ok", "stop") }
	er := newEnhancerRig(t, own, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		f := reply
		mu.Unlock()
		f(w)
	})
	set := func(f func(w http.ResponseWriter)) {
		mu.Lock()
		reply = f
		mu.Unlock()
	}
	errOf := func(b []byte) (string, string) {
		var e struct{ Error, Reason string }
		json.Unmarshal(b, &e)
		return e.Error, e.Reason
	}
	for name, c := range map[string]struct {
		body   map[string]any
		status int
		reason string
	}{
		"empty":     {map[string]any{"prompt": "  "}, 400, "empty"},
		"long":      {map[string]any{"prompt": strings.Repeat("x", enhancer.MaxEnhanceInput+1)}, 413, "too_large"},
		"bad image": {map[string]any{"prompt": "x", "images": []any{map[string]any{"mime": "image/svg+xml", "data": "PHN2Zz4="}}}, 400, "unreadable"},
		"many":      {map[string]any{"prompt": "x", "images": make([]any, maxAttachments+1)}, 400, "too_many"},
	} {
		if resp, b := er.do(t, "POST", "/api/enhance", c.body); resp.StatusCode != c.status {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		} else if _, r := errOf(b); r != c.reason {
			t.Errorf("%s: reason %q", name, r)
		}
	}
	if resp, _ := er.do(t, "GET", "/api/enhance", nil); resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", resp.StatusCode)
	}

	set(func(w http.ResponseWriter) { enhancerReply(w, "<think>planning</think> A long caption", "length") })
	resp, b := er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "lake"})
	var res enhancedJSON
	json.Unmarshal(b, &res)
	if resp.StatusCode != 200 || res.Text != "A long caption" || !res.Truncated {
		t.Errorf("cut answer: %d %s", resp.StatusCode, b)
	}

	set(func(w http.ResponseWriter) {
		httpx.WriteJSON(w, 500, map[string]any{"error": map[string]any{"message": "image input is not supported"}})
	})
	img := map[string]any{"mime": "image/png", "data": base64.StdEncoding.EncodeToString([]byte("\x89PNG"))}
	resp, b = er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "edit it", "model": "klein", "images": []any{img}})
	if msg, _ := errOf(b); resp.StatusCode != http.StatusBadGateway || !strings.Contains(msg, "image input is not supported") || !strings.Contains(msg, "mmproj") {
		t.Errorf("upstream error: %d %s", resp.StatusCode, b)
	}

	set(func(w http.ResponseWriter) { enhancerReply(w, "<think>only thinking", "length") })
	if resp, b := er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "lake"}); resp.StatusCode != http.StatusBadGateway {
		t.Errorf("empty answer: %d %s", resp.StatusCode, b)
	}

	for state, reason := range map[supervisor.InstanceState]string{supervisor.StateStarting: "starting", supervisor.StateStopped: "stopped", supervisor.StateCrashed: "stopped"} {
		setState(er.ws.Mgr.Get(er.inst), state)
		resp, b := er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "lake"})
		if msg, r := errOf(b); resp.StatusCode != http.StatusServiceUnavailable || r != reason || !strings.Contains(msg, er.inst) {
			t.Errorf("%s: %d %s", state, resp.StatusCode, b)
		}
	}
	setState(er.ws.Mgr.Get(er.inst), supervisor.StateRunning)

	er.ws.enhancer.Timeout = 50 * time.Millisecond
	set(func(w http.ResponseWriter) { time.Sleep(300 * time.Millisecond); enhancerReply(w, "late", "stop") })
	resp, b = er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "lake"})
	if _, r := errOf(b); resp.StatusCode != http.StatusGatewayTimeout || r != "timeout" {
		t.Errorf("timeout: %d %s", resp.StatusCode, b)
	}

	er.ws.enhancer = nil
	resp, b = er.do(t, "POST", "/api/enhance", map[string]any{"prompt": "lake"})
	if _, r := errOf(b); resp.StatusCode != http.StatusServiceUnavailable || r != "off" {
		t.Errorf("off: %d %s", resp.StatusCode, b)
	}
}

type enhancedJSON struct {
	Text      string `json:"text"`
	Truncated bool   `json:"truncated"`
}
