package supervisor

import (
	"fmt"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"strconv"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

const DefaultImageSide = 1024

// sdDevice is sd.cpp's name for the n-th GPU the backend sees.
func sdDevice(backend string, n int) string {
	prefix := map[string]string{"rocm": "rocm", "rocm_rocr": "rocm", "cuda": "cuda", "vulkan": "vulkan"}[backend]
	if prefix == "" {
		prefix = "vulkan"
	}
	return prefix + strconv.Itoa(n)
}

func formatFloats(fs []float64) string {
	parts := make([]string, len(fs))
	for i, f := range fs {
		parts[i] = strconv.FormatFloat(f, 'f', -1, 64)
	}
	return strings.Join(parts, ",")
}

// buildImageGenLaunch is sd-server's command line. It always listens on
// loopback: sd-server has no auth and answers any Origin with credentials, so
// browsers and other machines reach it only through the manager.
func buildImageGenLaunch(conf config.InstanceConf, cfg *config.Config) (launchSpec, error) {
	cfg.Mu.RLock()
	c := cfg.ImageGeneration
	backend, gpuEnv := cfg.GPUBackend, cfg.GPUEnvVar()
	cfg.Mu.RUnlock()
	e, ok := c.EntryFor(conf.Name)
	if !ok || e.Preset.Label == "" {
		return launchSpec{}, fmt.Errorf("%s isn't an image model in image_generation", conf.Name)
	}
	p := e.Preset
	spec := launchSpec{bin: c.ServerBin, host: "127.0.0.1"}
	args := []string{"--listen-ip", spec.host, "--listen-port", strconv.Itoa(conf.Port)}
	for _, f := range p.Files {
		local, ok := f.LocalPath()
		if !ok {
			return launchSpec{}, config.ErrImageFilesMissing
		}
		args = append(args, f.Flag, local)
	}
	if root := e.LoraRoot(); root != "" {
		if !e.LoraReady() {
			return launchSpec{}, config.ErrImageFilesMissing
		}
		args = append(args, "--lora-model-dir", root)
	}
	args = append(args, p.Args...)
	// Defaults for /v1/images/generations callers; the chat sends its own.
	args = append(args,
		"--steps", strconv.Itoa(p.Steps),
		"--cfg-scale", strconv.FormatFloat(p.CFG, 'f', -1, 64),
		"--sampling-method", p.Sampler,
		"-W", strconv.Itoa(DefaultImageSide), "-H", strconv.Itoa(DefaultImageSide),
		"--seed", "-1",
	)
	if p.FlowShift > 0 {
		args = append(args, "--flow-shift", strconv.FormatFloat(p.FlowShift, 'f', -1, 64))
	}
	if len(p.Sigmas) > 0 {
		args = append(args, "--sigmas", formatFloats(p.Sigmas))
	}
	// Load every weight at once when the model loads: at start in builds
	// before 2026-11-24, for the warm-up picture in later ones (imageReady).
	args = append(args, "--eager-load")
	if len(conf.GPUIDs) == 2 {
		// The visibility variable renumbers the two GPUs 0 and 1.
		args = append(args, "--backend", fmt.Sprintf("all=%s,te=%s", sdDevice(backend, 0), sdDevice(backend, 1)))
	}
	if gpuEnv != "" && len(conf.GPUIDs) > 0 {
		spec.Env = append(spec.Env, gpuEnv+"="+strings.Join(intsToStrings(conf.GPUIDs), ","))
		if gpuEnv == "CUDA_VISIBLE_DEVICES" {
			spec.Env = append(spec.Env, "CUDA_DEVICE_ORDER=PCI_BUS_ID")
		}
	}
	if conf.ExtraArgs != nil {
		args = append(args, *conf.ExtraArgs...)
	}
	spec.Args = args
	return spec, nil
}
