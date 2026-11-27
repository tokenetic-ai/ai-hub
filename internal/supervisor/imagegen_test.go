package supervisor

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

func TestImageGenConfigRules(t *testing.T) {
	base := "server_bin: /bin/true\n"
	on := "image_generation:\n  enabled: true\n  server_bin: /opt/sd-server\n"
	for name, tc := range map[string]struct{ yaml, want string }{
		"no binary":      {"image_generation:\n  enabled: true\n", "server_bin is required"},
		"unknown model":  {on + "  model: sdxl\n", `model "sdxl" is unknown`},
		"three gpus":     {on + "  gpu_ids: [0, 1, 2]\n", "at most two GPUs"},
		"manager port":   {"manager_port: 9096\n" + on, "AI Hub's own port"},
		"reader port":    {"image_recognition:\n  enabled: true\n  port: 9300\n" + on + "  port: 9300\n", "image reader's port"},
		"instance port":  {on + "instances:\n  - {name: a, model: /m.gguf, port: 9096, gpu_ids: [0]}\n", "used by image generation"},
		"instance name":  {on + "instances:\n  - {name: image-gen, model: /m.gguf, port: 9100, gpu_ids: [0]}\n", "belongs to image generation"},
		"negative wait":  {on + "  timeout: -1s\n", "timeout must be >= 0"},
		"typo'd setting": {on + "  stepz: 8\n", "stepz"},
	} {
		cfg, err := config.DecodeConfig([]byte(base + tc.yaml))
		if err == nil {
			err = cfg.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error about %q", name, err, tc.want)
		}
	}

	cfg, err := config.DecodeConfig([]byte(base + on + "  gpu_ids: [3]\ninstances:\n  - {name: chat, model: /m.gguf, port: 9090, gpu_ids: [0]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	mgr := NewManager(cfg)
	var names []string
	for _, in := range mgr.Instances() {
		names = append(names, in.Conf.Name)
	}
	if !slices.Equal(names, []string{"chat", config.ImageGenName}) {
		t.Fatalf("managed instances: %v", names)
	}
	g := mgr.Get(config.ImageGenName)
	if s := g.Status(); s.Role != config.RoleImageGen || s.Model != "leejet/FLUX.2-klein-4B-GGUF:Q8_0" || s.Port != 9096 || !slices.Equal(s.GPUIDs, []int{3}) {
		t.Errorf("image-gen status: %+v", s)
	}
	if g.Conf.AutoStart {
		t.Error("the manager must not boot image-gen itself: its files may still be downloading")
	}
	if err := cfg.AddInstance(config.InstanceConf{Name: "x", Model: "/m.gguf", Port: 9096, GPUIDs: []int{0}}); err == nil {
		t.Error("an instance may not take image-gen's port")
	}
}

func placeFile(t *testing.T, f config.ImageFile, rev string, size int64) {
	t.Helper()
	p := filepath.Join(f.SnapshotDir(rev), filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := fh.Truncate(size); err != nil {
		t.Fatal(err)
	}
	fh.Close()
}

func TestImageGenLaunchUsesTheCachedFiles(t *testing.T) {
	hub := t.TempDir()
	t.Setenv("HF_HUB_CACHE", hub)
	cfg := newTestConfig(t)
	cfg.GPUBackend = "rocm"
	cfg.Host = "0.0.0.0"
	cfg.ExtraArgs = []string{"--spec-type", "draft-mtp"}
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: "/opt/sd/sd-server", GPUIDs: []int{2}, ExtraArgs: []string{"--flash-attn", "off"}}
	ic := cfg.ImageGeneration.Entries()[0].InstanceConf()
	if _, err := BuildLaunch(ic, cfg); !errors.Is(err, config.ErrImageFilesMissing) {
		t.Fatalf("launch without files: %v", err)
	}
	_, p, _ := config.PresetByKey("")
	placeFile(t, p.Files[0], p.Files[0].Rev, p.Files[0].Size)
	placeFile(t, p.Files[1], p.Files[1].Rev, p.Files[1].Size)
	placeFile(t, p.Files[2], "main", p.Files[2].Size) // fetched from the Models page
	spec, err := BuildLaunch(ic, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if spec.bin != "/opt/sd/sd-server" || spec.host != "127.0.0.1" {
		t.Errorf("bin %q host %q: sd-server must listen on loopback only", spec.bin, spec.host)
	}
	line := strings.Join(spec.Args, " ")
	for _, want := range []string{
		"--listen-ip 127.0.0.1 --listen-port 9096",
		"--diffusion-model " + filepath.Join(hub, "models--leejet--FLUX.2-klein-4B-GGUF", "snapshots", p.Files[0].Rev, "flux-2-klein-4b-Q8_0.gguf"),
		"--vae " + filepath.Join(hub, "models--Comfy-Org--Flux-2-Klein-4B", "snapshots", p.Files[1].Rev, "split_files", "vae", "flux2-vae.safetensors"),
		"--llm " + filepath.Join(hub, "models--unsloth--Qwen3-4B-GGUF", "snapshots", "main", "Qwen3-4B-Q8_0.gguf"),
		"--steps 4 --cfg-scale 1 --sampling-method euler",
		"--eager-load",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("args lack %q:\n%s", want, line)
		}
	}
	if !strings.HasSuffix(line, "--flash-attn off") || strings.Contains(line, "draft-mtp") {
		t.Errorf("image-gen must get its own extra_args, last: %s", line)
	}
	if !slices.Equal(spec.Env, []string{"HIP_VISIBLE_DEVICES=2"}) {
		t.Errorf("env: %v", spec.Env)
	}
	placeFile(t, p.Files[2], "main", p.Files[2].Size-1)
	if _, err := BuildLaunch(ic, cfg); !errors.Is(err, config.ErrImageFilesMissing) {
		t.Errorf("a file of the wrong size counted as downloaded: %v", err)
	}
}

func TestImageGenHealthWaitsForTheModel(t *testing.T) {
	sd := fakes.NewFakeSD()
	sd.State = "loading"
	up := httptest.NewServer(sd)
	t.Cleanup(up.Close)
	cfg := newTestConfig(t)
	inst := NewInstance(config.ImageGenConf{Enabled: true, Port: portOf(t, up.URL)}.Entries()[0].InstanceConf(), cfg)
	if inst.CheckHealth(context.Background()) {
		t.Error("a model still loading counted as healthy")
	}
	sd.Mu.Lock()
	sd.State = "ready"
	sd.Mu.Unlock()
	if !inst.CheckHealth(context.Background()) {
		t.Error("a loaded model counted as unhealthy")
	}
}

func TestImageGenModelsConfig(t *testing.T) {
	base := "server_bin: /bin/true\n"
	head := "image_generation:\n  enabled: true\n  server_bin: /opt/sd-server\n"
	for name, tc := range map[string]struct{ yaml, want string }{
		"both forms":        {head + "  model: flux3-klein\n  models:\n    - model: z-image-turbo\n", "not both"},
		"unknown":           {head + "  models:\n    - model: sdxl\n", `model "sdxl" is unknown`},
		"same model twice":  {head + "  models:\n    - model: flux3-klein\n    - model: flux3-klein\n", "used twice"},
		"same port":         {head + "  models:\n    - {model: flux3-klein, port: 9300}\n    - {model: z-image-turbo, port: 9300}\n", "port 9300 is used twice"},
		"q8 on one gpu":     {head + "  models:\n    - {model: qwen-image-edit-2511-q8, gpu_ids: [1]}\n", "needs 2 GPUs"},
		"same gpu twice":    {head + "  models:\n    - {model: qwen-image-edit-2511-q8, gpu_ids: [1, 1]}\n", "GPU 1 twice"},
		"two gpus on metal": {"gpu_backend: metal\n" + head + "  models:\n    - {model: qwen-image-edit-2511-q8, gpu_ids: [1, 2]}\n", "two GPUs need gpu_backend"},
		"bad name":          {head + "  models:\n    - {model: flux3-klein, name: \"a/b\"}\n", "invalid instance name"},
		"instance port":     {head + "  models:\n    - model: flux3-klein\n    - model: z-image-turbo\ninstances:\n  - {name: a, model: /m.gguf, port: 9097, gpu_ids: [0]}\n", "used by image generation"},
		"instance name":     {head + "  models:\n    - model: flux3-klein\ninstances:\n  - {name: flux3-klein, model: /m.gguf, port: 9100, gpu_ids: [0]}\n", "belongs to image generation"},
	} {
		cfg, err := config.DecodeConfig([]byte(base + tc.yaml))
		if err == nil {
			err = cfg.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error about %q", name, err, tc.want)
		}
	}

	cfg, err := config.DecodeConfig([]byte(base + head + "  timeout: 3m\n  models:\n    - {model: flux3-klein, gpu_ids: [4]}\n" +
		"    - {name: edit, model: qwen-image-edit-2511, gpu_ids: [3], timeout: 30m}\n    - {model: z-image-turbo, gpu_ids: [2], port: 9300}\n" +
		"    - {model: qwen-image-edit-2511-q8, gpu_ids: [0, 1]}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range cfg.ImageGeneration.Entries() {
		got = append(got, fmt.Sprintf("%s:%d:%v:%s", e.Name, e.Port, e.GPUIDs, e.Wait))
	}
	want := []string{"flux3-klein:9096:[4]:3m0s", "edit:9097:[3]:30m0s", "z-image-turbo:9300:[2]:3m0s", "qwen-image-edit-2511-q8:9099:[0 1]:3m0s"}
	if !slices.Equal(got, want) {
		t.Errorf("entries:\n got %v\nwant %v", got, want)
	}
	mgr := NewManager(cfg)
	for _, n := range []string{"flux3-klein", "edit", "z-image-turbo", "qwen-image-edit-2511-q8"} {
		if inst := mgr.Get(n); inst == nil || inst.Status().Role != config.RoleImageGen {
			t.Errorf("%s isn't a managed image model", n)
		}
	}
	if mgr.Get(config.ImageGenName) != nil {
		t.Error("the list form has no image-gen instance")
	}
}

func placePreset(t *testing.T, key string) config.ImagePreset {
	t.Helper()
	p := config.ImagePresets[key]
	for _, f := range p.AllFiles() {
		placeFile(t, f, f.Rev, f.Size)
	}
	return p
}

func TestImageGenLaunchPerModel(t *testing.T) {
	hub := t.TempDir()
	t.Setenv("HF_HUB_CACHE", hub)
	cfg := newTestConfig(t)
	cfg.ManagerPort = 8080
	cfg.GPUBackend = "rocm"
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: "/opt/sd-server", Models: []config.ImageModelConf{
		{Model: "qwen-image-edit-2511-q8", GPUIDs: []int{1, 2}},
		{Name: "turbo", Model: "qwen-image-2.1-turbo", GPUIDs: []int{3}, Port: 9200},
	}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	placePreset(t, "qwen-image-edit-2511-q8")
	placePreset(t, "qwen-image-2.1-turbo")
	es := cfg.ImageGeneration.Entries()

	if _, err := BuildLaunch(es[0].InstanceConf(), cfg); !errors.Is(err, config.ErrImageFilesMissing) {
		t.Fatalf("launch before the LoRA folder is ready: %v", err)
	}
	if err := es[0].StageLoRAs(func(string) {}); err != nil {
		t.Fatal(err)
	}
	spec, err := BuildLaunch(es[0].InstanceConf(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	line := strings.Join(spec.Args, " ")
	for _, want := range []string{
		"--listen-port 9096",
		"--llm_vision " + filepath.Join(hub, "models--mradermacher--Qwen2.5-VL-7B-Instruct-GGUF", "snapshots", config.FileQwen25VLVision.Rev, "Qwen2.5-VL-7B-Instruct.mmproj-f16.gguf"),
		"--lora-model-dir " + filepath.Join(filepath.Dir(hub), "ai-hub-loras", "qwen-image-edit-2511-q8"),
		"--model-args qwen_image_zero_cond_t=true",
		"--steps 4 --cfg-scale 1 --sampling-method euler",
		"--flow-shift 3",
		"--backend all=rocm0,te=rocm1",
	} {
		if !strings.Contains(line, want) {
			t.Errorf("edit args lack %q:\n%s", want, line)
		}
	}
	if !slices.Equal(spec.Env, []string{"HIP_VISIBLE_DEVICES=1,2"}) {
		t.Errorf("edit env: %v", spec.Env)
	}

	spec, err = BuildLaunch(es[1].InstanceConf(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	line = strings.Join(spec.Args, " ")
	if !strings.Contains(line, "--listen-port 9200") || !strings.Contains(line, "--sigmas 1,0.978453,0.95418,0.926626,0.89508,0.845148,0.704534,0.414568,0") ||
		strings.Contains(line, "--backend") || strings.Contains(line, "--lora-model-dir") || strings.Contains(line, "--flow-shift") {
		t.Errorf("turbo args: %s", line)
	}

	cfg.GPUBackend = "vulkan"
	spec, _ = BuildLaunch(es[0].InstanceConf(), cfg)
	if line := strings.Join(spec.Args, " "); !strings.Contains(line, "--backend all=vulkan0,te=vulkan1") || !slices.Equal(spec.Env, []string{"GGML_VK_VISIBLE_DEVICES=1,2"}) {
		t.Errorf("vulkan: %s %v", line, spec.Env)
	}
}
