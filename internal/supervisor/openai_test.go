package supervisor

import (
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestBuildLaunchSetsAlias(t *testing.T) {
	cfg := launchCfg("metal", 0)
	spec, err := BuildLaunch(config.InstanceConf{Name: "qwen", Model: "/m/a.gguf", Port: 9001, GPUIDs: []int{0}}, cfg)
	if err != nil || !strings.Contains(joined(spec.Args), " --alias qwen") {
		t.Errorf("args %q %v", joined(spec.Args), err)
	}
	own := []string{"-a", "mine"}
	spec, _ = BuildLaunch(config.InstanceConf{Name: "qwen", Model: "/m/a.gguf", Port: 9001, GPUIDs: []int{0}, ExtraArgs: &own}, cfg)
	if strings.Contains(joined(spec.Args), "--alias") {
		t.Errorf("extra_args' own alias must win: %q", joined(spec.Args))
	}
}
