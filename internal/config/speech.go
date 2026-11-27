package config

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/speech/speechtext"
)

const RoleSpeech = "tts"

const DefaultSpeechPort = 9110

const defaultSpeechModel = "ming3-tts"

const defaultSpeechWait = 2 * time.Minute // per part

const speechCtx = 4096

type SpeechEngine string

const (
	EngineLlama    SpeechEngine = "llama-server"
	EngineAudioCpp SpeechEngine = "audio.cpp"
)

type SpeechVoice struct {
	ID    string `json:"id"`
	Label string `json:"label"`
	File  string `json:"-"` // a reference clip, for models that clone a voice
}

type SpeechPreset struct {
	Label   string
	Ref     string // shown as the instance's model; llama-server's -hf
	License string
	Engine  SpeechEngine
	File    *ImageFile     // audio.cpp: the model, pinned
	Family  string         // audio.cpp's model family
	Options map[string]any // audio.cpp request options for every part
	Voices  []SpeechVoice  // built in
	Clone   bool           // speaks with the reference clips under voices
	Langs   []string
	Frames  int // llama-server: the most audio frames one part may take
	VRAM    string
	VRAMMB  int // VRAM as a number, the fit check's estimate until measured
}

// SpeechPresets are the voice models AI Hub can run. Ming's file is
// Q8_0 (it keeps a small BF16 head): some older GPUs have no BF16 math.
var SpeechPresets = map[string]SpeechPreset{
	"ming3-tts": {
		Label: "Ming 3.0 TTS 0.5B", Ref: "audio-cpp/Ming-3.0-TTS-0.5B-GGUF:Q8_0", License: "MIT", Engine: EngineAudioCpp,
		File: &ImageFile{Repo: "audio-cpp/Ming-3.0-TTS-0.5B-GGUF", Rev: "2eb8d37c7f10672e69c8aa33091baa04c461b66c",
			Path: "ming-3.0-tts-0.5b-q8_0.gguf", Size: 1742280896, SHA256: "fcf2aa25e8e9cf2065a936e506581735c64d6255fb7869f09fbb61a2dde09aa1"},
		Family: "ming3_tts",
		// The ip template speaks with one of the model's own voices.
		Options: map[string]any{"template_name": "ip"},
		Voices: []SpeechVoice{{ID: "US_Emma", Label: "Emma (American)"}, {ID: "US_James", Label: "James (American)"},
			{ID: "UK_Charlotte", Label: "Charlotte (British)"}, {ID: "UK_George", Label: "George (British)"}},
		Langs: []string{"en", "zh", "ja", "ko", "de", "fr", "es"}, VRAM: "~2 GB", VRAMMB: 2048,
	},
	"qwen3-tts": {
		Label: "Qwen3-TTS 1.7B", Ref: "ggml-org/Qwen3-TTS-12Hz-1.7B-Base-GGUF:Q8_0", License: "Apache-2.0", Engine: EngineLlama,
		Clone: true, Langs: []string{"en", "ru", "zh", "de", "fr", "es", "it", "pt", "ja", "ko"}, Frames: 1024, VRAM: "~3 GB", VRAMMB: 3072,
	},
	"lfm3-audio": {
		Label: "LFM3-Audio 2B", Ref: "LiquidAI/LFM3-Audio-2B-GGUF:Q8_0", License: "LFM Open License v1.0: commercial use only under US$10M revenue",
		Engine: EngineLlama, Voices: []SpeechVoice{{ID: "female", Label: "Female"}, {ID: "male", Label: "Male"}},
		Langs:  []string{"en", "de", "fr", "es", "it", "pt", "nl", "da", "sv", "fi", "pl", "tr", "el", "ar", "he", "ja", "ko", "zh"},
		Frames: 1024, VRAM: "~3 GB", VRAMMB: 3072,
	},
}

