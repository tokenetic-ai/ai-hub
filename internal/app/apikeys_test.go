package app

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/openaiapi"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// keyReq sends a /v1 request with an API key to a rig's manager.
func keyReq(t *testing.T, base, method, path string, body any, key string) (*http.Response, []byte) {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case string:
		rd = strings.NewReader(b)
	default:
		j, _ := json.Marshal(b)
		rd = strings.NewReader(string(j))
	}
	req, _ := http.NewRequest(method, base+path, rd)
	req.Header.Set("Content-Type", "application/json")
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, b
}

// addServedInstance adds a running instance behind its own fake server.
func addServedInstance(t *testing.T, ws *WebServer, name string) {
	t.Helper()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"path": r.URL.Path, "model": body["model"], "served_by": name})
	}))
	t.Cleanup(up.Close)
	if err := ws.Mgr.AddInstance(config.InstanceConf{Name: name, Model: "/m.gguf", Port: portOf(t, up.URL), GPUIDs: []int{0}}); err != nil {
		t.Fatal(err)
	}
	setState(ws.Mgr.Get(name), supervisor.StateRunning)
}

// setAPIKeys sets the keys the way a config load or the settings API does.
func setAPIKeys(t *testing.T, ws *WebServer, keys ...config.APIKey) {
	t.Helper()
	clean, err := config.CleanAPIKeys(keys)
	if err != nil {
		t.Fatal(err)
	}
	ws.Cfg.Mu.Lock()
	ws.Cfg.APIKeys = clean
	ws.Cfg.Mu.Unlock()
}

// wantNoAccess checks OpenAI's answer for a model the key may not use.
func wantNoAccess(t *testing.T, what string, resp *http.Response, b []byte, model string) {
	t.Helper()
	e := wantAPIError(t, what, resp, b, http.StatusNotFound, "model_not_found")
	if want := fmt.Sprintf("The model `%s` does not exist or you do not have access to it.", model); e.Error.Message != want {
		t.Errorf("%s: message %q, want %q", what, e.Error.Message, want)
	}
}

