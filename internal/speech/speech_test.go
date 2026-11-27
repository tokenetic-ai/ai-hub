package speech

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/speech/speechtext"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func useSpeechConfDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := supervisor.SpeechConfDir
	supervisor.SpeechConfDir = func() (string, error) { return dir, nil }
	t.Cleanup(func() { supervisor.SpeechConfDir = old })
	return dir
}

func TestSpeechParts(t *testing.T) {
	parts := speechtext.SpeechParts(longReply, SpeechFirstPart, SpeechPartRunes)
	if len(parts) < 2 {
		t.Fatalf("expected several parts, got %q", parts)
	}
	for i, p := range parts {
		limit := SpeechPartRunes
		if i == 0 {
			limit = SpeechFirstPart
		}
		if n := utf8.RuneCountInString(p); n > limit || n == 0 {
			t.Errorf("part %d has %d runes (limit %d): %q", i, n, limit, p)
		}
	}
	if got := strings.Join(parts, " "); got != longReply {
		t.Errorf("text lost while splitting:\n got %q\nwant %q", got, longReply)
	}
	if !strings.Contains(strings.Join(parts, "|"), "3.14 inside") {
		t.Errorf("a decimal point split a sentence: %q", parts)
	}
	long := strings.Repeat("word ", 300)
	for _, p := range speechtext.SpeechParts(long, 100, 200) {
		if n := utf8.RuneCountInString(p); n > 200 || strings.HasPrefix(p, " ") {
			t.Errorf("long sentence cut badly: %d runes %q", n, p)
		}
	}
	if got := speechtext.Sentences("你好。今天很好。"); !slices.Equal(got, []string{"你好。", "今天很好。"}) {
		t.Errorf("CJK sentences: %q", got)
	}
}

func TestSpeechDownloadsLaunchesAndSpeaks(t *testing.T) {
	useSpeechConfDir(t)
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	model := []byte("a tiny voice model")
	hf := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/o/voice/resolve/r1/v.gguf" {
			http.NotFound(w, r)
			return
		}
		w.Write(model)
	}))
	t.Cleanup(hf.Close)
	old := hfcache.HfResolveBase
	hfcache.HfResolveBase = hf.URL
	t.Cleanup(func() { hfcache.HfResolveBase = old })
	config.SpeechPresets["test-tts"] = config.SpeechPreset{Label: "Test Voice", Ref: "o/voice:Q8_0", License: "MIT", Engine: config.EngineAudioCpp,
		File:   &config.ImageFile{Repo: "o/voice", Rev: "r1", Path: "v.gguf", Size: int64(len(model)), SHA256: sha(model)},
		Family: "test", Voices: []config.SpeechVoice{{ID: "v1", Label: "One"}}, Langs: []string{"en"}}
	t.Cleanup(func() { delete(config.SpeechPresets, "test-tts") })
	oldPoll := supervisor.StartingPollInterval
	supervisor.StartingPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { supervisor.StartingPollInterval = oldPoll })

	cfg := newFakeRig(t, "healthy").cfg
	cfg.TextToSpeech = config.SpeechConf{Enabled: true, ServerBin: fakes.FakeServerBin(t), Model: "test-tts", Port: fakes.FreePort(t), Backend: "cpu"}
	mgr := supervisor.NewManager(cfg)
	t.Cleanup(mgr.Shutdown)
	s := NewSpeechService(cfg.TextToSpeech, mgr)
	t.Cleanup(s.Close)
	s.Boot()
	inst := mgr.Get("test-tts")
	fakes.WaitFor(t, 10*time.Second, "the voice model to download and run", func() bool { return inst.State() == supervisor.StateRunning })
	if st := s.Status()[0]; st.State != supervisor.StateRunning || st.Download != nil || st.Model != "Test Voice" {
		t.Errorf("status: %+v", st)
	}
	if logs := strings.Join(inst.Logs(), "\n"); !strings.Contains(logs, "fetched v.gguf") {
		t.Errorf("the download isn't in the instance's log:\n%s", logs)
	}
	e, _ := s.Pick("")
	v, _ := e.Voice("")
	wav, err := s.Speak(context.Background(), e, v, "en", "Hello from the test.")
	if err != nil || !speechtext.IsWAV(wav) {
		t.Fatalf("speaking through the launched server: %v", err)
	}
	if s.Fetch("test-tts") {
		t.Error("a file already on disk was fetched again")
	}
}
