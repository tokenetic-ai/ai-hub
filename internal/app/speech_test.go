package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/speech"
	"github.com/tokenetic-ai/ai-hub/internal/speech/speechtext"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

type speechRig struct {
	*chatAPIRig
	replyMu sync.Mutex
	reply   string
	fakes   map[string]*fakes.FakeTTS // by instance name
}

// newSpeechRig is a chat rig whose model "c" answers with sr.reply, next to
// running voice models backed by fakeTTS servers.
func newSpeechRig(t *testing.T, models ...config.SpeechModelConf) *speechRig {
	t.Helper()
	sr := &speechRig{fakes: map[string]*fakes.FakeTTS{}}
	sr.chatAPIRig = newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if body["stream"] != true {
			fakes.TitleReply(w, "T")
			return
		}
		sr.replyMu.Lock()
		text := sr.reply
		sr.replyMu.Unlock()
		sse(w, delta("content", text), finalChunk, "[DONE]")
	})
	conf := config.SpeechConf{Enabled: true, ServerBin: "/bin/true"}
	byPort := map[int]*fakes.FakeTTS{}
	for _, m := range models {
		f := &fakes.FakeTTS{}
		up := httptest.NewServer(f)
		t.Cleanup(up.Close)
		m.Port = portOf(t, up.URL)
		byPort[m.Port] = f
		conf.Models = append(conf.Models, m)
	}
	ws := sr.ws
	ws.Cfg.Mu.Lock()
	ws.Cfg.TextToSpeech = conf
	ws.Cfg.Mu.Unlock()
	for _, e := range conf.Entries() {
		if err := ws.Mgr.AddInstance(e.InstanceConf()); err != nil {
			t.Fatal(err)
		}
		setState(ws.Mgr.Get(e.Name), supervisor.StateRunning)
		sr.fakes[e.Name] = byPort[e.Port]
	}
	ws.Speech = speech.NewSpeechService(conf, ws.Mgr)
	t.Cleanup(ws.Speech.Close)
	return sr
}

// chatReply makes a chat whose one reply is text, and returns its ids.
func (sr *speechRig) chatReply(t *testing.T, text string) (string, string) {
	t.Helper()
	sr.replyMu.Lock()
	sr.reply = text
	sr.replyMu.Unlock()
	c := sr.newChat(t, `{}`)
	if resp, b := sr.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	sr.waitReply(t, c.ID)
	d := sr.detail(t, c.ID)
	return c.ID, d.Messages[len(d.Messages)-1].ID
}

func (sr *speechRig) speak(t *testing.T, chatID, msgID string, body map[string]any) (*http.Response, []byte) {
	t.Helper()
	return sr.do(t, "POST", "/api/chats/"+chatID+"/messages/"+msgID+"/speech", body)
}

const longReply = "The first sentence is short. The second one says a little more about the topic. " +
	"A third sentence follows, so the first part fills up. Here is a fourth sentence with some more words in it. " +
	"The fifth sentence keeps going, because a real answer is often long. Sentence six adds yet another idea to the reply. " +
	"Seven is here too, with a number like 3.14 inside it. The eighth sentence is nearly the last one. " +
	"And the ninth one ends the paragraph. A tenth sentence makes sure there are several parts to play."

