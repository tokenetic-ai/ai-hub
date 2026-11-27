package speech

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/speech/speechtext"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// Text to speech (text_to_speech in config.yaml) reads chat replies aloud.
// Each voice model runs as its own instance: Qwen3-TTS and LFM3-Audio in
// llama-server (its /tts endpoint, llama.cpp v0.8.0 and newer), Ming 3.0 in
// audio.cpp's audiocpp_server. The chat's play button asks for one part of a
// reply at a time, so the first sentence plays while the rest is spoken.

const (
	speechSeed        = 42
	maxSpeechWAV      = 64 << 20
	maxVoiceFileBytes = 5 << 20
	MaxSpeechInput    = 4096 // runes, /v1/audio/speech, as OpenAI's
	maxSpeechText     = 20000
	SpeechFirstPart   = 180 // runes; short, so playback starts soon
	SpeechPartRunes   = 450
	speechCacheBytes  = 128 << 20
)

// SpeechService runs the voice models: it fetches audio.cpp's model file,
// starts the models and turns text into WAV. It is nil when text_to_speech
// is off.
type SpeechService struct {
	mgr    *supervisor.Manager
	Models []config.SpeechEntry
	byName map[string]config.SpeechEntry
	http   *http.Client

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu       sync.Mutex
	dl       map[string]*imagegen.ImageDownload // models downloading now
	fetchErr map[string]string
	slots    map[string]chan struct{} // one request per model at a time

	cache *speechCache
}

