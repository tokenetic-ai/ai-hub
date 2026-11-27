package config

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

// TestBlockedExtraArgs: flags that let a model server run commands, read or
// write files, serve folders, download or connect out are refused in every
// spelling; the everyday ones pass.
func TestBlockedExtraArgs(t *testing.T) {
	refused := [][]string{
		{"--tools", "all"}, {"--tools=all"}, {"--tools-runtime", "docker:x"}, {"-ag"}, {"--agent"},
		{"--mcp-servers-config", "/x.json"}, {"--mcp-servers-json", "{}"}, {"--allow-unauthenticated-tools"},
		{"--video-ffmpeg-dir", "/tmp"},
		{"--path", "/"}, {"--path=/"}, {"--log-file", "/etc/x"}, {"--log-prompts-dir", "/tmp"},
		{"--slot-save-path", "/tmp"}, {"--ssl-key-file", "/k"}, {"--ssl-cert-file", "/c"}, {"--api-key-file", "/etc/passwd"},
		{"--media-path", "/"}, {"--models-dir", "/"}, {"--models-preset", "/x.ini"},
		{"--chat-template-file", "/etc/passwd"}, {"--grammar-file", "/etc/passwd"}, {"-jf", "/x"}, {"--json-schema-file", "/x"},
		{"--ui-config-file", "/x"}, {"--webui-config-file", "/x"}, {"-lcs", "/x"}, {"-lcd", "/x"},
		{"--lookup-cache-static", "/x"}, {"--lookup-cache-dynamic", "/x"},
		{"-hf", "a/b"}, {"-hfr", "a/b"}, {"--hf-repo", "a/b"}, {"--hf-repo=a/b:Q4_K_M"},
		{"-hfd", "a/b"}, {"-hfrd", "a/b"}, {"--hf-repo-draft", "a/b"}, {"--spec-draft-hf", "a/b"},
		{"-dr", "gemma3"}, {"--docker-repo", "gemma3"}, {"--rpc", "10.0.0.2:50052"}, {"--connect"}, {"--connect-code", "x"},
		{"--ui-mcp-proxy"}, {"--webui-mcp-proxy"}, {"--media-allow-private-urls"},
		{"--gpt-oss-20b-default"}, {"--fim-qwen-7b-spec"}, {"--vision-gemma-4b-default"}, {"--embd-gemma-default"},
		{"--serve-html-path", "/etc/passwd"}, {"-o", "/tmp/x.png"}, {"--output", "/tmp/x.png"}, {"--preview-path", "/tmp/p.png"},
		// A download address must be on Hugging Face, where AI Hub gets models.
		{"-mu", "http://192.168.1.1/x.gguf"}, {"--model-url", "https://evil.example/x.gguf"},
		{"--model-url=http://huggingface.co/a/b/resolve/main/x.gguf"}, {"--mmproj-url", "https://huggingface.co.evil.example/x"},
		{"-mmu", "file:///etc/passwd"}, {"--mmproj-url"},
		{"-np", "1", "--tools", "all"},
	}
	for _, args := range refused {
		err := CheckExtraArgs("extra_args", args)
		if err == nil {
			t.Errorf("%q passed", args)
			continue
		}
		if !strings.Contains(err.Error(), "isn't allowed in extra_args") && !strings.Contains(err.Error(), "huggingface.co") {
			t.Errorf("%q: unclear error %q", args, err)
		}
	}
	if err := CheckExtraArgs("extra_args", []string{"--tools", "all"}); err == nil || err.Error() != "--tools isn't allowed in extra_args: it lets the model run commands on this machine" {
		t.Errorf("--tools: %v", err)
	}

	allowed := [][]string{
		{"-fa", "on"}, {"--temp", "0.7"}, {"--flash-attn=on"}, {"-np", "1"}, {"-c", "8192"},
		{"--chat-template-kwargs", `{"enable_thinking": false, "x": "--tools"}`},
		{"--no-agent"}, {"-no-ag"}, {"--no-ui-mcp-proxy"}, {"--spec-default"}, {"-md", "/models/draft.gguf"},
		{"--mmproj", "/models/mmproj.gguf"}, {"--image-min-tokens", "256"}, {"--alias", "x"},
		{"--mmproj-url", "https://huggingface.co/unsloth/Qwen3.5-2B-GGUF/resolve/main/mmproj-F16.gguf"},
		{"--model-url=https://huggingface.co/a/b/resolve/main/x.gguf"},
		{"--override-kv", "tokenizer.ggml.add_bos_token=bool:false"},
	}
	for _, args := range allowed {
		if err := CheckExtraArgs("extra_args", args); err != nil {
			t.Errorf("%q refused: %v", args, err)
		}
	}
}