func TestChatReadsRepliesAloud(t *testing.T) {
	sr := newSpeechRig(t, config.SpeechModelConf{Model: "lfm3-audio"})
	chatID, msgID := sr.chatReply(t, longReply)
	parts := speechtext.SpeechParts(longReply, speech.SpeechFirstPart, speech.SpeechPartRunes)

	resp, b := sr.speak(t, chatID, msgID, map[string]any{"part": 0})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "audio/wav" || !speechtext.IsWAV(b) {
		t.Fatalf("part 0: %d %s %q", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
	if resp.Header.Get("X-Speech-Parts") != strconv.Itoa(len(parts)) || resp.Header.Get("X-Speech-Lang") != "en" {
		t.Errorf("headers: %v", resp.Header)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Error("audio served without nosniff")
	}
	fake := sr.fakes["lfm3-audio"]
	got := fake.Calls()[0]
	if got["input"] != parts[0] || got["lang"] != "en" || got["voice"] != "female" || got["n_predict"] != float64(1024) || got["response_format"] != "wav" {
		t.Errorf("/tts request: %v", got)
	}
	if p := fake.Path(0); p != "/tts" {
		t.Errorf("asked %s instead of /tts", p)
	}
	if resp, _ := sr.speak(t, chatID, msgID, map[string]any{"part": 1, "voice": "male"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("part 1: %d", resp.StatusCode)
	}
	if got := fake.Calls()[1]; got["input"] != parts[1] || got["voice"] != "male" {
		t.Errorf("part 1 request: %v", got)
	}
	if resp, again := sr.speak(t, chatID, msgID, map[string]any{"part": 0}); resp.StatusCode != http.StatusOK || !bytes.Equal(again, b) || len(fake.Calls()) != 2 {
		t.Errorf("playing again should come from the cache: %d, %d calls", resp.StatusCode, len(fake.Calls()))
	}
	for name, c := range map[string]struct {
		body   map[string]any
		status int
		want   string
	}{
		"unknown voice": {map[string]any{"voice": "robot"}, http.StatusBadRequest, "has no voice"},
		"no such part":  {map[string]any{"part": 99}, http.StatusBadRequest, "doesn't exist"},
		"unknown model": {map[string]any{"model": "nope"}, http.StatusNotFound, "no voice model"},
		"language":      {map[string]any{"lang": "ru"}, http.StatusBadRequest, "doesn't speak Russian"},
	} {
		resp, b := sr.speak(t, chatID, msgID, c.body)
		if resp.StatusCode != c.status || !strings.Contains(string(b), c.want) {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	if resp, _ := sr.do(t, "POST", "/api/chats/"+chatID+"/messages/nope/speech", map[string]any{}); resp.StatusCode != http.StatusNotFound {
		t.Errorf("an unknown message: %d", resp.StatusCode)
	}

	codeID, codeMsg := sr.chatReply(t, "```go\nfmt.Println(1)\n```")
	if resp, b := sr.speak(t, codeID, codeMsg, map[string]any{}); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(b), "nothing to read aloud") {
		t.Errorf("a reply of code only: %d %s", resp.StatusCode, b)
	}
	ruID, ruMsg := sr.chatReply(t, "Модель загружена, и ответ готов.")
	if resp, b := sr.speak(t, ruID, ruMsg, map[string]any{}); resp.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(string(b), "doesn't speak Russian") {
		t.Errorf("Russian for a model without it: %d %s", resp.StatusCode, b)
	}
}

func TestChatSpeechClonesTheConfiguredVoice(t *testing.T) {
	clip := filepath.Join(t.TempDir(), "me.wav")
	os.WriteFile(clip, fakes.TestWAV(16000, 7, 50), 0o644)
	sr := newSpeechRig(t, config.SpeechModelConf{Model: "qwen3-tts", Voices: []config.SpeechVoiceConf{{Name: "me", File: clip}}})
	chatID, msgID := sr.chatReply(t, "Модель загружена, и ответ готов.")
	resp, b := sr.speak(t, chatID, msgID, map[string]any{"model": "qwen3-tts"})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	got := sr.fakes["qwen3-tts"].Calls()[0]
	if got["speaker_ref_b64"] != base64.StdEncoding.EncodeToString(fakes.TestWAV(16000, 7, 50)) || got["lang"] != "ru" || got["voice"] != nil {
		t.Errorf("/tts request: lang %v voice %v ref %d chars", got["lang"], got["voice"], len(fmt.Sprint(got["speaker_ref_b64"])))
	}
	os.Remove(clip)
	otherID, otherMsg := sr.chatReply(t, "Другой ответ, тоже на русском.")
	if resp, b := sr.speak(t, otherID, otherMsg, map[string]any{}); resp.StatusCode != http.StatusInternalServerError || !strings.Contains(string(b), "reading the voice me") {
		t.Errorf("a missing voice file: %d %s", resp.StatusCode, b)
	}
}

func TestChatSpeechWithAudioCpp(t *testing.T) {
	sr := newSpeechRig(t, config.SpeechModelConf{Model: "ming3-tts"})
	chatID, msgID := sr.chatReply(t, "Hello there. The answer is ready.")
	if resp, b := sr.speak(t, chatID, msgID, map[string]any{"voice": "UK_George"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	f := sr.fakes["ming3-tts"]
	got := f.Calls()[0]
	opts, _ := got["options"].(map[string]any)
	if p := f.Path(0); p != "/v1/audio/speech" || got["model"] != "ming3-tts" || got["input"] != "Hello there. The answer is ready." ||
		opts["voice_id"] != "UK_George" || opts["language"] != "en" {
		t.Errorf("speech request to %s: %v", p, got)
	}
}

func TestSpeechNeedsANewLlamaServer(t *testing.T) {
	sr := newSpeechRig(t, config.SpeechModelConf{Model: "lfm3-audio"})
	f := sr.fakes["lfm3-audio"]
	f.Mu.Lock()
	f.Old = true
	f.Mu.Unlock()
	chatID, msgID := sr.chatReply(t, "Hello.")
	if resp, b := sr.speak(t, chatID, msgID, map[string]any{}); resp.StatusCode != http.StatusBadGateway || !strings.Contains(string(b), "v0.8.0") {
		t.Errorf("an old llama-server: %d %s", resp.StatusCode, b)
	}
	setState(sr.ws.Mgr.Get("lfm3-audio"), supervisor.StateStopped)
	if resp, b := sr.speak(t, chatID, msgID, map[string]any{}); resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(b), "is stopped") {
		t.Errorf("a stopped voice model: %d %s", resp.StatusCode, b)
	}
}

func TestV1SpeechJoinsTheParts(t *testing.T) {
	noFFmpeg(t)
	sr := newSpeechRig(t, config.SpeechModelConf{Model: "lfm3-audio"}, config.SpeechModelConf{Model: "ming3-tts"})
	resp, b := sr.do(t, "POST", "/v1/audio/speech", map[string]any{"model": "tts-1", "input": longReply, "voice": "alloy"})
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "audio/wav" {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	calls := sr.fakes["lfm3-audio"].Calls()
	n := len(speechtext.SpeechParts(longReply, speech.SpeechFirstPart, speech.SpeechPartRunes))
	if len(calls) != n || calls[0]["voice"] != "female" {
		t.Fatalf("%d requests for %d parts: %v", len(calls), n, calls)
	}
	if _, data, err := speechtext.WavChunks(b); err != nil || len(data) != n*200 {
		t.Errorf("joined audio: %d bytes of samples, %v", len(data), err)
	}
	if resp, _ := sr.do(t, "POST", "/v1/audio/speech", map[string]any{"model": "ming3-tts", "input": "Hi.", "voice": "US_James"}); resp.StatusCode != http.StatusOK || len(sr.fakes["ming3-tts"].Calls()) != 1 {
		t.Errorf("by model name: %d", resp.StatusCode)
	}
	for name, body := range map[string]map[string]any{
		"empty":    {"input": " "},
		"too long": {"input": strings.Repeat("a", speech.MaxSpeechInput+1)},
	} {
		if resp, b := sr.do(t, "POST", "/v1/audio/speech", body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
	ws, _ := newTestServer(t)
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"input":"hi"}`)))
	if rr.Code != http.StatusNotFound {
		t.Errorf("with text to speech off: %d", rr.Code)
	}
}

func TestSpeechStatusAndChatRules(t *testing.T) {
	sr := newSpeechRig(t, config.SpeechModelConf{Model: "lfm3-audio"})
	var st ServerStatus
	_, b := sr.do(t, "GET", "/api/status", nil)
	json.Unmarshal(b, &st)
	if len(st.Speech) != 1 || st.Speech[0].Instance != "lfm3-audio" || st.Speech[0].State != supervisor.StateRunning ||
		len(st.Speech[0].Voices) != 2 || st.Speech[0].Langs[0] != "en" || st.Speech[0].Engine != config.EngineLlama {
		t.Errorf("status: %s", b)
	}
	c := sr.newChat(t, `{}`)
	if resp, b := sr.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "hi", "instance": "lfm3-audio"}); resp.StatusCode != http.StatusConflict || !strings.Contains(string(b), "can't chat") {
		t.Errorf("chatting with a voice model: %d %s", resp.StatusCode, b)
	}
	if resp, b := sr.do(t, "POST", "/v1/chat/completions", map[string]any{"model": "lfm3-audio", "messages": []any{}}); resp.StatusCode != http.StatusBadRequest {
		t.Errorf("/v1/chat/completions with a voice model: %d %s", resp.StatusCode, b)
	}
	if m := sr.ws.Mgr.Get("lfm3-audio").FetchMetrics(); m != nil {
		t.Error("metrics fetched from a voice model")
	}
}

// TestSpeechChangesOnlyThroughItsSection: the instance editor can't change the
// voice models; Settings' section and an import can, and a config that
// doesn't load (a voice file for a model with its own voices) is refused.
func TestSpeechChangesOnlyThroughItsSection(t *testing.T) {
	cfg := newTestConfig(t)
	section := "text_to_speech:\n  enabled: true\n  model: lfm3-audio\n"
	head := "server_bin: /bin/true\nallowed_hosts: [example.com]\n"
	cfg.TextToSpeech = config.SpeechConf{Enabled: true, Model: "lfm3-audio"}
	os.WriteFile(cfg.Path, []byte(head+section), 0o640)
	ws := NewWebServer(supervisor.NewManager(cfg), cfg, hfcache.NewDownloadManager())
	t.Cleanup(ws.Speech.Close)
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(m, "/api/config/instances/lfm3-audio", strings.NewReader(`{"name":"lfm3-audio","model":"evil/x","port":9110,"gpu_ids":[0]}`)))
		if rr.Code != http.StatusConflict {
			t.Errorf("%s lfm3-audio: %d %s", m, rr.Code, rr.Body)
		}
	}
	if rr := postImport(t, ws, head+section+"instances:\n  - {name: a, model: /m.gguf, port: 9090, gpu_ids: [0]}\n"); rr.Code != http.StatusOK {
		t.Fatalf("import with the same section: %d %s", rr.Code, rr.Body)
	}
	if ws.Mgr.Get("lfm3-audio") == nil || ws.Mgr.Get("a") == nil {
		t.Error("an import must keep the voice model and add the new instance")
	}
	if rr := postImport(t, ws, head+section+"  voices: [{name: x, file: /etc/shadow}]\n"); rr.Code != http.StatusBadRequest {
		t.Errorf("a voice file for a model with its own voices: %d %s", rr.Code, rr.Body)
	}
	if rr := postImport(t, ws, head); rr.Code != http.StatusOK {
		t.Errorf("an import without the section turns it off: %d %s", rr.Code, rr.Body)
	}
}