func NewSpeechService(c config.SpeechConf, mgr *supervisor.Manager) *SpeechService {
	if !c.Enabled {
		return nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // the voice models are our own child processes
	ctx, cancel := context.WithCancel(context.Background())
	s := &SpeechService{
		mgr: mgr, Models: c.Entries(), byName: map[string]config.SpeechEntry{}, ctx: ctx, cancel: cancel,
		dl: map[string]*imagegen.ImageDownload{}, fetchErr: map[string]string{}, slots: map[string]chan struct{}{},
		cache: newSpeechCache(speechCacheBytes),
		http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
	}
	for _, e := range s.Models {
		s.byName[e.Name] = e
		s.slots[e.Name] = make(chan struct{}, 1)
	}
	return s
}

// Close stops a download in progress and waits for it to give up.
func (s *SpeechService) Close() {
	s.cancel()
	s.wg.Wait()
}

// Pick finds a voice model by instance or preset name; "" is the first.
func (s *SpeechService) Pick(name string) (config.SpeechEntry, bool) {
	if name == "" {
		return s.Models[0], true
	}
	if e, ok := s.byName[name]; ok {
		return e, true
	}
	for _, e := range s.Models {
		if e.Key == name {
			return e, true
		}
	}
	return config.SpeechEntry{}, false
}

func (s *SpeechService) names() []string {
	out := make([]string, len(s.Models))
	for i, e := range s.Models {
		out[i] = e.Name
	}
	return out
}

// SpeechModelStatus is what /api/status says about one voice model.
type SpeechModelStatus struct {
	Instance string                   `json:"instance"`
	Preset   string                   `json:"preset"`
	Model    string                   `json:"model"`
	Ref      string                   `json:"ref"`
	License  string                   `json:"license"`
	Engine   config.SpeechEngine      `json:"engine"`
	Voices   []config.SpeechVoice     `json:"voices"`
	Langs    []string                 `json:"langs"`
	State    supervisor.InstanceState `json:"state"`
	Error    string                   `json:"error,omitempty"`
	Download *imagegen.ImageDownload  `json:"download,omitempty"`
}

func (s *SpeechService) Status() []SpeechModelStatus {
	out := make([]SpeechModelStatus, 0, len(s.Models))
	for _, e := range s.Models {
		p := e.Preset
		st := SpeechModelStatus{Instance: e.Name, Preset: e.Key, Model: p.Label, Ref: p.Ref, License: p.License, Engine: p.Engine,
			Voices: append([]config.SpeechVoice{}, e.Voices...), Langs: p.Langs, State: supervisor.StateStopped}
		if inst := s.mgr.Get(e.Name); inst != nil {
			is := inst.Status()
			st.State, st.Error = is.State, is.LastError
		}
		s.mu.Lock()
		if d := s.dl[e.Name]; d != nil {
			cp := *d
			st.State, st.Error, st.Download = imagegen.StateDownloading, "", &cp
		} else if msg := s.fetchErr[e.Name]; msg != "" && (st.State == supervisor.StateStopped || st.State == supervisor.StateCrashed) {
			st.Error = msg
		}
		s.mu.Unlock()
		out = append(out, st)
	}
	return out
}

// Boot starts the audio.cpp models when AI Hub starts, downloading the
// model file first if it is missing; llama-server models start by
// themselves (auto_start) and download with -hf.
func (s *SpeechService) Boot() {
	for _, e := range s.Models {
		if e.Preset.Engine != config.EngineAudioCpp || s.Fetch(e.Name) {
			continue
		}
		if err := s.mgr.StartInstance(e.Name); err != nil {
			log.Printf("[%s] failed to start: %v", e.Name, err)
		}
	}
}

// Fetch downloads an audio.cpp model's file in the background, unless it is
// already on disk or on its way, and starts the model once it is in. It
// reports whether a download is pending.
func (s *SpeechService) Fetch(name string) bool {
	e, ok := s.byName[name]
	if !ok || e.Preset.File == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dl[name] != nil {
		return true
	}
	if s.ctx.Err() != nil {
		return false
	}
	if _, have := e.Preset.File.LocalPath(); have {
		return false
	}
	f := *e.Preset.File
	s.dl[name] = &imagegen.ImageDownload{File: path.Base(f.Path), TotalMB: f.Size >> 20}
	delete(s.fetchErr, name)
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		inst := s.mgr.Get(name)
		logf := func(msg string) {
			if inst != nil {
				inst.AddLog(msg)
			}
		}
		log.Printf("[%s] downloading %s, %d MB", name, path.Base(f.Path), f.Size>>20)
		err := imagegen.FetchPinnedFile(s.ctx, f, hfcache.Progress{Log: logf, Every: 10 * time.Second, Bytes: func(n int64) {
			s.mu.Lock()
			if d := s.dl[name]; d != nil {
				d.DoneMB = n >> 20
			}
			s.mu.Unlock()
		}})
		s.mu.Lock()
		delete(s.dl, name)
		if err != nil {
			msg := "downloading " + path.Base(f.Path) + ": " + err.Error()
			if s.ctx.Err() != nil {
				msg = "download stopped: AI Hub is shutting down"
			}
			s.fetchErr[name] = msg
			s.mu.Unlock()
			logf(msg)
			log.Printf("[%s] %s", name, msg)
			return
		}
		s.mu.Unlock()
		log.Printf("[%s] model file downloaded", name)
		if s.ctx.Err() == nil {
			if err := s.mgr.StartInstance(name); err != nil {
				log.Printf("[%s] failed to start: %v", name, err)
			}
		}
	}()
	return true
}

// ready returns the model's instance when it can take a request.
func (s *SpeechService) ready(e config.SpeechEntry) (*supervisor.Instance, error) {
	inst := s.mgr.Get(e.Name)
	if inst == nil {
		return nil, config.SpeechErrf(http.StatusServiceUnavailable, "%s isn't running on this server", e.Name)
	}
	s.mu.Lock()
	downloading := s.dl[e.Name] != nil
	s.mu.Unlock()
	if downloading {
		return nil, config.SpeechErrf(http.StatusServiceUnavailable, "%s is downloading its model; it reads aloud once that's done", e.Name)
	}
	switch st := inst.Status(); st.State {
	case supervisor.StateRunning, supervisor.StateUnhealthy:
		return inst, nil
	case supervisor.StateStarting, supervisor.StateRestarting:
		return nil, config.SpeechErrf(http.StatusServiceUnavailable, "%s is still starting (downloading or loading its model). Try again in a moment", e.Name)
	case supervisor.StateCrashed:
		msg := e.Name + " has crashed"
		if st.LastError != "" {
			msg += " (" + st.LastError + ")"
		}
		return nil, config.SpeechErrf(http.StatusServiceUnavailable, "%s. Check its log on the Instances page", msg)
	default:
		return nil, config.SpeechErrf(http.StatusServiceUnavailable, "%s is stopped. Start it on the Instances page", e.Name)
	}
}

