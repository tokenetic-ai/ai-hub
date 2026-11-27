package config

import (
	"strings"
	"testing"
)

func TestSpeechConfigRules(t *testing.T) {
	voice := []SpeechVoiceConf{{Name: "me", File: "/voices/me.wav"}}
	for name, c := range map[string]struct {
		conf SpeechConf
		want string
	}{
		"unknown model":       {SpeechConf{Enabled: true, Model: "nope"}, `model "nope" is unknown`},
		"ming needs a binary": {SpeechConf{Enabled: true, Model: "ming3-tts"}, "server_bin is required for ming3-tts"},
		"qwen needs a voice":  {SpeechConf{Enabled: true, Model: "qwen3-tts"}, "list at least one under voices"},
		"own voices":          {SpeechConf{Enabled: true, Model: "lfm3-audio", Voices: voice}, "has its own voices"},
		"relative voice":      {SpeechConf{Enabled: true, Model: "qwen3-tts", Voices: []SpeechVoiceConf{{Name: "me", File: "me.wav"}}}, "absolute path"},
		"bad voice name":      {SpeechConf{Enabled: true, Model: "qwen3-tts", Voices: []SpeechVoiceConf{{Name: "../x", File: "/x.wav"}}}, `voice name "../x"`},
		"two GPUs":            {SpeechConf{Enabled: true, Model: "lfm3-audio", GPUIDs: []int{0, 1}}, "lists one GPU"},
		"bad backend":         {SpeechConf{Enabled: true, Model: "lfm3-audio", Backend: "opencl"}, "backend"},
		"both forms":          {SpeechConf{Enabled: true, Model: "lfm3-audio", Models: []SpeechModelConf{{Model: "lfm3-audio"}}}, "not both"},
		"same port":           {SpeechConf{Enabled: true, Models: []SpeechModelConf{{Model: "lfm3-audio", Port: 9200}, {Model: "qwen3-tts", Port: 9200, Voices: voice}}}, "port 9200 is used twice"},
	} {
		err := c.conf.check()
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
	ok := SpeechConf{Enabled: true, ServerBin: "/opt/audiocpp_server", Models: []SpeechModelConf{{Model: "ming3-tts"}, {Model: "qwen3-tts", Voices: voice}, {Model: "lfm3-audio"}}}
	if err := ok.check(); err != nil {
		t.Errorf("a good section: %v", err)
	}
	es := ok.Entries()
	if es[0].Name != "ming3-tts" || es[0].Port != DefaultSpeechPort || es[2].Port != DefaultSpeechPort+2 || es[0].Wait != defaultSpeechWait {
		t.Errorf("defaults: %+v", es)
	}
	if v, _ := es[1].Voice(""); v.ID != "me" || v.File != "/voices/me.wav" {
		t.Errorf("the configured voice: %+v", v)
	}

	cfg := newTestConfig(t)
	cfg.ImageRecognition = ImageRecConf{Enabled: true}
	cfg.TextToSpeech = SpeechConf{Enabled: true, Model: "lfm3-audio", Port: defaultReaderPort}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "image reader's port") {
		t.Errorf("a port shared with the image reader: %v", err)
	}
	cfg.TextToSpeech.Port = 0
	cfg.Instances = []InstanceConf{{Name: "lfm3-audio", Model: "/m.gguf", Port: 9090, GPUIDs: []int{0}}}
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "belongs to text to speech") {
		t.Errorf("an instance named like a voice model: %v", err)
	}
	cfg.Instances = nil
	if err := cfg.AddInstance(InstanceConf{Name: "x", Model: "/m.gguf", Port: DefaultSpeechPort, GPUIDs: []int{0}}); err == nil {
		t.Error("an instance took a voice model's port")
	}
}
