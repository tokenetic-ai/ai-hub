package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
)

func TestImageRecognitionConfigRules(t *testing.T) {
	inst := "\ninstances:\n  - {name: chat, model: /m.gguf, port: %d, gpu_ids: [0]}\n"
	withPort := func(p int) string { return strings.Replace(inst, "%d", strconv.Itoa(p), 1) }
	for in, ok := range map[string]bool{
		"image_recognition: {enabled: true}":                                                                                   true,
		"image_recognition: {enabled: true, model: qwen3.5-4b, gpu_ids: [4], port: 9200}":                                      true,
		"image_recognition: {enabled: true, model: ggml-org/gemma-4-E4B-it-GGUF:Q4_0}":                                         true,
		"image_recognition: {enabled: true, model: /models/r.gguf, extra_args: [--mmproj, x]}":                                 true,
		"image_recognition: {enabled: true, model: 'not a repo'}":                                                              false,
		"image_recognition: {enabled: true, model: 'a/b:Q4;rm'}":                                                               false,
		"image_recognition: {enabled: true, port: 70000}":                                                                      false,
		"image_recognition: {enabled: true, port: 8080}":                                                                       false, // the manager's port
		"image_recognition: {enabled: true, gpu_ids: [-1]}":                                                                    false,
		"image_recognition: {enabled: true, timeout: -1s}":                                                                     false,
		"image_recognition: {enabled: true, context_length: -4}":                                                               false,
		"image_recognition: {enabled: true, gpu: 1}":                                                                           false, // typo'd key
		"image_recognition: {enabled: true}" + withPort(9095):                                                                  false, // port taken
		"image_recognition: {enabled: false}" + withPort(9095):                                                                 true,
		"image_recognition: {enabled: true, port: 9300}" + withPort(9095):                                                      true,
		"image_recognition: {enabled: true}\ninstances:\n  - {name: image-reader, model: /m.gguf, port: 9100, gpu_ids: [0]}\n": false,
	} {
		cfg, err := DecodeConfig([]byte("server_bin: /bin/true\nmanager_port: 8080\n" + in))
		if err == nil {
			err = cfg.Validate()
		}
		if (err == nil) != ok {
			t.Errorf("%s: err = %v, want ok %v", in, err, ok)
		}
	}

	def := ImageRecConf{Enabled: true}.InstanceConf()
	ctx, jinja := defaultReaderCtx, true
	want := InstanceConf{Name: "image-reader", Model: "unsloth/Qwen3.5-4B-GGUF:Q4_K_M", Port: 9095, GPUIDs: []int{0}, AutoStart: true,
		ContextLength: &ctx, Jinja: &jinja, ExtraArgs: &[]string{"--image-min-tokens", "256"}, Role: RoleReader}
	if !reflect.DeepEqual(def, want) {
		t.Errorf("default reader instance:\n got %+v\nwant %+v", def, want)
	}
	for name, ref := range map[string]string{"Qwen3.5-4B": "unsloth/Qwen3.5-4B-GGUF:Q4_K_M", "qwen3.5-2b": "unsloth/Qwen3.5-2B-GGUF:Q4_K_M",
		"qwen3.5-4b-heretic": "darrellbest/Qwen3.5-4B-Heretic-GGUF:Q4_K_M"} {
		if m := (ImageRecConf{Model: name}).ModelOrDefault(); m != ref {
			t.Errorf("preset %s: %q", name, m)
		}
	}
	if own := (ImageRecConf{ExtraArgs: []string{"--image-min-tokens", "1024"}}).InstanceConf(); !reflect.DeepEqual(*own.ExtraArgs, []string{"--image-min-tokens", "1024"}) {
		t.Errorf("an image-min-tokens in extra_args must replace the default: %v", *own.ExtraArgs)
	}

	// A save keeps the section as written and doesn't add one to configs without it.
	dir := t.TempDir()
	for name, in := range map[string]string{
		"with":    "server_bin: /bin/true\nimage_recognition:\n  enabled: true\n  model: qwen3.5-4b\n  gpu_ids: [4]\n",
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
		if name == "with" && !reflect.DeepEqual(again.ImageRecognition, ImageRecConf{Enabled: true, Model: "qwen3.5-4b", GPUIDs: []int{4}}) {
			t.Errorf("image_recognition lost on save:\n%s", out)
		}
		if name == "without" && strings.Contains(string(out), "image_recognition") {
			t.Errorf("a config without the reader gained the section:\n%s", out)
		}
	}
}