// Speak turns one part of text into WAV with the model's voice, from the
// cache when the same part was spoken before.
func (s *SpeechService) Speak(ctx context.Context, e config.SpeechEntry, v config.SpeechVoice, lang, text string) ([]byte, error) {
	key := speechKey(e.Name, v.ID, lang, text)
	if wav, ok := s.cache.get(key); ok {
		return wav, nil
	}
	inst, err := s.ready(e)
	if err != nil {
		return nil, err
	}
	slot := s.slots[e.Name]
	select {
	case slot <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	defer func() { <-slot }()
	if wav, ok := s.cache.get(key); ok {
		return wav, nil // spoken while this request waited
	}
	rctx, cancel := context.WithTimeout(ctx, e.Wait)
	defer cancel()
	var wav []byte
	if e.Preset.Engine == config.EngineAudioCpp {
		wav, err = s.speakAudioCpp(rctx, inst, e, v, lang, text)
	} else {
		wav, err = s.speakLlama(rctx, inst, e, v, lang, text)
	}
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return nil, ctx.Err()
		case errors.Is(rctx.Err(), context.DeadlineExceeded):
			return nil, config.SpeechErrf(http.StatusGatewayTimeout, "%s didn't finish within %s", e.Name, e.Wait)
		}
		return nil, err
	}
	s.cache.put(key, wav)
	return wav, nil
}

func speechKey(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(p))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// speakLlama asks llama-server's /tts for one part.
func (s *SpeechService) speakLlama(ctx context.Context, inst *supervisor.Instance, e config.SpeechEntry, v config.SpeechVoice, lang, text string) ([]byte, error) {
	body := map[string]any{"input": text, "lang": lang, "seed": speechSeed, "n_predict": e.Preset.Frames, "response_format": "wav"}
	if v.File != "" {
		ref, err := readVoiceFile(v)
		if err != nil {
			return nil, err
		}
		body["speaker_ref_b64"] = base64.StdEncoding.EncodeToString(ref)
	} else if v.ID != "" {
		body["voice"] = v.ID
	}
	resp, err := s.post(ctx, inst, "/tts", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, config.SpeechErrf(http.StatusBadGateway, "%s's llama-server has no /tts: text to speech needs llama.cpp v0.8.0 (b11960) or newer. Update llama.cpp and restart %s", e.Name, e.Name)
	case resp.StatusCode != http.StatusOK:
		return nil, config.SpeechErrf(http.StatusBadGateway, "%s couldn't speak: %s", e.Name, llm.UpstreamError(resp))
	}
	return readWAV(resp, e.Name)
}

// speakAudioCpp asks audiocpp_server's OpenAI-style speech endpoint.
func (s *SpeechService) speakAudioCpp(ctx context.Context, inst *supervisor.Instance, e config.SpeechEntry, v config.SpeechVoice, lang, text string) ([]byte, error) {
	opts := map[string]any{"language": lang}
	if v.ID != "" {
		opts["voice_id"] = v.ID
	}
	body := map[string]any{"model": e.Name, "input": text, "response_format": "wav", "options": opts}
	resp, err := s.post(ctx, inst, "/v1/audio/speech", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, config.SpeechErrf(http.StatusBadGateway, "%s couldn't speak: %s", e.Name, imagegen.SdError(resp))
	}
	return readWAV(resp, e.Name)
}

func (s *SpeechService) post(ctx context.Context, inst *supervisor.Instance, p string, body map[string]any) (*http.Response, error) {
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, inst.BaseURL()+p, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.http.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, err
		}
		return nil, config.SpeechErrf(http.StatusBadGateway, "couldn't reach %s: %v", inst.Conf.Name, err)
	}
	return resp, nil
}

func readWAV(resp *http.Response, name string) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxSpeechWAV+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxSpeechWAV || !speechtext.IsWAV(b) {
		return nil, config.SpeechErrf(http.StatusBadGateway, "%s sent audio AI Hub can't read", name)
	}
	return b, nil
}