func TestAPIKeyRestrictionFields(t *testing.T) {
	cfg, err := config.DecodeConfig([]byte(`server_bin: /bin/true
api_keys:
  - sk-plain
  - name: alice
    key: sk-alice
    models: [glm-4.5-air, " qwen* ", glm-4.5-air, ""]
    expires: 2027-01-31
    daily_tokens: 2000000
  - name: bob
    key: sk-bob
    expires: 2027-01-31T18:00:00+01:00
`))
	if err != nil || cfg.Validate() != nil {
		t.Fatalf("%v %v", err, cfg.Validate())
	}
	a, b := cfg.APIKeys[1], cfg.APIKeys[2]
	if fmt.Sprint(a.Models) != "[glm-4.5-air qwen*]" || a.Expires != "2027-01-31" || a.DailyTokens != 2000000 {
		t.Errorf("alice: %+v", a)
	}
	if want := time.Date(2027, 2, 1, 0, 0, 0, 0, time.Local); !a.Expiry().Equal(want) {
		t.Errorf("a date expires at the midnight after it: %v", a.Expiry())
	}
	if want := time.Date(2027, 1, 31, 17, 0, 0, 0, time.UTC); !b.Expiry().Equal(want) {
		t.Errorf("an RFC 3339 time is that moment: %v", b.Expiry())
	}
	out, _ := yaml.Marshal(cfg)
	if !strings.Contains(string(out), "    - sk-plain\n") || !strings.Contains(string(out), "daily_tokens: 2000000") {
		t.Errorf("a plain key stays a plain string, a restricted one a mapping:\n%s", out)
	}
	back, err := config.DecodeConfig(out)
	if err != nil || back.Validate() != nil || fmt.Sprint(back.APIKeys) != fmt.Sprint(cfg.APIKeys) {
		t.Errorf("round trip: %v\n%+v\n%+v", err, back.APIKeys, cfg.APIKeys)
	}
	for _, k := range []config.APIKey{{Key: "k", Models: []string{"c"}}, {Key: "k", Expires: "2027-01-31"}, {Key: "k", DailyTokens: 5}} {
		if v, _ := k.MarshalYAML(); v == "k" {
			t.Errorf("%+v was written as a plain string", k)
		}
	}

	for name, y := range map[string]string{
		"typo":          "api_keys:\n  - {key: sk-a, model: [c]}\n",
		"word date":     "api_keys:\n  - {key: sk-a, expires: tomorrow}\n",
		"no month 13":   "api_keys:\n  - {key: sk-a, expires: 2027-13-01}\n",
		"no zone":       "api_keys:\n  - {key: sk-a, expires: '2027-01-31T18:00:00'}\n",
		"bad pattern":   "api_keys:\n  - {key: sk-a, models: ['qwen[']}\n",
		"two lines":     "api_keys:\n  - {key: sk-a, models: [\"a\\nb\"]}\n",
		"negative cap":  "api_keys:\n  - {key: sk-a, daily_tokens: -1}\n",
		"too large cap": "api_keys:\n  - {key: sk-a, daily_tokens: 1000000000001}\n",
		"models string": "api_keys:\n  - {key: sk-a, models: c}\n",
	} {
		cfg, err := config.DecodeConfig([]byte("server_bin: /bin/true\n" + y))
		if err == nil {
			err = cfg.Validate()
		}
		if err == nil {
			t.Errorf("%s: accepted", name)
		}
	}

	ws, c := newTestServer(t)
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(
		`{"api_keys":["sk-old",{"name":"dave","key":"sk-dave","models":["c"," img* "],"expires":"2027-03-01","daily_tokens":5000}]}`)))
	if rr.Code != http.StatusOK {
		t.Fatalf("settings: %d %s", rr.Code, rr.Body)
	}
	d := c.APIKeys[1]
	if fmt.Sprint(d.Models) != "[c img*]" || d.Expires != "2027-03-01" || d.DailyTokens != 5000 || d.ExpiresAt.IsZero() {
		t.Errorf("keys from settings: %+v", d)
	}
	var s config.Settings
	_ = json.Unmarshal(rr.Body.Bytes(), &s)
	if got := (*s.APIKeys)[1]; fmt.Sprint(got.Models) != "[c img*]" || got.Expires != "2027-03-01" || got.DailyTokens != 5000 {
		t.Errorf("settings report the new fields: %s", rr.Body)
	}
	if strings.Contains(rr.Body.String(), `"sk-old","models"`) || strings.Contains(rr.Body.String(), `"expires":""`) {
		t.Errorf("unset fields stay out of the JSON: %s", rr.Body)
	}
	for name, body := range map[string]string{
		"date":    `{"api_keys":[{"key":"sk-x","expires":"31.01.2027"}]}`,
		"pattern": `{"api_keys":[{"key":"sk-x","models":["["]}]}`,
		"cap":     `{"api_keys":[{"key":"sk-x","daily_tokens":-5}]}`,
	} {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(body)))
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rr.Code, rr.Body)
		}
	}
	if len(c.APIKeys) != 2 {
		t.Errorf("a refused save changed the keys: %+v", c.APIKeys)
	}
}

