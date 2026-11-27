package app

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/openaiapi"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// newOnDemandV1Rig is /v1 over real HTTP in front of one on-request model
// "od" (see newOnDemandChatRig), with fast keep-alive comments.
func newOnDemandV1Rig(t *testing.T, loadDelay string, needMB int64) (*v1Rig, *schedRig) {
	t.Helper()
	oldAfter, oldEvery := openaiapi.KeepAliveAfter, openaiapi.KeepAliveEvery
	openaiapi.KeepAliveAfter, openaiapi.KeepAliveEvery = 50*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { openaiapi.KeepAliveAfter, openaiapi.KeepAliveEvery = oldAfter, oldEvery })
	rig, r := newOnDemandChatRig(t, loadDelay, needMB)
	return &v1Rig{chatAPIRig: rig}, r
}

func TestV1LoadsASleepingModel(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "300ms", 1000)
	resp, b := vr.req(t, "POST", "/v1/chat/completions", `{"model":"od","messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "Fake reply") {
		t.Fatalf("chat to a sleeping model: %d %s", resp.StatusCode, b)
	}
	if r.state("od") != supervisor.StateRunning || r.starts("od") != 1 {
		t.Errorf("od %s, %d starts", r.state("od"), r.starts("od"))
	}
	if s := r.odState("od"); s.Inflight != 0 || s.Waiting != 0 {
		t.Errorf("released after the answer: %+v", s)
	}
	if ev := r.events(supervisor.EvLoad); len(ev) != 1 || !strings.HasPrefix(ev[0].Msg, "loaded on request for an API request, ") {
		t.Errorf("load events: %+v", ev)
	}
	// Up now: no wait.
	if resp, b := vr.req(t, "POST", "/v1/chat/completions", `{"model":"od","messages":[{"role":"user","content":"hi"}]}`, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("second request: %d %s", resp.StatusCode, b)
	}
	d := vr.ws.dashboard("1h", time.Now())
	if d.Cards.Requests != 2 || d.Cards.Waited != 1 || d.Cards.WaitMs < 300 {
		t.Errorf("cards: %+v", d.Cards)
	}
	if d.Latency.Durp50 >= 300 {
		t.Errorf("the wait isn't part of the duration: %+v", d.Cards)
	}
}

// sseLines reads an event stream's lines until it ends.
func sseLines(t *testing.T, resp *http.Response) []string {
	t.Helper()
	defer resp.Body.Close()
	var out []string
	sc := bufio.NewScanner(resp.Body)
	for sc.Scan() {
		if l := sc.Text(); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (vr *v1Rig) stream(t *testing.T, path, body string, headers map[string]string) *http.Response {
	t.Helper()
	req, _ := http.NewRequest("POST", vr.srv.URL+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	return resp
}

func TestV1StreamKeepsTheClientWhileLoading(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "400ms", 1000)
	resp := vr.stream(t, "/v1/chat/completions", `{"model":"od","stream":true,"messages":[{"role":"user","content":"hi"}]}`, nil)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("%d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
	}
	lines := sseLines(t, resp)
	comments, text := 0, ""
	for _, l := range lines {
		if strings.HasPrefix(l, ": ") {
			comments++
			if text != "" {
				t.Errorf("a comment after the answer started: %q", lines)
			}
			continue
		}
		var c struct {
			Choices []struct {
				Delta struct {
					Content string `json:"content"`
				} `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal([]byte(strings.TrimPrefix(l, "data: ")), &c) == nil && len(c.Choices) > 0 {
			text += c.Choices[0].Delta.Content
		}
	}
	if comments < 2 || !strings.Contains(strings.Join(lines, "\n"), ": loading od") {
		t.Errorf("keep-alive comments: %q", lines)
	}
	if text != "Hello from the model." || lines[len(lines)-1] != "data: [DONE]" {
		t.Errorf("answer %q; lines %q", text, lines)
	}
	if r.starts("od") != 1 {
		t.Errorf("%d starts", r.starts("od"))
	}
	d := vr.ws.dashboard("1h", time.Now())
	if d.Cards.Waited != 1 || d.Latency.TTFTn != 1 || d.Latency.TTFTp50 >= 400 {
		t.Errorf("TTFT must start after the wait: %+v", d.Cards)
	}
}

