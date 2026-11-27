package config

import (
	"encoding/hex"
	"testing"
)

func TestImagePresetsAreWellFormed(t *testing.T) {
	hex40, hex64 := func(s string) bool { _, err := hex.DecodeString(s); return err == nil && len(s) == 40 }, func(s string) bool { _, err := hex.DecodeString(s); return err == nil && len(s) == 64 }
	for key, p := range ImagePresets {
		if p.Label == "" || p.Ref == "" || p.License == "" || p.Steps <= 0 || p.Sampler == "" || (p.Align != 16 && p.Align != 32) || p.GPUs > 2 {
			t.Errorf("%s: incomplete preset %+v", key, p)
		}
		if p.Edit != EditNone && p.Edit != EditYes && p.Edit != EditOnly {
			t.Errorf("%s: edit mode %q", key, p.Edit)
		}
		if len(p.Sigmas) > 0 && len(p.Sigmas)-1 != p.Steps {
			t.Errorf("%s: %d sigmas for %d steps", key, len(p.Sigmas), p.Steps)
		}
		if validateInstanceName(key) != nil {
			t.Errorf("%s can't be an instance name", key)
		}
		flags := map[string]int{}
		for _, f := range p.AllFiles() {
			if ValidateRepo(f.Repo) != nil || !hex40(f.Rev) || !hex64(f.SHA256) || f.Size <= 0 || f.Path == "" {
				t.Errorf("%s: bad file %+v", key, f)
			}
			flags[f.Flag]++
		}
		if flags["--diffusion-model"] != 1 || flags["--vae"] != 1 || flags["--llm"] != 1 {
			t.Errorf("%s: needs one diffusion model, VAE and text encoder: %v", key, flags)
		}
		if l, ok := ImageLoRAs[p.LoRA]; p.LoRA != "" && (!ok || !l.Fixed || !l.fits(key)) {
			t.Errorf("%s: its LoRA %q isn't a fixed built-in LoRA for it", key, p.LoRA)
		}
	}
}