func TestV1ExpiredKeys(t *testing.T) {
	vr := newV1Rig(t, nil)
	now := time.Now()
	yesterday, today := now.AddDate(0, 0, -1).Format(time.DateOnly), now.Format(time.DateOnly)
	setAPIKeys(t, vr.ws,
		config.APIKey{Name: "old", Key: "sk-old", Expires: yesterday},
		config.APIKey{Name: "today", Key: "sk-today", Expires: today},
		config.APIKey{Name: "hour", Key: "sk-hour", Expires: now.Add(-time.Hour).UTC().Format(time.RFC3339)},
		config.APIKey{Name: "later", Key: "sk-later", Expires: now.Add(time.Hour).Format(time.RFC3339)})
	chatSvc := `{"model":"c","messages":[]}`
	resp, b := keyReq(t, vr.srv.URL, "POST", "/v1/chat/completions", chatSvc, "sk-old")
	e := wantAPIError(t, "expired yesterday", resp, b, http.StatusUnauthorized, "invalid_api_key")
	if e.Error.Message != "This API key expired on "+yesterday+"." {
		t.Errorf("message: %q", e.Error.Message)
	}
	resp, b = keyReq(t, vr.srv.URL, "POST", "/v1/chat/completions", chatSvc, "sk-hour")
	e = wantAPIError(t, "expired an hour ago", resp, b, http.StatusUnauthorized, "invalid_api_key")
	if !strings.HasPrefix(e.Error.Message, "This API key expired at ") {
		t.Errorf("message: %q", e.Error.Message)
	}
	resp, b = keyReq(t, vr.srv.URL, "GET", "/v1/models", nil, "sk-old")
	wantAPIError(t, "an expired key lists nothing", resp, b, http.StatusUnauthorized, "invalid_api_key")
	for _, k := range []string{"sk-today", "sk-later"} {
		if resp, b := keyReq(t, vr.srv.URL, "POST", "/v1/chat/completions", chatSvc, k); resp.StatusCode != http.StatusOK {
			t.Errorf("%s still works: %d %s", k, resp.StatusCode, b)
		}
	}
	if resp, _ := keyReq(t, vr.srv.URL, "GET", "/v1/health", nil, "sk-old"); resp.StatusCode != http.StatusOK {
		t.Errorf("/v1/health takes no key: %d", resp.StatusCode)
	}
	if u := vr.ws.Usage.ForKeys(vr.ws.ApiKeyList(), time.Now()); u[0].Today.Requests != 0 {
		t.Errorf("a refused request isn't counted as use: %+v", u[0])
	}

	// From the internet an expired key counts as a wrong one.
	pub := fromInternet("203.0.113.30", map[string]string{"Authorization": "Bearer sk-old"})
	for i := 0; i < openaiapi.BadKeyLimit; i++ {
		resp, b := vr.req(t, "POST", "/v1/chat/completions", chatSvc, pub)
		wantAPIError(t, fmt.Sprintf("internet, expired %d", i), resp, b, http.StatusUnauthorized, "invalid_api_key")
	}
	resp, b = vr.req(t, "POST", "/v1/chat/completions", chatSvc, fromInternet("203.0.113.30", map[string]string{"Authorization": "Bearer sk-today"}))
	wantAPIError(t, "after many expired-key requests the address waits", resp, b, http.StatusTooManyRequests, "rate_limit_exceeded")

	// A client secret works only while the key that made it does.
	resp, b = keyReq(t, vr.srv.URL, "POST", "/v1/realtime/client_secrets", `{}`, "sk-later")
	ek, _ := decode(t, b)["value"].(string)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(ek, "ek_") {
		t.Fatalf("client secret: %d %s", resp.StatusCode, b)
	}
	if _, _, status := wsHandshake(t, vr.srv.URL, "/v1/realtime", "realtime, openai-insecure-api-key."+ek, ""); strings.Contains(status, "401") {
		t.Errorf("the secret of a valid key: %s", status)
	}
	setAPIKeys(t, vr.ws, config.APIKey{Name: "later", Key: "sk-later", Expires: yesterday})
	if _, _, status := wsHandshake(t, vr.srv.URL, "/v1/realtime", "realtime, openai-insecure-api-key."+ek, ""); !strings.Contains(status, "401") {
		t.Errorf("the secret of a key that has expired since: %s", status)
	}
}

