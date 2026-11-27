package supervisor

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestSpeechLaunchAudioCpp(t *testing.T) {
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	dir := useSpeechConfDir(t)
	cfg := newTestConfig(t)
	cfg.GPUBackend = "rocm"
	cfg.TextToSpeech = config.SpeechConf{Enabled: true, ServerBin: "/opt/audiocpp_server", Model: "ming3-tts", GPUIDs: []int{3}, ExtraArgs: []string{"--threads", "4"}}
	e := cfg.TextToSpeech.Entries()[0]
	if _, err := BuildLaunch(e.InstanceConf(), cfg); err != errSpeechFileMissing {
		t.Fatalf("launch without the model file: %v", err)
	}
	f := *e.Preset.File
	placeFile(t, f, f.Rev, f.Size)
	spec, err := BuildLaunch(e.InstanceConf(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	conf := filepath.Join(dir, "ming3-tts.json")
	if spec.bin != "/opt/audiocpp_server" || spec.host != "127.0.0.1" || !slices.Equal(spec.Args, []string{"--config", conf, "--no-ui", "--log", "--threads", "4"}) {
		t.Errorf("command line: %s %q (host %s)", spec.bin, spec.Args, spec.host)
	}
	if !slices.Contains(spec.Env, "HIP_VISIBLE_DEVICES=3") {
		t.Errorf("env: %q", spec.Env)
	}
	b, err := os.ReadFile(conf)
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(conf); fi.Mode().Perm() != 0o600 {
		t.Errorf("config file mode %v", fi.Mode().Perm())
	}
	var got struct {
		Host    string `json:"host"`
		Port    int    `json:"port"`
		Backend string `json:"backend"`
		Models  []struct {
			ID, Family, Path, Task, Mode string
			Options                      map[string]any `json:"default_request_options"`
		} `json:"models"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	local, _ := f.LocalPath()
	m := got.Models[0]
	if got.Host != "127.0.0.1" || got.Port != config.DefaultSpeechPort || got.Backend != "hip" || m.ID != "ming3-tts" || m.Family != "ming3_tts" ||
		m.Path != local || m.Task != "tts" || m.Mode != "offline" || m.Options["template_name"] != "ip" {
		t.Errorf("audiocpp_server config:\n%s", b)
	}
	cfg.TextToSpeech.Backend = "vulkan"
	BuildLaunch(e.InstanceConf(), cfg)
	if b, _ := os.ReadFile(conf); !strings.Contains(string(b), `"backend": "vulkan"`) {
		t.Errorf("backend override ignored:\n%s", b)
	}
	cfg.TextToSpeech.Backend = "cpu"
	if spec, _ := BuildLaunch(e.InstanceConf(), cfg); len(spec.Env) != 0 {
		t.Errorf("a CPU run still picks GPUs: %q", spec.Env)
	}
}

func TestSpeechLaunchLlamaServer(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.ExtraArgs = []string{"--model-draft", "/d.gguf"}
	cfg.TextToSpeech = config.SpeechConf{Enabled: true, Model: "lfm3-audio", GPUIDs: []int{4}}
	ic := cfg.TextToSpeech.Entries()[0].InstanceConf()
	if !ic.AutoStart || ic.Role != config.RoleSpeech {
		t.Errorf("instance: %+v", ic)
	}
	spec, err := BuildLaunch(ic, cfg)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(spec.Args, " ")
	for _, want := range []string{"-hf LiquidAI/LFM3-Audio-2B-GGUF:Q8_0", "--port 9110", "-c 4096", "-ctk f16", "-ctv f16", "--jinja", "-np 1"} {
		if !strings.Contains(line, want) {
			t.Errorf("missing %q in %s", want, line)
		}
	}
	if strings.Contains(line, "--model-draft") || spec.bin != "/bin/true" {
		t.Errorf("a voice model got the chat models' flags or binary: %s %s", spec.bin, line)
	}
}