// TestV1StreamErrorsInBand: once the headers are out, what goes wrong is an
// event in the stream's own shape.
func TestV1StreamErrorsInBand(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "200ms", 1000)
	// llama-server's answer is an error (the fake has no /v1/completions).
	lines := sseLines(t, vr.stream(t, "/v1/completions", `{"model":"od","stream":true,"prompt":"x"}`, nil))
	n := len(lines)
	if n < 3 || !strings.HasPrefix(lines[0], ": ") || !strings.HasPrefix(lines[n-2], `data: {"error":{`) || !strings.Contains(lines[n-2], "404 page not found") || lines[n-1] != "data: [DONE]" {
		t.Errorf("completions: %q", lines)
	}
	r.mgr.StopInstance("od")
	lines = sseLines(t, vr.stream(t, "/v1/responses", `{"model":"od","stream":true,"input":"x"}`, nil))
	n = len(lines)
	if n < 3 || lines[n-2] != "event: error" || !strings.Contains(lines[n-1], `"type":"error"`) || !strings.Contains(lines[n-1], `"message":"404 page not found"`) {
		t.Errorf("responses: %q", lines)
	}
	r.mgr.StopInstance("od")
	lines = sseLines(t, vr.stream(t, "/v1/messages", `{"model":"od","stream":true,"max_tokens":5,"messages":[]}`, nil))
	n = len(lines)
	if n < 3 || lines[n-2] != "event: error" || !strings.Contains(lines[n-1], `"error":{"message":"404 page not found","type":"not_found_error"}`) {
		t.Errorf("messages: %q", lines)
	}

	if d := vr.ws.dashboard("1h", time.Now()); d.Cards.Rejected != 3 {
		t.Errorf("in-band errors count as what they were: %+v", d.Cards)
	}
}

func TestV1StreamTimeoutInBand(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "1h", 1000)
	r.setOnDemand(func(c *config.OnDemandConf) { c.LoadTimeout = config.Duration{Duration: 150 * time.Millisecond} })
	lines := sseLines(t, vr.stream(t, "/v1/chat/completions", `{"model":"od","stream":true,"messages":[]}`, nil))
	n := len(lines)
	if n < 3 || !strings.HasPrefix(lines[0], ": loading od") || !strings.Contains(lines[n-2], `"code":"model_not_ready"`) || !strings.Contains(lines[n-2], "od wasn't ready within 150ms") || lines[n-1] != "data: [DONE]" {
		t.Errorf("timeout: %q", lines)
	}
	if d := vr.ws.dashboard("1h", time.Now()); d.Cards.Errors != 1 || d.Cards.Waited != 1 {
		t.Errorf("cards: %+v", d.Cards)
	}
}

func TestV1WaitErrors(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "1h", 1000)
	r.setOnDemand(func(c *config.OnDemandConf) {
		c.LoadTimeout = config.Duration{Duration: 150 * time.Millisecond}
		c.MaxWaiting = 1
	})
	resp, b := vr.req(t, "POST", "/v1/chat/completions", `{"model":"od","messages":[]}`, nil)
	e := wantAPIError(t, "load timeout", resp, b, http.StatusServiceUnavailable, "model_not_ready")
	if resp.Header.Get("Retry-After") == "" || !strings.Contains(e.Error.Message, "od wasn't ready within 150ms") {
		t.Errorf("timeout: %s %s", resp.Header.Get("Retry-After"), b)
	}
	// One waits; the next one is refused at once.
	r.setOnDemand(func(c *config.OnDemandConf) { c.LoadTimeout = config.Duration{Duration: 10 * time.Second} })
	first := make(chan int, 1)
	go func() {
		resp, _ := vr.req(t, "POST", "/v1/embeddings", `{"model":"od","input":"x"}`, nil)
		first <- resp.StatusCode
	}()
	fakes.WaitFor(t, 5*time.Second, "a request waiting", func() bool { return r.odState("od").Waiting == 1 })
	resp, b = vr.req(t, "POST", "/v1/chat/completions", `{"model":"od","messages":[]}`, nil)
	wantAPIError(t, "too many waiting", resp, b, http.StatusServiceUnavailable, "model_not_ready")
	if resp.Header.Get("Retry-After") == "" || !strings.Contains(string(b), "1 requests are already waiting for od") {
		t.Errorf("max_waiting: %s %s", resp.Header.Get("Retry-After"), b)
	}
	r.mgr.StopInstance("od")
	if code := <-first; code != http.StatusServiceUnavailable {
		t.Errorf("the waiting request after an admin's stop: %d", code)
	}
}

func TestV1ModelThatCannotFit(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "0s", 40000)
	resp, b := vr.req(t, "POST", "/v1/chat/completions", `{"model":"od","stream":true,"messages":[]}`, nil)
	e := wantAPIError(t, "no room", resp, b, http.StatusServiceUnavailable, "model_not_ready")
	if !strings.Contains(e.Error.Message, "od needs 39.1 GB on GPU 0") || resp.Header.Get("Retry-After") != "" {
		t.Errorf("no room: %s", b)
	}
	if r.starts("od") != 0 {
		t.Error("started")
	}
}