func TestV1KeyAllowedModels(t *testing.T) {
	vr := newV1Rig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.URL.Path {
		case "/props":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"modalities": map[string]bool{"audio": true}})
		case "/v1/audio/transcriptions":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"text": "heard."})
		default:
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"path": r.URL.Path, "model": body["model"]})
		}
	})
	addServedInstance(t, vr.ws, "qwen-a")
	addServedInstance(t, vr.ws, "other")
	addInstance(t, vr.ws, "qwen-off", supervisor.StateStopped)
	setAPIKeys(t, vr.ws, config.APIKey{Name: "alice", Key: "sk-alice", Models: []string{"c", "qwen*"}}, config.APIKey{Name: "bob", Key: "sk-bob"})
	post := func(path, model, key string) (*http.Response, []byte) {
		t.Helper()
		return keyReq(t, vr.srv.URL, "POST", path, fmt.Sprintf(`{"model":%q,"messages":[],"input":"x","prompt":"x","query":"q","documents":["d"]}`, model), key)
	}
	for _, m := range []string{"c", "C", "qwen-a"} {
		if resp, b := post("/v1/chat/completions", m, "sk-alice"); resp.StatusCode != http.StatusOK {
			t.Errorf("alice may use %s: %d %s", m, resp.StatusCode, b)
		}
	}
	for _, p := range []string{"/v1/chat/completions", "/v1/completions", "/v1/embeddings", "/v1/responses", "/v1/responses/input_tokens", "/v1/responses/compact",
		"/v1/messages", "/v1/messages/count_tokens", "/v1/rerank", "/v1/reranking"} {
		resp, b := post(p, "other", "sk-alice")
		wantNoAccess(t, "alice, other, "+p, resp, b, "other")
	}
	resp, b := post("/v1/chat/completions", "gpt-4o", "sk-alice")
	wantNoAccess(t, "an unknown name answers the same", resp, b, "gpt-4o")
	resp, b = post("/v1/chat/completions", "qwen-off", "sk-alice")
	wantAPIError(t, "an allowed model that is stopped says so", resp, b, http.StatusNotFound, "model_not_found")
	if resp, b := post("/v1/chat/completions", "other", "sk-bob"); resp.StatusCode != http.StatusOK {
		t.Errorf("a key without models may use every one: %d %s", resp.StatusCode, b)
	}
	resp, b = post("/v1/chat/completions", "gpt-4o", "sk-bob")
	if e := wantAPIError(t, "bob, unknown", resp, b, http.StatusNotFound, "model_not_found"); !strings.Contains(e.Error.Message, "other") {
		t.Errorf("an unrestricted key hears which models run: %q", e.Error.Message)
	}

	// The fallback model must be allowed too.
	vr.ws.Cfg.Mu.Lock()
	vr.ws.Cfg.DefaultModel = "other"
	vr.ws.Cfg.Mu.Unlock()
	resp, b = post("/v1/chat/completions", "gpt-4o", "sk-alice")
	wantNoAccess(t, "a fallback the key may not use", resp, b, "gpt-4o")
	resp, b = post("/v1/chat/completions", "", "sk-alice")
	wantAPIError(t, "no model, fallback not allowed", resp, b, http.StatusBadRequest, "")
	if resp, b := post("/v1/chat/completions", "gpt-4o", "sk-bob"); resp.StatusCode != http.StatusOK || decode(t, b)["served_by"] != "other" {
		t.Errorf("bob falls back: %d %s", resp.StatusCode, b)
	}
	vr.ws.Cfg.Mu.Lock()
	vr.ws.Cfg.DefaultModel = "c"
	vr.ws.Cfg.Mu.Unlock()
	if resp, b := post("/v1/chat/completions", "gpt-4o", "sk-alice"); resp.StatusCode != http.StatusOK {
		t.Errorf("an allowed fallback: %d %s", resp.StatusCode, b)
	}
	vr.ws.Cfg.Mu.Lock()
	vr.ws.Cfg.DefaultModel = ""
	vr.ws.Cfg.Mu.Unlock()

	// Listing shows only what the key may use.
	_, b = keyReq(t, vr.srv.URL, "GET", "/v1/models", nil, "sk-alice")
	var list struct {
		Data []openaiapi.V1Model `json:"data"`
	}
	_ = json.Unmarshal(b, &list)
	var ids []string
	for _, m := range list.Data {
		ids = append(ids, m.ID)
	}
	if fmt.Sprint(ids) != "[c qwen-a]" {
		t.Errorf("alice's models: %v", ids)
	}
	_, b = keyReq(t, vr.srv.URL, "GET", "/v1/models", nil, "sk-bob")
	if !strings.Contains(string(b), `"other"`) {
		t.Errorf("bob's models: %s", b)
	}
	if resp, b := keyReq(t, vr.srv.URL, "GET", "/v1/models/qwen-a", nil, "sk-alice"); resp.StatusCode != http.StatusOK {
		t.Errorf("an allowed model: %d %s", resp.StatusCode, b)
	}
	for _, m := range []string{"other", "nope"} {
		resp, b := keyReq(t, vr.srv.URL, "GET", "/v1/models/"+m, nil, "sk-alice")
		wantNoAccess(t, "model "+m, resp, b, m)
	}
	if resp, b := keyReq(t, vr.srv.URL, "GET", "/v1/health?model=other", nil, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("health stays public and unfiltered: %d %s", resp.StatusCode, b)
	}

	// Transcription: a named model is checked; whisper-1 takes the first
	// allowed model that hears.
	wav := fakes.TestWAV(16000, 1, 1600)
	url := vr.srv.URL + "/v1/audio/transcriptions"
	authInfo := func(k string) map[string]string { return map[string]string{"Authorization": "Bearer " + k} }
	resp, b = multipartReq(t, url, map[string]string{"model": "other"}, map[string][]byte{"file": wav}, authInfo("sk-alice"))
	wantNoAccess(t, "transcription with other", resp, b, "other")
	if resp, b := multipartReq(t, url, map[string]string{"model": "whisper-1"}, map[string][]byte{"file": wav}, authInfo("sk-alice")); resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "heard.") {
		t.Errorf("whisper-1 for alice: %d %s", resp.StatusCode, b)
	}
	setAPIKeys(t, vr.ws, config.APIKey{Name: "carol", Key: "sk-carol", Models: []string{"other"}})
	resp, b = multipartReq(t, url, map[string]string{"model": "whisper-1"}, map[string][]byte{"file": wav}, authInfo("sk-carol"))
	if e := wantAPIError(t, "whisper-1 with no allowed model that hears", resp, b, http.StatusNotFound, "model_not_found"); !strings.Contains(e.Error.Message, "this API key") {
		t.Errorf("message: %q", e.Error.Message)
	}
	resp, b = multipartReq(t, vr.srv.URL+"/v1/audio/translations", map[string]string{"model": "c"}, map[string][]byte{"file": wav}, authInfo("sk-carol"))
	wantNoAccess(t, "translation with c", resp, b, "c")
}

