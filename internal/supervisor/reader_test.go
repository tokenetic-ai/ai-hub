package supervisor

import (
	"slices"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// The reader is one more managed instance with its own flags: the global
// extra_args (a draft model, -np 1) are for the chat models.
func TestReaderRunsAsItsOwnInstance(t *testing.T) {
	cfg := newTestConfig(t)
	cfg.ExtraArgs = []string{"--spec-type", "draft-mtp"}
	cfg.ImageRecognition = config.ImageRecConf{Enabled: true, GPUIDs: []int{4}, ExtraArgs: []string{"-fa", "on"}}
	cfg.Instances = []config.InstanceConf{{Name: "chat", Model: "/m.gguf", Port: 9090, GPUIDs: []int{0}}}
	mgr := NewManager(cfg)
	names := []string{}
	for _, in := range mgr.Instances() {
		names = append(names, in.Conf.Name)
	}
	if !slices.Equal(names, []string{"chat", "image-reader"}) {
		t.Fatalf("managed instances: %v", names)
	}
	r := mgr.Get("image-reader")
	if r.Status().Role != config.RoleReader || mgr.Get("chat").Status().Role != "" {
		t.Errorf("roles: %q %q", r.Status().Role, mgr.Get("chat").Status().Role)
	}
	spec, err := BuildLaunch(r.Conf, cfg)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(spec.Args, " ")
	for _, want := range []string{"-hf unsloth/Qwen3.5-4B-GGUF:Q4_K_M", "--port 9095", "-c 16384", "--jinja", "--image-min-tokens 256 -fa on"} {
		if !strings.Contains(line, want) {
			t.Errorf("reader args lack %q: %s", want, line)
		}
	}
	if strings.Contains(line, "draft-mtp") {
		t.Errorf("global extra_args reached the reader: %s", line)
	}
	if !slices.Contains(spec.Env, "GGML_VK_VISIBLE_DEVICES=4") {
		t.Errorf("reader GPU: %v", spec.Env)
	}

	if err := cfg.AddInstance(config.InstanceConf{Name: "x", Model: "/m.gguf", Port: 9095, GPUIDs: []int{0}}); err == nil {
		t.Error("an instance may not take the reader's port")
	}
	if err := cfg.AddInstance(config.InstanceConf{Name: "image-reader", Model: "/m.gguf", Port: 9096, GPUIDs: []int{0}}); err == nil {
		t.Error("an instance may not take the reader's name")
	}
	if err := cfg.UpdateInstance("chat", config.InstanceConf{Name: "chat", Model: "/m.gguf", Port: 9095, GPUIDs: []int{0}}); err == nil {
		t.Error("an edit may not move an instance onto the reader's port")
	}
}
