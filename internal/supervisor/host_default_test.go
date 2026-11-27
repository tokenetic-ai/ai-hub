package supervisor

import (
	"slices"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// TestModelsListenOnThisMachineByDefault: a config without host starts
// llama-server with --host 127.0.0.1, so the network reaches the models only
// through AI Hub.
func TestModelsListenOnThisMachineByDefault(t *testing.T) {
	cfg, err := config.DecodeConfig([]byte("server_bin: /bin/true\ninstances:\n  - {name: a, model: /m.gguf, port: 9001, gpu_ids: [0]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	spec, err := BuildLaunch(cfg.Instances[0], cfg)
	if err != nil {
		t.Fatal(err)
	}
	if i := slices.Index(spec.Args, "--host"); i < 0 || spec.Args[i+1] != "127.0.0.1" {
		t.Errorf("args: %q", spec.Args)
	}
}