func TestV1KeyAllowedModelsRealtime(t *testing.T) {
	vr := newV1Rig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if r.URL.Path == "/v1/realtime" {
			conn, brw, err := http.NewResponseController(w).Hijack()
			if err == nil {
				brw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
				brw.Flush()
				conn.Close()
			}
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"modalities": map[string]bool{"audio": true}})
	})
	addInstance(t, vr.ws, "other", supervisor.StateRunning)
	setAPIKeys(t, vr.ws, config.APIKey{Name: "alice", Key: "sk-alice", Models: []string{"c"}})
	proto := "realtime, openai-insecure-api-key."
	if _, _, status := wsHandshake(t, vr.srv.URL, "/v1/realtime?model=c", proto+"sk-alice", ""); !strings.Contains(status, "101") {
		t.Errorf("an allowed model: %s", status)
	}
	if _, _, status := wsHandshake(t, vr.srv.URL, "/v1/realtime?model=other", proto+"sk-alice", ""); !strings.Contains(status, "404") {
		t.Errorf("a model the key may not use: %s", status)
	}
	resp, b := keyReq(t, vr.srv.URL, "POST", "/v1/realtime/client_secrets", `{"session":{"type":"realtime","model":"other"}}`, "sk-alice")
	wantNoAccess(t, "a secret for another model", resp, b, "other")
	resp, b = keyReq(t, vr.srv.URL, "POST", "/v1/realtime/client_secrets", `{"session":{"type":"realtime","model":"c"}}`, "sk-alice")
	ek, _ := decode(t, b)["value"].(string)
	if resp.StatusCode != http.StatusOK || ek == "" {
		t.Fatalf("secret: %d %s", resp.StatusCode, b)
	}
	if _, _, status := wsHandshake(t, vr.srv.URL, "/v1/realtime", proto+ek, ""); !strings.Contains(status, "101") {
		t.Errorf("the secret's model: %s", status)
	}
	// The owner key's models are checked when the secret is used.
	setAPIKeys(t, vr.ws, config.APIKey{Name: "alice", Key: "sk-alice", Models: []string{"oth*"}})
	if _, _, status := wsHandshake(t, vr.srv.URL, "/v1/realtime", proto+ek, ""); !strings.Contains(status, "404") {
		t.Errorf("the secret's model, no longer allowed: %s", status)
	}
}

