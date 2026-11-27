package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestPromptEnhancerConfigRules(t *testing.T) {
	inst := "\ninstances:\n  - {name: chat, model: /m.gguf, port: %d, gpu_ids: [0]}\n"
	withPort := func(p int) string { return strings.Replace(inst, "%d", strconv.Itoa(p), 1) }
	const reader = "\nimage_recognition: {enabled: true}"
	const own = "model: unsloth/Qwen3-4B-GGUF:Q4_K_M"
	for in, ok := range map[string]bool{
		// The default: the image reader's model, nothing of its own.
		"prompt_enhancer: {enabled: true}" + reader:                                                                                           true,
		"prompt_enhancer: {enabled: true, model: image-reader}" + reader:                                                                      true,
		"prompt_enhancer: {enabled: true, model: Image-Reader}" + reader:                                                                      true,
		"prompt_enhancer: {enabled: true, timeout: 1m}" + reader:                                                                              true,
		"prompt_enhancer: {enabled: true}":                                                                                                    false, // no reader to use
		"prompt_enhancer: {enabled: false}":                                                                                                   true,
		"prompt_enhancer: {enabled: true, gpu_ids: [4]}" + reader:                                                                             false, // only for a model of its own
		"prompt_enhancer: {enabled: true, port: 9300}" + reader:                                                                               false,
		"prompt_enhancer: {enabled: true, extra_args: [-np, '1']}" + reader:                                                                   false,
		"prompt_enhancer: {enabled: true, context_length: 4096}" + reader:                                                                     false,
		"prompt_enhancer: {enabled: true, timeout: -1s}" + reader:                                                                             false,
		"prompt_enhancer: {enabled: true, gpu: 1}" + reader:                                                                                   false, // typo'd key
		"prompt_enhancer: {enabled: true}" + reader + withPort(9120):                                                                          true,  // no port of its own
		"prompt_enhancer: {enabled: true}" + reader + "\ninstances:\n  - {name: prompt-enhancer, model: /m.gguf, port: 9100, gpu_ids: [0]}\n": true,
		// A model of its own.
		"prompt_enhancer: {enabled: true, " + own + "}":                                                                                      true,
		"prompt_enhancer: {enabled: true, " + own + ", gpu_ids: [4], port: 9200}":                                                            true,
		"prompt_enhancer: {enabled: true, model: /models/z.gguf, extra_args: [-np, '1']}":                                                    true,
		"prompt_enhancer: {enabled: true, model: 'not a repo'}":                                                                              false,
		"prompt_enhancer: {enabled: true, model: 'a/b:Q4;rm'}":                                                                               false,
		"prompt_enhancer: {enabled: true, " + own + ", port: 70000}":                                                                         false,
		"prompt_enhancer: {enabled: true, " + own + ", port: 8080}":                                                                          false, // the manager's port
		"prompt_enhancer: {enabled: true, " + own + ", gpu_ids: [-1]}":                                                                       false,
		"prompt_enhancer: {enabled: true, " + own + ", context_length: -4}":                                                                  false,
		"prompt_enhancer: {enabled: true, " + own + "}" + withPort(9120):                                                                     false, // port taken
		"prompt_enhancer: {enabled: true, " + own + ", port: 9300}" + withPort(9120):                                                         true,
		"prompt_enhancer: {enabled: true, " + own + ", port: 9095}" + reader:                                                                 false,
		"prompt_enhancer: {enabled: true, " + own + ", port: 9096}\nimage_generation: {enabled: true}":                                       false,
		"prompt_enhancer: {enabled: true, " + own + ", port: 9110}\ntext_to_speech: {enabled: true}":                                         false,
		"prompt_enhancer: {enabled: true, " + own + "}\nimage_generation: {enabled: true, name: prompt-enhancer}":                            false,
		"prompt_enhancer: {enabled: true, " + own + "}\ninstances:\n  - {name: prompt-enhancer, model: /m.gguf, port: 9100, gpu_ids: [0]}\n": false,
	} {
		cfg, err := DecodeConfig([]byte("server_bin: /bin/true\nmanager_port: 8080\n" + in))
		if err == nil {
			err = cfg.Validate()
		}
		if (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok %v", in, err, ok)
		}
	}

	if (PromptEnhancerConf{Enabled: true}).ownInstance() || (PromptEnhancerConf{Enabled: true, Model: " image-reader "}).ownInstance() {
		t.Error("the default must use the image reader")
	}
	def := PromptEnhancerConf{Enabled: true, Model: " unsloth/Qwen3-4B-GGUF:Q4_K_M "}.InstanceConf()
	ctx, jinja := defaultEnhancerCtx, true
	want := InstanceConf{Name: "prompt-enhancer", Model: "unsloth/Qwen3-4B-GGUF:Q4_K_M", Port: 9120, GPUIDs: []int{0}, AutoStart: true,
		ContextLength: &ctx, Jinja: &jinja, ExtraArgs: &[]string{}, Role: RolePromptEnhancer}
	if !reflect.DeepEqual(def, want) {
		t.Errorf("own enhancer instance:\n got %+v\nwant %+v", def, want)
	}

	// A save keeps the section as written and doesn't add one to configs without it.
	dir := t.TempDir()
	for name, in := range map[string]string{
		"with":    "server_bin: /bin/true\nimage_recognition:\n  enabled: true\nprompt_enhancer:\n  enabled: true\n  timeout: 1m\n",
		"without": "server_bin: /bin/true\n",
	} {
		path := filepath.Join(dir, name+".yaml")
		os.WriteFile(path, []byte(in), 0o600)
		cfg, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		cfg.Mu.Lock()
		cfg.NGL = 12
		err = cfg.saveLocked()
		cfg.Mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		out, _ := os.ReadFile(path)
		again, err := LoadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		if name == "with" && !reflect.DeepEqual(again.PromptEnhancer, PromptEnhancerConf{Enabled: true, Timeout: Duration{time.Minute}}) {
			t.Errorf("prompt_enhancer lost on save:\n%s", out)
		}
		if name == "without" && strings.Contains(string(out), "prompt_enhancer") {
			t.Errorf("a config without the enhancer gained the section:\n%s", out)
		}
	}
}