// TestV1KeyCannotWakeAModelItMayNotUse: the key is checked before any load.
func TestV1KeyCannotWakeAModelItMayNotUse(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "0s", 1000)
	vr.ws.Cfg.Mu.Lock()
	vr.ws.Cfg.APIKeys = []config.APIKey{{Name: "a", Key: "sk-other", Models: []string{"other"}}, {Name: "b", Key: "sk-od", Models: []string{"o*"}}}
	vr.ws.Cfg.DefaultModel = "od"
	vr.ws.Cfg.Mu.Unlock()
	other := map[string]string{"Authorization": "Bearer sk-other"}
	for _, c := range []struct{ path, body string }{
		{"/v1/chat/completions", `{"model":"od","messages":[]}`},
		{"/v1/chat/completions", `{"model":"nope","messages":[]}`}, // the fallback model
		{"/v1/responses", `{"model":"od","input":"x","background":true}`},
		{"/v1/rerank", `{"model":"od","query":"x","documents":["a"]}`},
	} {
		resp, b := vr.req(t, "POST", c.path, c.body, other)
		wantAPIError(t, c.path, resp, b, http.StatusNotFound, "model_not_found")
	}
	if resp, b := vr.req(t, "GET", "/v1/models", "", other); !strings.Contains(string(b), `"data":[]`) {
		t.Errorf("models for a key that may not use od: %d %s", resp.StatusCode, b)
	}
	if r.starts("od") != 0 {
		t.Fatal("a key woke a model it may not use")
	}
	resp, b := vr.req(t, "POST", "/v1/chat/completions", `{"model":"od","messages":[]}`, map[string]string{"Authorization": "Bearer sk-od"})
	if resp.StatusCode != http.StatusOK || r.starts("od") != 1 {
		t.Errorf("allowed key: %d %s", resp.StatusCode, b)
	}
}

