package supervisor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

var errSpeechFileMissing = errors.New("its model file isn't downloaded yet; AI Hub fetches it when it starts or when you start the model")

// SpeechConfDir holds the config files audiocpp_server is started with.
var SpeechConfDir = sync.OnceValues(func() (string, error) {
	return os.MkdirTemp("", "ai-hub-speech-")
})

// audioCppBackend is audio.cpp's name for the backend the model runs on.
func audioCppBackend(c config.SpeechConf, gpuBackend string) string {
	if c.Backend != "" {
		return c.Backend
	}
	switch gpuBackend {
	case "rocm", "rocm_rocr":
		return "hip"
	case "cuda", "metal":
		return gpuBackend
	default:
		return "vulkan"
	}
}

// buildSpeechLaunch is audiocpp_server's command line, with the config file
// it reads; ok is false for a llama-server model, which launches like any
// instance. audiocpp_server always listens on loopback and without its web
// UI: browsers reach the model only through the manager.
func buildSpeechLaunch(conf config.InstanceConf, cfg *config.Config) (spec launchSpec, ok bool, err error) {
	cfg.Mu.RLock()
	c := cfg.TextToSpeech
	backend, gpuEnv := cfg.GPUBackend, cfg.GPUEnvVar()
	cfg.Mu.RUnlock()
	e, found := c.EntryFor(conf.Name)
	if !found || e.Preset.Label == "" {
		return launchSpec{}, true, fmt.Errorf("%s isn't a voice model in text_to_speech", conf.Name)
	}
	if e.Preset.Engine != config.EngineAudioCpp {
		return launchSpec{}, false, nil
	}
	local, have := e.Preset.File.LocalPath()
	if !have {
		return launchSpec{}, true, errSpeechFileMissing
	}
	be := audioCppBackend(c, backend)
	server := map[string]any{
		"host": "127.0.0.1", "port": conf.Port, "backend": be, "device": 0,
		"lazy_load": false, "log_request_body": false, "max_request_body_bytes": 16 << 20,
		"models": []map[string]any{{
			"id": e.Name, "family": e.Preset.Family, "path": local, "task": "tts", "mode": "offline",
			"default_request_options": e.Preset.Options,
		}},
	}
	data, _ := json.MarshalIndent(server, "", "  ")
	dir, err := SpeechConfDir()
	if err != nil {
		return launchSpec{}, true, fmt.Errorf("making a folder for audiocpp_server's config: %w", err)
	}
	file := filepath.Join(dir, e.Name+".json")
	if err := os.WriteFile(file, data, 0o600); err != nil {
		return launchSpec{}, true, fmt.Errorf("writing audiocpp_server's config: %w", err)
	}
	spec = launchSpec{bin: c.ServerBin, host: "127.0.0.1", Args: []string{"--config", file, "--no-ui", "--log"}}
	if gpuEnv != "" && be != "cpu" {
		spec.Env = append(spec.Env, gpuEnv+"="+strings.Join(intsToStrings(conf.GPUIDs), ","))
		if gpuEnv == "CUDA_VISIBLE_DEVICES" {
			spec.Env = append(spec.Env, "CUDA_DEVICE_ORDER=PCI_BUS_ID")
		}
	}
	if conf.ExtraArgs != nil {
		spec.Args = append(spec.Args, *conf.ExtraArgs...)
	}
	return spec, true, nil
}