func TestV1KeyAllowedModelsResponsesWebSocket(t *testing.T) {
	f := &respFake{}
	vr := newStateRig(t, f)
	addInstance(t, vr.ws, "other", supervisor.StateRunning)
	setAPIKeys(t, vr.ws, config.APIKey{Name: "alice", Key: "sk-alice", Models: []string{"c"}})
	conn, br := wsDial(t, vr.srv.URL, "/v1/responses", "openai-insecure-api-key.sk-alice", "")
	defer conn.Close()
	wsSend(t, conn, `{"type":"response.create","model":"other","input":"hi"}`, false)
	var ev map[string]any
	json.Unmarshal(wsRecv(t, br), &ev)
	e, _ := ev["error"].(map[string]any)
	if ev["type"] != "error" || e["code"] != "model_not_found" {
		t.Errorf("a model the key may not use, over the WebSocket: %v", ev)
	}
	wsSend(t, conn, `{"type":"response.create","model":"c","input":"hi"}`, false)
	json.Unmarshal(wsRecv(t, br), &ev)
	if ev["type"] != "response.created" {
		t.Errorf("an allowed model: %v", ev)
	}
}

func TestV1KeyAllowedImageModels(t *testing.T) {
	ir := newImageRig(t, config.ImageModelConf{Model: "flux2-klein-4b"}, config.ImageModelConf{Name: "fast", Model: "z-image-turbo"})
	setAPIKeys(t, ir.ws, config.APIKey{Name: "alice", Key: "sk-alice", Models: []string{"fast"}}, config.APIKey{Name: "chat", Key: "sk-chat", Models: []string{"c"}})
	count := func(name string) int {
		sd := ir.sds[name]
		sd.Mu.Lock()
		defer sd.Mu.Unlock()
		return len(sd.Openai)
	}
	for _, m := range []string{"", "dall-e-3", "gpt-image-1", "fast", "z-image-turbo"} {
		before := count("fast")
		if resp, b := keyReq(t, ir.srv.URL, "POST", "/v1/images/generations", map[string]any{"model": m, "prompt": "x"}, "sk-alice"); resp.StatusCode != http.StatusOK || count("fast") != before+1 {
			t.Errorf("model %q goes to the first allowed image model: %d %s", m, resp.StatusCode, b)
		}
	}
	for _, m := range []string{"flux2-klein-4b", "sdxl"} {
		resp, b := keyReq(t, ir.srv.URL, "POST", "/v1/images/generations", map[string]any{"model": m, "prompt": "x"}, "sk-alice")
		wantNoAccess(t, "image model "+m, resp, b, m)
	}
	resp, b := keyReq(t, ir.srv.URL, "POST", "/v1/images/generations", map[string]any{"model": "dall-e-3", "prompt": "x"}, "sk-chat")
	wantNoAccess(t, "dall-e-3 with no image model allowed", resp, b, "dall-e-3")
	resp, b = keyReq(t, ir.srv.URL, "POST", "/v1/images/generations", map[string]any{"prompt": "x"}, "sk-chat")
	wantNoAccess(t, "no model with no image model allowed", resp, b, "dall-e-2")

	authInfo := map[string]string{"Authorization": "Bearer sk-alice"}
	resp, b = multipartReq(t, ir.srv.URL+"/v1/images/edits", map[string]string{"model": "flux2-klein-4b", "prompt": "x"}, map[string][]byte{"image": fakes.TinyPNG()}, authInfo)
	wantNoAccess(t, "an edit with a model the key may not use", resp, b, "flux2-klein-4b")
	resp, b = multipartReq(t, ir.srv.URL+"/v1/images/edits", map[string]string{"prompt": "x"}, map[string][]byte{"image": fakes.TinyPNG()}, authInfo)
	if e := wantAPIError(t, "the only allowed model doesn't edit", resp, b, http.StatusBadRequest, "model_not_supported"); strings.Contains(e.Error.Message, "flux2") {
		t.Errorf("the editors listed are the key's: %q", e.Error.Message)
	}
	resp, b = multipartReq(t, ir.srv.URL+"/v1/images/variations", nil, map[string][]byte{"image": fakes.TinyPNG()}, map[string]string{"Authorization": "Bearer sk-chat"})
	wantNoAccess(t, "variations with no image model allowed", resp, b, "dall-e-2")
}

