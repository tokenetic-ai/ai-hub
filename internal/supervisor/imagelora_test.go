package supervisor

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// loraRig is an image model with built-in LoRAs in a temporary hub cache and
// a LoRA folder of its own.
func loraRig(t *testing.T, model string, builtins ...string) (config.ImageEntry, string) {
	t.Helper()
	hub := filepath.Join(t.TempDir(), "hub")
	t.Setenv("HF_HUB_CACHE", hub)
	dir := filepath.Join(t.TempDir(), "loras")
	c := config.ImageGenConf{Enabled: true, ServerBin: "/bin/true", Models: []config.ImageModelConf{{Model: model, LoraDir: dir, LoRAs: builtins}}}
	if err := c.Check(); err != nil {
		t.Fatal(err)
	}
	return c.Entries()[0], dir
}

func TestImageLoRALaunch(t *testing.T) {
	e, dir := loraRig(t, "z-image-turbo", "z-pixel-art")
	cfg := newTestConfig(t)
	cfg.GPUBackend = "rocm"
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: "/opt/sd-server", Models: []config.ImageModelConf{{Model: "z-image-turbo", LoraDir: dir, LoRAs: []string{"z-pixel-art"}}}}
	placePreset(t, "z-image-turbo")
	if _, err := BuildLaunch(e.InstanceConf(), cfg); !errors.Is(err, config.ErrImageFilesMissing) {
		t.Fatalf("launch without the LoRA: %v", err)
	}
	f := config.ImageLoRAs["z-pixel-art"].File
	placeFile(t, f, f.Rev, f.Size)
	if _, err := BuildLaunch(e.InstanceConf(), cfg); !errors.Is(err, config.ErrImageFilesMissing) {
		t.Fatalf("launch before the folder is staged: %v", err)
	}
	if err := e.StageLoRAs(func(string) {}); err != nil {
		t.Fatal(err)
	}
	spec, err := BuildLaunch(e.InstanceConf(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if line := strings.Join(spec.Args, " "); !strings.Contains(line, "--lora-model-dir "+dir) {
		t.Errorf("args: %s", line)
	}
}
