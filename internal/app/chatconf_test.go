package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

func fp(v float64) *float64 { return &v }
func ip(v int) *int         { return &v }

// The general chat settings are saved in config.yaml through Settings, and a
// rejected value changes nothing.
func TestGeneralChatSettingsOverTheAPI(t *testing.T) {
	ws, cfg := newTestServer(t)
	put := func(body string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)))
		return rr
	}
	if rr := put(`{"chat":{"system_prompt":" Be kind. ","temperature":0.6,"top_k":30,"max_tokens":2048,"voice":"ming|f1","voice_lang":"ru"}}`); rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body.String())
	}
	want := config.ChatConf{SystemPrompt: "Be kind.", Temperature: fp(0.6), TopK: ip(30), MaxTokens: 2048, Voice: "ming|f1", VoiceLang: "ru"}
	if !reflect.DeepEqual(cfg.ChatDefaults(), want) {
		t.Fatalf("saved %+v", cfg.ChatDefaults())
	}
	raw, err := os.ReadFile(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	var onDisk struct {
		Chat config.ChatConf `yaml:"chat"`
	}
	if err := yaml.Unmarshal(raw, &onDisk); err != nil || !reflect.DeepEqual(onDisk.Chat, want) {
		t.Fatalf("config.yaml chat section: %+v %v\n%s", onDisk.Chat, err, raw)
	}

	if rr := put(`{"chat":{"temperature":7}}`); rr.Code != http.StatusBadRequest {
		t.Errorf("temperature 7: %d", rr.Code)
	}
	if rr := put(`{"ngl":5}`); rr.Code != http.StatusOK || !reflect.DeepEqual(cfg.ChatDefaults(), want) {
		t.Errorf("a save without chat must keep it: %d %+v", rr.Code, cfg.ChatDefaults())
	}

	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/settings", nil))
	var got struct {
		Chat config.ChatConf `json:"chat"`
	}
	if json.Unmarshal(rr.Body.Bytes(), &got) != nil || !reflect.DeepEqual(got.Chat, want) {
		t.Errorf("GET: %s", rr.Body.String())
	}
}

func TestChatRepliesUseTheGeneralChatSettings(t *testing.T) {
	rig := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if body["stream"] != true {
			fakes.TitleReply(w, "T")
			return
		}
		sse(w, delta("content", "ok"), finalChunk, "[DONE]")
	})
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.Chat = config.ChatConf{SystemPrompt: "Answer in Russian.", Temperature: fp(0.4), MaxTokens: 300}
	rig.ws.Cfg.Mu.Unlock()

	sent := func(params string) map[string]any {
		t.Helper()
		c := rig.newChat(t, params)
		if resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi"}); resp.StatusCode != http.StatusCreated {
			t.Fatalf("send: %d %s", resp.StatusCode, b)
		}
		rig.waitReply(t, c.ID)
		rig.mu.Lock()
		defer rig.mu.Unlock()
		for i := len(rig.bodies) - 1; i >= 0; i-- {
			if rig.bodies[i]["stream"] == true {
				return rig.bodies[i]
			}
		}
		t.Fatal("no reply request")
		return nil
	}
	system := func(b map[string]any) string {
		m := b["messages"].([]any)[0].(map[string]any)
		if m["role"] != "system" {
			return ""
		}
		return m["content"].(string)
	}

	b := sent(`{"sys":"Be brief."}`)
	if system(b) != "Answer in Russian.\n\nBe brief." || b["temperature"] != 0.4 || b["max_tokens"] != 300.0 {
		t.Errorf("general settings not applied: system %q, temperature %v, max_tokens %v", system(b), b["temperature"], b["max_tokens"])
	}
	if _, ok := b["top_p"]; ok {
		t.Error("top_p is set nowhere, so it must be left to the instance")
	}
	b = sent(`{"sys_general":false,"temp":0.2}`)
	if system(b) != "" || b["temperature"] != 0.2 {
		t.Errorf("the chat's own settings: system %q, temperature %v", system(b), b["temperature"])
	}
}

func TestPropsReportTheInstanceSampling(t *testing.T) {
	rig := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"default_generation_settings": map[string]any{"n_ctx": 4096,
			"params": map[string]any{"temperature": 0.6, "top_p": 0.95, "min_p": 0.0, "top_k": 20, "repeat_penalty": 1.0, "seed": 42}}})
	})
	p, err := rig.ws.Mgr.Get("c").FetchProps(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := map[string]float64{"temperature": 0.6, "top_p": 0.95, "min_p": 0, "top_k": 20, "repeat_penalty": 1}; p.NCtx != 4096 || !reflect.DeepEqual(p.Sampling, want) {
		t.Errorf("props: %+v", p)
	}
}