func TestV1ModelsAndHealthWithLoadOnRequest(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "300ms", 1000)
	models := func() []openaiapi.V1Model {
		t.Helper()
		_, b := vr.req(t, "GET", "/v1/models", "", nil)
		var list struct {
			Data []openaiapi.V1Model `json:"data"`
		}
		json.Unmarshal(b, &list)
		return list.Data
	}
	if m := models(); len(m) != 1 || m[0].ID != "od" || m[0].State != "unloaded" {
		t.Errorf("sleeping: %+v", m)
	}
	resp, b := vr.req(t, "GET", "/v1/health?model=od", "", nil)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(b)) != `{"loaded":false,"status":"ok"}` {
		t.Errorf("health of a sleeping model: %d %s", resp.StatusCode, b)
	}
	if resp, b := vr.req(t, "GET", "/v1/models/od", "", nil); resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"state":"unloaded"`) {
		t.Errorf("retrieve: %d %s", resp.StatusCode, b)
	}
	if r.starts("od") != 0 {
		t.Fatal("listing must not load")
	}
	res, _ := r.goUse(t.Context(), "od")
	fakes.WaitFor(t, 5*time.Second, "od starting", func() bool { return r.state("od") == supervisor.StateStarting })
	if m := models(); len(m) != 1 || m[0].State != "loading" {
		t.Errorf("loading: %+v", m)
	}
	u := waitResult(t, res, "the load")
	u.release()
	if m := models(); len(m) != 1 || m[0].State != "loaded" {
		t.Errorf("loaded: %+v", m)
	}
	resp, b = vr.req(t, "GET", "/v1/health?model=od", "", nil)
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(b)) != `{"loaded":true,"status":"ok"}` {
		t.Errorf("health of a loaded model: %d %s", resp.StatusCode, b)
	}

	// The switch off: as before.
	r.mgr.StopInstance("od")
	r.setOnDemand(func(c *config.OnDemandConf) { c.Enabled = false })
	if m := models(); len(m) != 0 {
		t.Errorf("switch off: %+v", m)
	}
	resp, b = vr.req(t, "GET", "/v1/health?model=od", "", nil)
	wantAPIError(t, "health, switch off", resp, b, http.StatusNotFound, "model_not_found")
	resp, b = vr.req(t, "POST", "/v1/chat/completions", `{"model":"od","stream":true,"messages":[]}`, nil)
	wantAPIError(t, "chat, switch off", resp, b, http.StatusNotFound, "model_not_found")
	if !strings.Contains(string(b), "od is stopped; start it on the Instances page") || r.starts("od") != 1 {
		t.Errorf("switch off: %s, %d starts", b, r.starts("od"))
	}
	if err := r.mgr.StartInstance("od"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 5*time.Second, "od running", func() bool { return r.state("od") == supervisor.StateRunning })
	_, b = vr.req(t, "GET", "/v1/models", "", nil)
	if strings.Contains(string(b), "state") {
		t.Errorf("no state field with the switch off: %s", b)
	}
}

// TestV1WebSocketsLoadTheirModel: realtime loads before the upgrade, the
// Responses WebSocket per response.create.
func TestV1WebSocketsLoadTheirModel(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "100ms", 1000)
	conn, br, status := wsHandshake(t, vr.srv.URL, "/v1/realtime?model=od", "realtime", "")
	conn.Close()
	_ = br
	if strings.Contains(status, "101") || r.starts("od") != 1 || r.state("od") != supervisor.StateRunning {
		t.Errorf("realtime: %q, %d starts, %s", status, r.starts("od"), r.state("od"))
	}
	if s := r.odState("od"); s.Inflight != 0 {
		t.Errorf("realtime released: %+v", s)
	}

	r.mgr.StopInstance("od")
	conn, br = wsDial(t, vr.srv.URL, "/v1/responses", "x", "")
	defer conn.Close()
	wsSend(t, conn, `{"type":"response.create","model":"od","input":"hi"}`, false)
	msg := string(wsRecv(t, br))
	if !strings.Contains(msg, `"type":"error"`) || !strings.Contains(msg, "404 page not found") || r.starts("od") != 2 {
		t.Errorf("responses websocket: %s, %d starts", msg, r.starts("od"))
	}
}

func TestV1TranscriptionLoadsThenChecksAudio(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "100ms", 1000)
	resp, b := multipartReq(t, vr.srv.URL+"/v1/audio/transcriptions", map[string]string{"model": "od"}, map[string][]byte{"file": []byte("RIFF\x00\x00\x00\x00WAVEfmt ")}, nil)
	wantAPIError(t, "a model without audio", resp, b, http.StatusBadRequest, "model_not_supported")
	if r.starts("od") != 1 || !strings.Contains(string(b), "od can't hear audio") {
		t.Errorf("%s, %d starts", b, r.starts("od"))
	}
}

func TestV1BackgroundResponseWaitsQueued(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "300ms", 1000)
	resp, b := vr.req(t, "POST", "/v1/responses", `{"model":"od","input":"x","background":true}`, nil)
	var q map[string]any
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &q) != nil || q["status"] != "queued" {
		t.Fatalf("background: %d %s", resp.StatusCode, b)
	}
	fakes.WaitFor(t, 5*time.Second, "the load in the background", func() bool { return r.starts("od") == 1 })
	id, _ := q["id"].(string)
	fakes.WaitFor(t, 10*time.Second, "the background response to end", func() bool {
		_, b := vr.req(t, "GET", "/v1/responses/"+id, "", nil)
		return strings.Contains(string(b), `"status":"failed"`)
	})
	if r.starts("od") != 1 {
		t.Errorf("%d starts", r.starts("od"))
	}
}

func TestChatProxyLoadsASleepingModel(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "100ms", 1000)
	resp, b := vr.do(t, "POST", "/api/instances/od/chat", map[string]any{"messages": []any{}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "Fake reply") || r.starts("od") != 1 {
		t.Errorf("%d %s, %d starts", resp.StatusCode, b, r.starts("od"))
	}
}

// TestV1ClientLeavesWhileLoading: the wait ends, the load goes on, and it
// isn't counted as refused.
func TestV1ClientLeavesWhileLoading(t *testing.T) {
	vr, r := newOnDemandV1Rig(t, "1h", 1000)
	ctx, cancel := context.WithCancel(t.Context())
	req, _ := http.NewRequestWithContext(ctx, "POST", vr.srv.URL+"/v1/chat/completions", strings.NewReader(`{"model":"od","stream":true,"messages":[]}`))
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(resp.Body).ReadString('\n')
	if !strings.HasPrefix(line, ": ") {
		t.Errorf("first line: %q", line)
	}
	cancel()
	resp.Body.Close()
	fakes.WaitFor(t, 5*time.Second, "the wait to end", func() bool { s := r.odState("od"); return s.Waiting == 0 && s.Joining == 0 })
	fakes.WaitFor(t, 5*time.Second, "the load to go on", func() bool { return r.state("od") == supervisor.StateStarting })
	fakes.WaitFor(t, 5*time.Second, "the request to be counted", func() bool { return vr.ws.dashboard("1h", time.Now()).Cards.Requests == 1 })
	if d := vr.ws.dashboard("1h", time.Now()); d.Cards.Rejected != 0 || d.Cards.Errors != 0 || d.Cards.Waited != 1 {
		t.Errorf("cards: %+v", d.Cards)
	}
}
