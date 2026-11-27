package enhancer

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// The system prompts are BFL's file byte for byte; an edit would no longer be
// what the model was tuned on.
func TestPupSystemPromptsAreBFLs(t *testing.T) {
	sum := sha256.Sum256(pupPromptsJSON)
	if got := hex.EncodeToString(sum[:]); got != "b5da3ed8bc04ab59dbdb747930f7dbff847e868903fed8028f85ee1a4ac82fb4" {
		t.Errorf("pup_system_prompts.json changed: sha256 %s", got)
	}
	for _, k := range []string{enhanceT2I, enhanceI2I} {
		if !strings.Contains(EnhancerPrompts[k], "prompt upsampler") {
			t.Errorf("%s prompt: %.80q", k, EnhancerPrompts[k])
		}
	}
}

// By default the enhancer is the image reader: no instance, no VRAM of its
// own. Only a model of its own adds the prompt-enhancer instance.
func TestPromptEnhancerUsesTheReaderOrItsOwnInstance(t *testing.T) {
	names := func(mgr *supervisor.Manager) []string {
		out := []string{}
		for _, in := range mgr.Instances() {
			out = append(out, in.Conf.Name)
		}
		return out
	}
	cfg := newTestConfig(t)
	cfg.ImageRecognition = config.ImageRecConf{Enabled: true, GPUIDs: []int{4}}
	cfg.PromptEnhancer = config.PromptEnhancerConf{Enabled: true}
	cfg.Instances = []config.InstanceConf{{Name: "chat", Model: "/m.gguf", Port: 9090, GPUIDs: []int{0}}}
	if got := names(supervisor.NewManager(cfg)); !slices.Equal(got, []string{"chat", "image-reader"}) {
		t.Fatalf("with the reader, managed instances: %v", got)
	}
	if err := cfg.AddInstance(config.InstanceConf{Name: "x", Model: "/m.gguf", Port: 9120, GPUIDs: []int{0}}); err != nil {
		t.Errorf("port 9120 is free when the reader enhances: %v", err)
	}
	p := NewPromptEnhancer(cfg.PromptEnhancer, cfg.ImageRecognition, supervisor.NewManager(cfg))
	if p.Name != config.ReaderName || p.Model != "unsloth/Qwen3.5-4B-GGUF:Q4_K_M" {
		t.Errorf("enhancer asks %q (%q)", p.Name, p.Model)
	}

	cfg = newTestConfig(t)
	cfg.ExtraArgs = []string{"--spec-type", "draft-mtp"}
	cfg.PromptEnhancer = config.PromptEnhancerConf{Enabled: true, Model: "unsloth/Qwen3-4B-GGUF:Q4_K_M", GPUIDs: []int{4}, ExtraArgs: []string{"-np", "1"}}
	cfg.Instances = []config.InstanceConf{{Name: "chat", Model: "/m.gguf", Port: 9090, GPUIDs: []int{0}}}
	mgr := supervisor.NewManager(cfg)
	if got := names(mgr); !slices.Equal(got, []string{"chat", "prompt-enhancer"}) {
		t.Fatalf("with its own model, managed instances: %v", got)
	}
	own := mgr.Get(config.EnhancerName)
	if own.Status().Role != config.RolePromptEnhancer {
		t.Errorf("role: %q", own.Status().Role)
	}
	spec, err := supervisor.BuildLaunch(own.Conf, cfg)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(spec.Args, " ")
	for _, want := range []string{"-hf unsloth/Qwen3-4B-GGUF:Q4_K_M", "--port 9120", "-c 8192", "--jinja", "-np 1"} {
		if !strings.Contains(line, want) {
			t.Errorf("enhancer args lack %q: %s", want, line)
		}
	}
	if strings.Contains(line, "draft-mtp") {
		t.Errorf("global extra_args reached the enhancer: %s", line)
	}
	if !slices.Contains(spec.Env, "GGML_VK_VISIBLE_DEVICES=4") {
		t.Errorf("enhancer GPU: %v", spec.Env)
	}
	if err := cfg.AddInstance(config.InstanceConf{Name: "x", Model: "/m.gguf", Port: 9120, GPUIDs: []int{0}}); err == nil {
		t.Error("an instance may not take the enhancer's port")
	}
	if err := cfg.AddInstance(config.InstanceConf{Name: "prompt-enhancer", Model: "/m.gguf", Port: 9121, GPUIDs: []int{0}}); err == nil {
		t.Error("an instance may not take the enhancer's name")
	}
	if err := cfg.UpdateInstance("chat", config.InstanceConf{Name: "chat", Model: "/m.gguf", Port: 9120, GPUIDs: []int{0}}); err == nil {
		t.Error("an edit may not move an instance onto the enhancer's port")
	}
}

func TestCanvasRatioAndCleanEnhanced(t *testing.T) {
	for in, want := range map[string]string{"1024x1024": "1:1", "1344x768": "7:4", "768x1344": "4:7", "1152x896": "9:7", "": "1:1", "bogus": "1:1"} {
		if got := CanvasRatio(in); got != want {
			t.Errorf("canvasRatio(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"  plain  ":                        "plain",
		`"quoted all over"`:                "quoted all over",
		`A sign reads "OPEN" in red.`:      `A sign reads "OPEN" in red.`,
		`"Begins" and ends with "quotes"`:  `"Begins" and ends with "quotes"`,
		"<think>x</think>\n\nThe caption.": "The caption.",
		"<think>never closed":              "",
	} {
		if got, _ := cleanEnhanced(in); got != want {
			t.Errorf("cleanEnhanced(%q) = %q, want %q", in, got, want)
		}
	}
	long := strings.Repeat("é", maxEnhancedBytes)
	got, cut := cleanEnhanced(long)
	if !cut || len(got) > maxEnhancedBytes || !strings.HasPrefix(long, got) {
		t.Errorf("long answer: cut %v, %d bytes", cut, len(got))
	}
}