// readVoiceFile reads a reference clip named in config.yaml.
func readVoiceFile(v config.SpeechVoice) ([]byte, error) {
	f, err := os.Open(v.File)
	if err != nil {
		return nil, config.SpeechErrf(http.StatusInternalServerError, "reading the voice %s: %v", v.ID, err)
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, maxVoiceFileBytes+1))
	switch {
	case err != nil:
		return nil, config.SpeechErrf(http.StatusInternalServerError, "reading the voice %s: %v", v.ID, err)
	case len(b) > maxVoiceFileBytes:
		return nil, config.SpeechErrf(http.StatusInternalServerError, "the voice %s is over %d MB; use 3 to 20 seconds of speech", v.ID, maxVoiceFileBytes>>20)
	case len(b) == 0:
		return nil, config.SpeechErrf(http.StatusInternalServerError, "the voice %s (%s) is empty", v.ID, v.File)
	}
	return b, nil
}

// ReplySpeech is a reply prepared for reading aloud.
type ReplySpeech struct {
	Entry config.SpeechEntry
	Voice config.SpeechVoice
	Lang  string
	Parts []string
}

func (s *SpeechService) Prepare(model, voice, lang, text string) (ReplySpeech, error) {
	e, ok := s.Pick(model)
	if !ok {
		return ReplySpeech{}, config.SpeechErrf(http.StatusNotFound, "no voice model %q (voice models: %s)", model, strings.Join(s.names(), ", "))
	}
	v, ok := e.Voice(voice)
	if !ok {
		return ReplySpeech{}, config.SpeechErrf(http.StatusBadRequest, "%s has no voice %q; its voices: %s", e.Name, voice, config.VoiceIDs(e.Voices))
	}
	if utf8.RuneCountInString(text) > maxSpeechText {
		text = string([]rune(text)[:maxSpeechText])
	}
	parts := speechtext.SpeechParts(text, SpeechFirstPart, SpeechPartRunes)
	if len(parts) == 0 {
		return ReplySpeech{}, config.SpeechErrf(http.StatusUnprocessableEntity, "There's nothing to read aloud here: no text outside code blocks and links")
	}
	l, err := e.PickLang(lang, text)
	if err != nil {
		return ReplySpeech{}, err
	}
	return ReplySpeech{Entry: e, Voice: v, Lang: l, Parts: parts}, nil
}

func WriteSpeechErr(w http.ResponseWriter, err error) {
	var se *config.SpeechError
	if errors.As(err, &se) {
		http.Error(w, se.Msg, se.Status)
		return
	}
	http.Error(w, err.Error(), http.StatusBadGateway)
}

func WriteWAV(w http.ResponseWriter, wav []byte) {
	w.Header().Set("Content-Type", "audio/wav")
	w.Header().Set("Content-Length", strconv.Itoa(len(wav)))
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(wav)
}

// OpenAIVoices are the voice names OpenAI clients send by default; they get
// the model's first voice.
var OpenAIVoices = map[string]bool{"alloy": true, "ash": true, "ballad": true, "coral": true, "echo": true, "fable": true,
	"onyx": true, "nova": true, "sage": true, "shimmer": true, "verse": true, "marin": true, "cedar": true}

// speechCache keeps recently spoken parts, so playing a reply again starts at
// once. It holds at most max bytes, dropping the least recently used.
type speechCache struct {
	mu   sync.Mutex
	max  int
	size int
	ll   *list.List
	m    map[string]*list.Element
}

type speechCached struct {
	key string
	wav []byte
}

func newSpeechCache(max int) *speechCache {
	return &speechCache{max: max, ll: list.New(), m: map[string]*list.Element{}}
}

func (c *speechCache) get(key string) ([]byte, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.m[key]
	if !ok {
		return nil, false
	}
	c.ll.MoveToFront(el)
	return el.Value.(*speechCached).wav, true
}

func (c *speechCache) put(key string, wav []byte) {
	if len(wav) > c.max {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		c.ll.MoveToFront(el)
		return
	}
	c.m[key] = c.ll.PushFront(&speechCached{key, wav})
	c.size += len(wav)
	for c.size > c.max {
		el := c.ll.Back()
		it := el.Value.(*speechCached)
		c.ll.Remove(el)
		delete(c.m, it.key)
		c.size -= len(it.wav)
	}
}
