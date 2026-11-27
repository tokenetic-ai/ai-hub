package app

import (
	"encoding/json"
	"net/http"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func TestChatImageLoRAs(t *testing.T) {
	ir := newImageRig(t, config.ImageModelConf{Model: "z-image-turbo", LoraDir: filepath.Join(t.TempDir(), "loras"), LoRAs: []string{"z-pixel-art"}},
		config.ImageModelConf{Model: "qwen-image-edit-2511", LoRAs: []string{"qie-object-remover"}})
	e, _ := ir.ws.ImageGen.Model("z-image-turbo")
	writeFile(t, e.LoraPath("mine.safetensors"), "x")
	pixel := "ai-hub/z-image-turbo/z-pixel-art.safetensors"

	_, b := ir.do(t, "GET", "/api/status", nil)
	var status struct {
		ImageModels []imagegen.ImageModelStatus `json:"image_models"`
	}
	json.Unmarshal(b, &status)
	if len(status.ImageModels) != 2 || len(status.ImageModels[0].LoRAs) != 2 || status.ImageModels[0].LoRAs[1].ID != "mine.safetensors" ||
		status.ImageModels[0].LoraDir == "" || status.ImageModels[1].LoraDir != "" || status.ImageModels[1].LoraFixed != "Lightning (4 steps)" {
		t.Fatalf("status: %s", b)
	}

	c := ir.chatWith(t, "z-image-turbo", map[string]any{"loras": map[string]any{
		"z-image-turbo":        []any{map[string]any{"id": pixel, "w": 0.8}, map[string]any{"id": "mine.safetensors", "w": 1.25}, map[string]any{"id": "mine.safetensors", "w": 0}},
		"qwen-image-edit-2511": []any{map[string]any{"id": "not for this model"}},
	}})
	ir.send(t, c.ID, "Pixel art style. a castle")
	v := ir.waitReply(t, c.ID)
	if v.Status != store.VariantDone {
		t.Fatalf("reply: %+v", v)
	}
	var st imagegen.ImageStats
	json.Unmarshal(v.Stats, &st)
	if !slices.Equal(st.LoRAs, []string{"Pixel art 0.8", "mine 1.25"}) {
		t.Errorf("stats: %+v", st)
	}
	zb, _ := ir.sds["z-image-turbo"].Snapshot()
	want := []any{map[string]any{"path": pixel, "multiplier": 0.8}, map[string]any{"path": "mine.safetensors", "multiplier": 1.25}}
	if !reflect.DeepEqual(zb[0]["lora"], want) {
		t.Errorf("lora: %v", zb[0]["lora"])
	}

	// The edit model keeps its Lightning LoRA first and adds the picked one.
	q := ir.chatWith(t, "qwen-image-edit-2511", map[string]any{"loras": map[string]any{
		"qwen-image-edit-2511": []any{map[string]any{"id": "ai-hub/qwen-image-edit-2511/qie-object-remover.safetensors", "w": 1}}}})
	ir.send(t, q.ID, "Remove the lamp", imgAtt("a.png", fakes.TinyPNG()))
	if v := ir.waitReply(t, q.ID); v.Status != store.VariantDone {
		t.Fatalf("edit: %+v", v)
	}
	qb, _ := ir.sds["qwen-image-edit-2511"].Snapshot()
	if l, _ := qb[0]["lora"].([]any); len(l) != 2 || l[0].(map[string]any)["path"] != "ai-hub/qwen-image-edit-2511/qwen-edit-lightning.safetensors" {
		t.Errorf("edit lora: %v", qb[0]["lora"])
	}

	for name, tc := range map[string]struct {
		picks []any
		want  string
	}{
		"gone":     {[]any{map[string]any{"id": "deleted.safetensors", "w": 1}}, `has no LoRA "deleted.safetensors"`},
		"too much": {[]any{map[string]any{"id": pixel, "w": 2.5}}, "between 0 and 2"},
		"too many": {[]any{map[string]any{"id": pixel}, map[string]any{"id": pixel}, map[string]any{"id": pixel}, map[string]any{"id": pixel}, map[string]any{"id": pixel}}, "at most 4 LoRAs"},
	} {
		c := ir.chatWith(t, "z-image-turbo", map[string]any{"loras": map[string]any{"z-image-turbo": tc.picks}})
		ir.send(t, c.ID, "a castle")
		if v := ir.waitReply(t, c.ID); v.Status != store.VariantError || !strings.Contains(v.Error, tc.want) {
			t.Errorf("%s: %+v", name, v)
		}
	}
}

func TestV1ImagesLoRAs(t *testing.T) {
	ir := newImageRig(t, config.ImageModelConf{Model: "z-image-turbo", LoraDir: filepath.Join(t.TempDir(), "loras"), LoRAs: []string{"z-pixel-art"}},
		config.ImageModelConf{Model: "qwen-image-edit-2511"})
	z, _ := ir.ws.ImageGen.Model("z-image-turbo")
	q, _ := ir.ws.ImageGen.Model("qwen-image-edit-2511")
	writeFile(t, z.LoraPath("mine.safetensors"), "x")
	last := func(name string) map[string]any {
		sd := ir.sds[name]
		sd.Mu.Lock()
		defer sd.Mu.Unlock()
		return sd.Openai[len(sd.Openai)-1]
	}
	extra := func(prompt string) (string, map[string]any) {
		i := strings.Index(prompt, config.ExtraArgsOpen)
		if i < 0 {
			return prompt, nil
		}
		var m map[string]any
		json.Unmarshal([]byte(strings.TrimSuffix(prompt[i+len(config.ExtraArgsOpen):], config.ExtraArgsClose)), &m)
		return prompt[:i], m
	}

	resp, b := ir.do(t, "POST", "/v1/images/generations", map[string]any{"model": "z-image-turbo",
		"prompt": `a castle <sd_cpp_extra_args>{"sample_params":{"sample_steps":6},"lora":[{"path":"mine.safetensors","multiplier":0.5}]}</sd_cpp_extra_args>`,
		"lora":   []any{map[string]any{"path": "z-pixel-art", "multiplier": 0.7}}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	got := last("z-image-turbo")
	text, args := extra(got["prompt"].(string))
	want := []any{map[string]any{"path": z.LoraPath(z.LoraID("z-pixel-art")), "multiplier": 0.7}, map[string]any{"path": z.LoraPath("mine.safetensors"), "multiplier": 0.5}}
	if text != "a castle " || got["lora"] != nil || !reflect.DeepEqual(args["lora"], want) || args["sample_params"] == nil {
		t.Errorf("forwarded %q, args %v", got["prompt"], args)
	}

	if resp, b := ir.do(t, "POST", "/v1/images/generations", map[string]any{"model": "qwen-image-edit-2511", "prompt": "make it night"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if _, args := extra(last("qwen-image-edit-2511")["prompt"].(string)); !reflect.DeepEqual(args["lora"], []any{map[string]any{"path": q.LoraPath(q.LoraID(config.LightningLoRA)), "multiplier": 1.0}}) {
		t.Errorf("the edit model's own LoRA: %v", args)
	}
	if resp, _ := ir.do(t, "POST", "/v1/images/generations", map[string]any{"model": "z-image-turbo", "prompt": "plain"}); resp.StatusCode != http.StatusOK || last("z-image-turbo")["prompt"] != "plain" {
		t.Errorf("a request without LoRAs must pass as is: %v", last("z-image-turbo")["prompt"])
	}

	for name, body := range map[string]map[string]any{
		"raw path in the block": {"prompt": `x <sd_cpp_extra_args>{"lora":[{"path":"/etc/passwd"}]}</sd_cpp_extra_args>`},
		"unknown":               {"prompt": "x", "lora": []any{map[string]any{"path": "sdxl"}}},
		"not a list":            {"prompt": "x", "lora": "z-pixel-art"},
		"two blocks":            {"prompt": "<sd_cpp_extra_args>{}</sd_cpp_extra_args><sd_cpp_extra_args>{}</sd_cpp_extra_args>"},
		"unclosed":              {"prompt": "x <sd_cpp_extra_args>{"},
	} {
		body["model"] = "z-image-turbo"
		if resp, b := ir.do(t, "POST", "/v1/images/generations", body); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
}