func speechPresetNames() []string {
	names := make([]string, 0, len(SpeechPresets))
	for n := range SpeechPresets {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func speechPresetByKey(m string) (string, SpeechPreset, bool) {
	k := strings.ToLower(strings.TrimSpace(m))
	if k == "" {
		k = defaultSpeechModel
	}
	p, ok := SpeechPresets[k]
	return k, p, ok
}

// SpeechConf runs voice models for reading replies aloud. Model/port/
// gpu_ids/voices name one model, or Models lists several.
type SpeechConf struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// ServerBin is audio.cpp's audiocpp_server, for ming3-tts; the
	// llama-server models use the top-level server_bin.
	ServerBin string `yaml:"server_bin,omitempty" json:"server_bin,omitempty"`
	// Backend is the one audio.cpp runs on: hip, vulkan, cuda, metal or cpu.
	// The default follows gpu_backend.
	Backend   string            `yaml:"backend,omitempty" json:"backend,omitempty"`
	Model     string            `yaml:"model,omitempty" json:"model,omitempty"`
	Port      int               `yaml:"port,omitempty" json:"port,omitempty"`
	GPUIDs    []int             `yaml:"gpu_ids,omitempty" json:"gpu_ids,omitempty"`
	ExtraArgs []string          `yaml:"extra_args,omitempty" json:"extra_args,omitempty"`
	Voices    []SpeechVoiceConf `yaml:"voices,omitempty" json:"voices,omitempty"`
	Timeout   Duration          `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	Models    []SpeechModelConf `yaml:"models,omitempty" json:"models,omitempty"`
}

// SpeechModelConf is one voice model of text_to_speech.models.
type SpeechModelConf struct {
	Name      string            `yaml:"name,omitempty" json:"name,omitempty"` // default: the model's name
	Model     string            `yaml:"model" json:"model"`
	Port      int               `yaml:"port,omitempty" json:"port,omitempty"` // default: 9110 + its position
	GPUIDs    []int             `yaml:"gpu_ids,omitempty" json:"gpu_ids,omitempty"`
	ExtraArgs []string          `yaml:"extra_args,omitempty" json:"extra_args,omitempty"`
	Voices    []SpeechVoiceConf `yaml:"voices,omitempty" json:"voices,omitempty"`
	Timeout   Duration          `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// SpeechVoiceConf is a voice for a model that clones one: a short recording
// (WAV or MP3, 3 to 20 seconds) of the voice to speak with.
type SpeechVoiceConf struct {
	Name string `yaml:"name" json:"name"`
	File string `yaml:"file" json:"file"`
}

var voiceNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._-]{0,39}$`)

// SpeechEntry is one voice model as it runs.
type SpeechEntry struct {
	Name   string
	Key    string
	Preset SpeechPreset
	Port   int
	GPUIDs []int
	Extra  []string
	Voices []SpeechVoice
	Wait   time.Duration
}

func (c SpeechConf) rawModels() []SpeechModelConf {
	if len(c.Models) > 0 {
		return c.Models
	}
	return []SpeechModelConf{{Model: c.Model, Port: c.Port, GPUIDs: c.GPUIDs, ExtraArgs: c.ExtraArgs, Voices: c.Voices}}
}

func (c SpeechConf) Entries() []SpeechEntry {
	raw := c.rawModels()
	out := make([]SpeechEntry, len(raw))
	for i, m := range raw {
		key, p, _ := speechPresetByKey(m.Model)
		e := SpeechEntry{Name: m.Name, Key: key, Preset: p, Port: m.Port, GPUIDs: append([]int(nil), m.GPUIDs...),
			Extra: append([]string{}, m.ExtraArgs...), Wait: m.Timeout.Duration}
		if e.Name == "" {
			e.Name = key
		}
		if e.Port == 0 {
			e.Port = DefaultSpeechPort + i
		}
		if len(e.GPUIDs) == 0 {
			e.GPUIDs = []int{0}
		}
		for _, w := range []time.Duration{c.Timeout.Duration, defaultSpeechWait} {
			if e.Wait <= 0 {
				e.Wait = w
			}
		}
		e.Voices = append([]SpeechVoice(nil), p.Voices...)
		if p.Clone {
			e.Voices = nil
			for _, v := range m.Voices {
				e.Voices = append(e.Voices, SpeechVoice{ID: v.Name, Label: v.Name, File: v.File})
			}
		}
		out[i] = e
	}
	return out
}

func (c SpeechConf) EntryFor(name string) (SpeechEntry, bool) {
	for _, e := range c.Entries() {
		if e.Name == name {
			return e, true
		}
	}
	return SpeechEntry{}, false
}

// InstanceConf is the voice model's instance. A llama-server model gets its
// own small context and one slot; the global extra_args don't apply to it.
func (e SpeechEntry) InstanceConf() InstanceConf {
	extra := append([]string{}, e.Extra...)
	ic := InstanceConf{Name: e.Name, Model: e.Preset.Ref, Port: e.Port, GPUIDs: append([]int(nil), e.GPUIDs...), Role: RoleSpeech}
	if e.Preset.Engine == EngineLlama {
		ctx, jinja, f16 := speechCtx, true, "f16"
		extra = append([]string{"-np", "1"}, extra...)
		ic.AutoStart, ic.ContextLength, ic.Jinja, ic.CacheTypeK, ic.CacheTypeV = true, &ctx, &jinja, &f16, &f16
	}
	ic.ExtraArgs = &extra
	return ic
}

// Voice picks a voice by id; "" is the first.
func (e SpeechEntry) Voice(id string) (SpeechVoice, bool) {
	if len(e.Voices) == 0 {
		return SpeechVoice{}, false
	}
	if id == "" {
		return e.Voices[0], true
	}
	for _, v := range e.Voices {
		if v.ID == id {
			return v, true
		}
	}
	return SpeechVoice{}, false
}

var speechBackends = map[string]bool{"": true, "hip": true, "rocm": true, "vulkan": true, "cuda": true, "metal": true, "cpu": true}

func (c SpeechConf) check() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.Timeout.Duration < 0 {
		add("text_to_speech.timeout must be >= 0")
	}
	if !speechBackends[c.Backend] {
		add("text_to_speech.backend %q must be hip, vulkan, cuda, metal or cpu", c.Backend)
	}
	if len(c.Models) > 0 && (c.Model != "" || c.Port != 0 || len(c.GPUIDs) > 0 || len(c.ExtraArgs) > 0 || len(c.Voices) > 0) {
		add("text_to_speech: list the models under models, or set model, port, gpu_ids, voices and extra_args at the top for a single one, not both")
	}
	names, ports := map[string]bool{}, map[int]bool{}
	raw := c.rawModels()
	for i, e := range c.Entries() {
		at := "text_to_speech"
		if len(c.Models) > 0 {
			at = fmt.Sprintf("text_to_speech.models[%d] (%s)", i, e.Name)
		}
		if _, _, ok := speechPresetByKey(raw[i].Model); !ok {
			add("%s: model %q is unknown; use %s", at, raw[i].Model, strings.Join(speechPresetNames(), ", "))
			continue
		}
		if err := validateInstanceName(e.Name); err != nil {
			add("%s: %v", at, err)
		}
		if raw[i].Port != 0 && !validPort(raw[i].Port) {
			add("%s: port must be 1-65535", at)
		}
		if names[e.Name] {
			add("%s: the name %q is used twice; give one a name", at, e.Name)
		}
		if ports[e.Port] {
			add("%s: port %d is used twice", at, e.Port)
		}
		names[e.Name], ports[e.Port] = true, true
		if len(e.GPUIDs) != 1 {
			add("%s: gpu_ids lists one GPU", at)
		}
		for _, id := range e.GPUIDs {
			if id < 0 {
				add("%s: gpu id %d must be >= 0", at, id)
			}
		}
		if raw[i].Timeout.Duration < 0 {
			add("%s: timeout must be >= 0", at)
		}
		if c.Enabled && e.Preset.Engine == EngineAudioCpp && strings.TrimSpace(c.ServerBin) == "" {
			add("text_to_speech.server_bin is required for %s: the path to audio.cpp's audiocpp_server", e.Key)
		}
		switch {
		case !e.Preset.Clone && len(raw[i].Voices) > 0:
			add("%s: %s has its own voices (%s); voices: is only for models that clone one", at, e.Key, VoiceIDs(e.Preset.Voices))
		case c.Enabled && e.Preset.Clone && len(raw[i].Voices) == 0:
			add("%s: %s speaks with a voice you give it: list at least one under voices, a WAV or MP3 of 3 to 20 seconds of clear speech", at, e.Key)
		}
		seen := map[string]bool{}
		for _, v := range raw[i].Voices {
			switch {
			case !voiceNameRe.MatchString(v.Name):
				add("%s: voice name %q: use letters, digits, space, . _ - (max 40)", at, v.Name)
			case seen[v.Name]:
				add("%s: the voice %q is listed twice", at, v.Name)
			case !filepath.IsAbs(v.File):
				add("%s: voice %s: file must be an absolute path to a WAV or MP3", at, v.Name)
			}
			seen[v.Name] = true
		}
	}
	return errors.Join(errs...)
}

func VoiceIDs(vs []SpeechVoice) string {
	ids := make([]string, len(vs))
	for i, v := range vs {
		ids[i] = v.ID
	}
	return strings.Join(ids, ", ")
}

// clash reports an instance that would collide with a voice model.
func (c SpeechConf) clash(ic InstanceConf) error {
	if !c.Enabled {
		return nil
	}
	for _, e := range c.Entries() {
		if ic.Name == e.Name {
			return fmt.Errorf("the name %q belongs to text to speech (Settings, Add-ons, Read aloud); pick another name", e.Name)
		}
		if ic.Port == e.Port {
			return fmt.Errorf("port %d is used by text to speech (Settings, Add-ons, Read aloud); pick another port", ic.Port)
		}
	}
	return nil
}

// SpeechError carries the HTTP status a speech failure answers with.
type SpeechError struct {
	Status int
	Msg    string
}

func (e *SpeechError) Error() string { return e.Msg }

func SpeechErrf(status int, format string, a ...any) error {
	return &SpeechError{status, fmt.Sprintf(format, a...)}
}

func (e SpeechEntry) speaks(lang string) bool { return slices.Contains(e.Preset.Langs, lang) }

// PickLang is the language to speak text in: lang when given, else a guess.
func (e SpeechEntry) PickLang(lang, text string) (string, error) {
	lang = strings.ToLower(strings.TrimSpace(lang))
	guessed := lang == "" || lang == "auto"
	if guessed {
		lang = speechtext.DetectLang(text)
	}
	if e.speaks(lang) {
		return lang, nil
	}
	name := langNames[lang]
	if name == "" {
		name = lang
	}
	if guessed {
		return "", SpeechErrf(http.StatusUnprocessableEntity, "%s (%s) doesn't speak %s, which this text looks like. Pick a voice of another model or a language in Chat settings", e.Name, e.Preset.Label, name)
	}
	return "", SpeechErrf(http.StatusBadRequest, "%s (%s) doesn't speak %s; it speaks %s", e.Name, e.Preset.Label, name, strings.Join(e.Preset.Langs, ", "))
}

var langNames = map[string]string{
	"en": "English", "ru": "Russian", "zh": "Chinese", "ja": "Japanese", "ko": "Korean", "de": "German", "fr": "French",
	"es": "Spanish", "it": "Italian", "pt": "Portuguese", "nl": "Dutch", "da": "Danish", "sv": "Swedish", "fi": "Finnish",
	"pl": "Polish", "tr": "Turkish", "el": "Greek", "ar": "Arabic", "he": "Hebrew",
}