func TestV1KeyAllowedVoices(t *testing.T) {
	sr := newSpeechRig(t, config.SpeechModelConf{Model: "lfm3-audio"}, config.SpeechModelConf{Model: "ming3-tts"})
	noFFmpeg(t)
	setAPIKeys(t, sr.ws, config.APIKey{Name: "alice", Key: "sk-alice", Models: []string{"c", "ming3-tts"}}, config.APIKey{Name: "chat", Key: "sk-chat", Models: []string{"c"}})
	speak := func(model, key string) (*http.Response, []byte) {
		t.Helper()
		return keyReq(t, sr.srv.URL, "POST", "/v1/audio/speech", map[string]any{"model": model, "input": "Hello there, " + model + ".", "voice": "alloy", "response_format": "wav"}, key)
	}
	for _, m := range []string{"tts-1", "", "ming3-tts"} {
		before := len(sr.fakes["ming3-tts"].Calls())
		if resp, b := speak(m, "sk-alice"); resp.StatusCode != http.StatusOK || len(sr.fakes["ming3-tts"].Calls()) == before {
			t.Errorf("model %q goes to the first allowed voice: %d %.200s", m, resp.StatusCode, b)
		}
	}
	for _, m := range []string{"lfm3-audio", "nope"} {
		resp, b := speak(m, "sk-alice")
		wantNoAccess(t, "voice "+m, resp, b, m)
	}
	resp, b := speak("tts-1", "sk-chat")
	wantNoAccess(t, "tts-1 with no voice allowed", resp, b, "tts-1")

	chatSvc := map[string]any{"model": "c", "modalities": []string{"text", "audio"}, "audio": map[string]any{"voice": "alloy", "format": "wav"},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}}
	resp, b = keyReq(t, sr.srv.URL, "POST", "/v1/chat/completions", chatSvc, "sk-chat")
	if e := wantAPIError(t, "a spoken reply with no voice allowed", resp, b, http.StatusBadRequest, ""); e.Error.Param == nil || *e.Error.Param != "modalities" {
		t.Errorf("param: %s", b)
	}
	before := len(sr.fakes["ming3-tts"].Calls())
	if resp, b := keyReq(t, sr.srv.URL, "POST", "/v1/chat/completions", chatSvc, "sk-alice"); resp.StatusCode != http.StatusOK || len(sr.fakes["ming3-tts"].Calls()) == before {
		t.Errorf("a spoken reply uses the key's voice: %d %.300s", resp.StatusCode, b)
	}
}