// TestBlockedExtraArgsEverywhere: every place a config gives a program extra
// arguments refuses the blocked flags, so neither a file, an import nor a
// section can set them.
func TestBlockedExtraArgsEverywhere(t *testing.T) {
	for name, yaml := range map[string]string{
		"global":                  "extra_args: [--tools, all]\n",
		"instance":                "instances:\n  - {name: a, model: /m.gguf, port: 9001, gpu_ids: [0], extra_args: [--path, /]}\n",
		"image_recognition":       "image_recognition: {enabled: false, extra_args: [--log-file, /tmp/x]}\n",
		"prompt_enhancer":         "prompt_enhancer: {enabled: false, model: /models/z.gguf, extra_args: [--rpc, 'x:1']}\n",
		"image_generation":        "image_generation: {enabled: false, extra_args: [--serve-html-path, /etc/passwd]}\n",
		"image_generation models": "image_generation: {enabled: false, models: [{model: flux2-klein-4b, extra_args: [-o, /tmp/x]}]}\n",
		"text_to_speech":          "text_to_speech: {enabled: false, extra_args: [--tools, all]}\n",
		"text_to_speech models":   "text_to_speech: {enabled: false, models: [{model: x, extra_args: [-ag]}]}\n",
		"docs embedder":           "docs: {embedder_args: [--media-path, /]}\n",
		"docs reranker":           "docs: {reranker_args: [--hf-repo, a/b]}\n",
	} {
		_, err := decodeAndValidate(validBase + yaml)
		if err == nil || !strings.Contains(err.Error(), "isn't allowed in") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := ValidateInstance(InstanceConf{Name: "a", Model: "/m.gguf", Port: 1, GPUIDs: []int{0}, ExtraArgs: &[]string{"--tools", "all"}}); err == nil {
		t.Error("an instance's extra_args are checked on their own")
	}
	if _, err := decodeAndValidate(validBase + "extra_args: [-fa, 'on', --temp, '0.7']\n"); err != nil {
		t.Errorf("everyday flags: %v", err)
	}
}

// TestExtraArgsChangeNeedsThePassword: any change to extra arguments, in
// Settings or a section, is made only once the admin confirmed it.
func TestExtraArgsChangeNeedsThePassword(t *testing.T) {
	cfg := newSectionsConfig(t)
	args := []string{"-np", "1"}
	reason, err := cfg.UpdateSettings(Settings{ExtraArgs: &args}, false)
	if !errors.Is(err, ErrConfirmNeeded) || !strings.Contains(reason, "extra arguments") || len(cfg.ExtraArgs) != 0 {
		t.Fatalf("unconfirmed: %q %v %v", reason, err, cfg.ExtraArgs)
	}
	line := "-np 1"
	if _, err := cfg.UpdateSettings(Settings{ExtraArgsLine: &line}, false); !errors.Is(err, ErrConfirmNeeded) {
		t.Fatalf("the one-line field: %v", err)
	}
	if _, err := cfg.UpdateSettings(Settings{ExtraArgs: &args}, true); err != nil || strings.Join(cfg.ExtraArgs, " ") != "-np 1" {
		t.Fatalf("confirmed: %v %v", err, cfg.ExtraArgs)
	}
	// The same arguments again, with another change, need no password.
	if reason, err := cfg.UpdateSettings(Settings{ExtraArgsLine: &line, NGL: ip(5)}, false); err != nil || reason != "" || cfg.NGL != 5 {
		t.Fatalf("unchanged arguments: %q %v", reason, err)
	}
	bad := []string{"--tools", "all"}
	if _, err := cfg.UpdateSettings(Settings{ExtraArgs: &bad}, true); err == nil || errors.Is(err, ErrConfirmNeeded) || !strings.Contains(err.Error(), "--tools") {
		t.Fatalf("a blocked flag, even confirmed: %v", err)
	}

	for name, raw := range map[string]string{
		"image_recognition": `{"enabled": false, "extra_args": ["-np", "1"]}`,
		"prompt_enhancer":   `{"enabled": false, "model": "/models/z.gguf", "extra_args": ["-np", "1"]}`,
		"image_generation":  `{"enabled": false, "extra_args": ["--diffusion-fa"]}`,
		"text_to_speech":    `{"enabled": false, "extra_args": ["-np", "1"]}`,
		"docs":              `{"embedder_args": ["-fa", "off"]}`,
	} {
		reason, err := cfg.SetSection(name, []byte(raw), false)
		if !errors.Is(err, ErrConfirmNeeded) || !strings.Contains(reason, "extra arguments") {
			t.Errorf("%s unconfirmed: %q %v", name, reason, err)
			continue
		}
		if _, err := cfg.SetSection(name, []byte(raw), true); err != nil {
			t.Errorf("%s confirmed: %v", name, err)
		}
		if reason, err := cfg.SetSection(name, []byte(raw), false); err != nil || reason != "" {
			t.Errorf("%s unchanged: %q %v", name, reason, err)
		}
	}
	// A model's own arguments in the list form count too.
	models := `{"enabled": false, "models": [{"model": "flux2-klein-4b", "extra_args": ["--diffusion-fa"]}]}`
	if _, err := cfg.SetSection("image_generation", []byte(models), false); !errors.Is(err, ErrConfirmNeeded) {
		t.Errorf("an image model's own arguments: %v", err)
	}
	if _, err := cfg.SetSection("image_recognition", []byte(`{"enabled": false, "extra_args": ["--tools", "all"]}`), true); err == nil || !strings.Contains(err.Error(), "--tools") {
		t.Errorf("a blocked flag in a section: %v", err)
	}
}

// TestImportedExtraArgsNeedThePassword: an import that changes the global or
// an instance's extra arguments says so, like a sensitive section.
func TestImportedExtraArgsNeedThePassword(t *testing.T) {
	cfg := newSectionsConfig(t)
	same, err := LoadConfig(cfg.Path)
	if err != nil {
		t.Fatal(err)
	}
	if r := cfg.SensitiveChanges(same); len(r) != 0 {
		t.Fatalf("the same file: %v", r)
	}
	n, _ := LoadConfig(cfg.Path)
	n.ExtraArgs = []string{"-np", "1"}
	if r := cfg.SensitiveChanges(n); len(r) != 1 || !strings.Contains(r[0], "extra arguments") {
		t.Errorf("global extra_args: %v", r)
	}
	n, _ = LoadConfig(cfg.Path)
	own := []string{"-np", "1"}
	n.Instances = append(n.Instances, InstanceConf{Name: "new", Model: "/m.gguf", Port: 9301, GPUIDs: []int{0}, ExtraArgs: &own})
	if r := cfg.SensitiveChanges(n); len(r) != 1 || !strings.Contains(r[0], "new") {
		t.Errorf("a new instance with its own extra_args: %v", r)
	}
	n.Instances[len(n.Instances)-1].ExtraArgs = nil
	if r := cfg.SensitiveChanges(n); len(r) != 0 {
		t.Errorf("a new instance on the global extra_args: %v", r)
	}

	// The section side of an import: a reader's extra_args.
	n, _ = LoadConfig(cfg.Path)
	n.ImageRecognition.ExtraArgs = []string{"-np", "1"}
	if r := cfg.SensitiveChanges(n); len(r) != 1 || !strings.HasPrefix(r[0], "image_recognition:") {
		t.Errorf("image_recognition extra_args: %v", r)
	}
}

// TestInstanceArgsChanged: nil (follow the global extra_args) and [] (none)
// are different settings.
func TestInstanceArgsChanged(t *testing.T) {
	a, b, empty := []string{"-np", "1"}, []string{"-np", "2"}, []string{}
	for _, c := range []struct {
		old, n *[]string
		want   bool
	}{
		{nil, nil, false}, {&a, &a, false}, {&a, &[]string{"-np", "1"}, false},
		{nil, &a, true}, {&a, nil, true}, {&a, &b, true}, {nil, &empty, true}, {&empty, nil, true},
	} {
		if got := InstanceArgsChanged(c.old, c.n); got != c.want {
			t.Errorf("%v -> %v: %v", c.old, c.n, got)
		}
	}
}

// TestLoadRefusesBlockedExtraArgs: a hand-edited file with a blocked flag
// doesn't load, and the error says what to remove.
func TestLoadRefusesBlockedExtraArgs(t *testing.T) {
	path := writeConfig(t, validBase+"extra_args: [--tools, all]\n")
	_, err := LoadConfig(path)
	if err == nil || !strings.Contains(err.Error(), filepath.Base(path)) || !strings.Contains(err.Error(), "run commands") {
		t.Fatalf("load: %v", err)
	}
}