func TestAPIUsageToday(t *testing.T) {
	vr := newV1Rig(t, nil)
	u := vr.ws.Usage
	day1 := time.Date(2027, 3, 10, 12, 0, 0, 0, time.Local)
	u.Record("k1", 100, 20, day1)
	u.Record("k2", 5, 5, day1)
	u.Record("k1", 1, 1, day1.AddDate(0, 0, -1))
	if got := u.Today("k1", day1); got != 120 {
		t.Errorf("in memory: %d", got)
	}
	u.Flush()
	if got := u.Today("k1", day1); got != 120 {
		t.Errorf("written: %d", got)
	}
	u.Record("k1", 10, 0, day1)
	if got := u.Today("k1", day1); got != 130 {
		t.Errorf("written + in memory: %d", got)
	}
	if got := u.Today("k1", day1.AddDate(0, 0, 1)); got != 0 {
		t.Errorf("the next day starts at 0: %d", got)
	}
	if got := u.Today("nobody", day1); got != 0 {
		t.Errorf("an unused key: %d", got)
	}
}

func TestV1DailyTokenCap(t *testing.T) {
	vr := newV1Rig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 7, "completion_tokens": 3}})
	})
	setAPIKeys(t, vr.ws, config.APIKey{Name: "capped", Key: "sk-capped", DailyTokens: 15}, config.APIKey{Name: "free", Key: "sk-free"})
	day1 := time.Date(2027, 3, 10, 12, 0, 0, 0, time.Local)
	vr.ws.Usage.Fixed.Store(&day1)
	chatSvc := `{"model":"c","messages":[]}`
	for i := 0; i < 2; i++ {
		if resp, b := keyReq(t, vr.srv.URL, "POST", "/v1/chat/completions", chatSvc, "sk-capped"); resp.StatusCode != http.StatusOK {
			t.Fatalf("request %d under the cap: %d %s", i, resp.StatusCode, b)
		}
	}
	over := func(when string) {
		t.Helper()
		resp, b := keyReq(t, vr.srv.URL, "POST", "/v1/chat/completions", chatSvc, "sk-capped")
		e := wantAPIError(t, when, resp, b, http.StatusTooManyRequests, "insufficient_quota")
		if e.Error.Type != "insufficient_quota" || e.Error.Message != "This key has used its 15 tokens for today; the limit resets at midnight (server time)." {
			t.Errorf("%s: %s", when, b)
		}
		if ra, _ := strconv.Atoi(resp.Header.Get("Retry-After")); ra != 12*3600 {
			t.Errorf("%s: Retry-After %q, want the seconds to midnight", when, resp.Header.Get("Retry-After"))
		}
	}
	over("over the cap (20 of 15: the second request overshot)")
	if resp, b := keyReq(t, vr.srv.URL, "GET", "/v1/models", nil, "sk-capped"); resp.StatusCode != http.StatusOK {
		t.Errorf("listing models isn't model work: %d %s", resp.StatusCode, b)
	}
	if resp, b := keyReq(t, vr.srv.URL, "POST", "/v1/chat/completions", chatSvc, "sk-free"); resp.StatusCode != http.StatusOK {
		t.Errorf("another key: %d %s", resp.StatusCode, b)
	}
	vr.ws.Usage.Flush()
	over("the written count")
	if u := vr.ws.Usage.ForKeys(vr.ws.ApiKeyList(), day1); u[0].Today.Requests != 3 {
		t.Errorf("refused requests aren't counted (two chats and the list are): %+v", u[0])
	}
	day2 := day1.Add(13 * time.Hour)
	vr.ws.Usage.Fixed.Store(&day2)
	if resp, b := keyReq(t, vr.srv.URL, "POST", "/v1/chat/completions", chatSvc, "sk-capped"); resp.StatusCode != http.StatusOK {
		t.Errorf("the next day: %d %s", resp.StatusCode, b)
	}

	// The dashboard shows today's use against the cap.
	_, b := vr.do(t, "GET", "/api/dashboard?range=24h", nil)
	if !strings.Contains(string(b), `"daily_tokens":15`) {
		t.Errorf("dashboard keys: %s", b)
	}
}
