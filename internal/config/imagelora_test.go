package config

import (
	"encoding/hex"
	"errors"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestImageLoRAsAreWellFormed(t *testing.T) {
	hex40, hex64 := func(s string) bool { _, err := hex.DecodeString(s); return err == nil && len(s) == 40 }, func(s string) bool { _, err := hex.DecodeString(s); return err == nil && len(s) == 64 }
	used := map[string]bool{}
	for _, p := range ImagePresets {
		used[p.LoRA] = true
	}
	for key, l := range ImageLoRAs {
		f := l.File
		if ValidateRepo(f.Repo) != nil || !hex40(f.Rev) || !hex64(f.SHA256) || f.Size <= 0 || f.Flag != "" || path.Ext(f.Path) != ".safetensors" {
			t.Errorf("%s: bad file %+v", key, f)
		}
		if l.Label == "" || l.License == "" || l.Weight <= 0 || l.Weight > maxLoRAWeight || len(l.Fits) == 0 {
			t.Errorf("%s: incomplete %+v", key, l)
		}
		for _, p := range l.Fits {
			if _, ok := ImagePresets[p]; !ok {
				t.Errorf("%s fits an unknown preset %q", key, p)
			}
		}
		if l.Fixed != used[key] {
			t.Errorf("%s: fixed is %v, but a preset uses it: %v", key, l.Fixed, used[key])
		}
		if validateInstanceName(key) != nil || strings.ContainsAny(key, " /") {
			t.Errorf("%s can't name a file", key)
		}
	}
	if got := loraNamesFor("z-image-turbo"); !slices.Equal(got, []string{"z-classic-painting", "z-pixel-art", "z-realism"}) {
		t.Errorf("z-image-turbo's LoRAs: %v", got)
	}
	if got := loraNamesFor("qwen-image-edit-2511"); slices.Contains(got, LightningLoRA) || len(got) != 3 {
		t.Errorf("a preset's own LoRA isn't one to pick: %v", got)
	}
}

func TestImageLoRAConfigRules(t *testing.T) {
	base := "server_bin: /bin/true\n"
	head := "image_generation:\n  enabled: true\n  server_bin: /opt/sd-server\n"
	for name, tc := range map[string]struct{ yaml, want string }{
		"unknown":         {head + "  model: z-image-turbo\n  loras: [sdxl-style]\n", `"sdxl-style" isn't a built-in LoRA for z-image-turbo; use z-classic-painting, z-pixel-art, z-realism`},
		"other model's":   {head + "  model: z-image-turbo\n  loras: [klein-anime]\n", `"klein-anime" isn't a built-in LoRA`},
		"preset's own":    {head + "  models:\n    - {model: qwen-image-edit-2511, loras: [qwen-edit-lightning]}\n", `"qwen-edit-lightning" isn't a built-in LoRA`},
		"none for model":  {head + "  model: flux3-klein\n  loras: [z-realism]\n", "flux3-klein has no built-in LoRAs; put your own in lora_dir"},
		"twice":           {head + "  model: z-image-turbo\n  loras: [z-realism, z-realism]\n", "listed twice"},
		"relative folder": {head + "  model: z-image-turbo\n  lora_dir: loras\n", "lora_dir must be an absolute path"},
		"both forms":      {head + "  lora_dir: /srv/loras\n  models:\n    - model: z-image-turbo\n", "not both"},
	} {
		cfg, err := DecodeConfig([]byte(base + tc.yaml))
		if err == nil {
			err = cfg.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want an error about %q", name, err, tc.want)
		}
	}
	cfg, err := DecodeConfig([]byte(base + head + "  models:\n    - {model: z-image-turbo, lora_dir: /srv/loras/z, loras: [z-pixel-art, z-realism]}\n" +
		"    - {model: flux3-klein, lora_dir: /srv/loras/flux3}\n    - model: flux2-klein-4b\n"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	es := cfg.ImageGeneration.Entries()
	if es[0].LoraRoot() != "/srv/loras/z" || !slices.Equal(es[0].BuiltinLoRAs(), []string{"z-pixel-art", "z-realism"}) || es[1].LoraRoot() != "/srv/loras/flux3" || es[2].LoraRoot() != "" {
		t.Errorf("entries: %+v", es)
	}
	if id := es[0].LoraID("z-realism"); id != "ai-hub/z-image-turbo/z-realism.safetensors" {
		t.Errorf("id %q", id)
	}
}

func TestImageLoRAFolder(t *testing.T) {
	e, dir := loraRig(t, "z-image-turbo", "z-pixel-art", "z-realism")
	if e.LoraReady() {
		t.Fatal("ready before anything is in place")
	}
	if err := e.StageLoRAs(func(string) {}); !errors.Is(err, ErrImageFilesMissing) {
		t.Fatalf("staging without the downloads: %v", err)
	}
	pixel, real := ImageLoRAs["z-pixel-art"].File, ImageLoRAs["z-realism"].File
	placeFile(t, pixel, pixel.Rev, pixel.Size)
	// Fetched by the hf CLI: the snapshot file is a symlink into blobs/,
	// which sd-server would refuse to follow out of the LoRA folder.
	blob := filepath.Join(filepath.Dir(real.SnapshotDir("x")), "..", "blobs", real.SHA256)
	placeAt(t, blob, real.Size)
	snap := filepath.Join(real.SnapshotDir(real.Rev), real.Path)
	if err := os.MkdirAll(filepath.Dir(snap), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(blob, snap); err != nil {
		t.Fatal(err)
	}
	var logs []string
	if err := e.StageLoRAs(func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if !e.LoraReady() || len(logs) != 0 {
		t.Fatalf("ready %v, logs %v", e.LoraReady(), logs)
	}
	for k, src := range map[string]string{"z-pixel-art": filepath.Join(pixel.SnapshotDir(pixel.Rev), pixel.Path), "z-realism": blob} {
		dst := e.LoraPath(e.LoraID(k))
		a, err1 := os.Lstat(dst)
		b, err2 := os.Stat(src)
		if err1 != nil || err2 != nil || !a.Mode().IsRegular() || !os.SameFile(a, b) {
			t.Errorf("%s isn't a hard link to the hub cache's file: %v %v", k, err1, err2)
		}
	}

	// The user's own files, as sd-server would list them.
	writeFile(t, filepath.Join(dir, "mine.safetensors"), "x")
	writeFile(t, filepath.Join(dir, "styles", "Ink.SAFETENSORS"), "x")
	writeFile(t, filepath.Join(dir, "a", "b", "c", "too-deep.safetensors"), "x")
	writeFile(t, filepath.Join(dir, ".hidden.safetensors"), "x")
	writeFile(t, filepath.Join(dir, "notes.txt"), "x")
	writeFile(t, filepath.Join(dir, "q.gguf"), "x")
	writeFile(t, filepath.Join(dir, LoraSubdir, "other-model", "theirs.safetensors"), "x")
	outside := filepath.Join(t.TempDir(), "outside.safetensors")
	writeFile(t, outside, "x")
	os.Symlink(outside, filepath.Join(dir, "escape.safetensors"))
	os.Symlink(filepath.Join(dir, "mine.safetensors"), filepath.Join(dir, "alias.safetensors"))
	var got []string
	for _, c := range e.LoraChoices() {
		got = append(got, c.ID+"="+c.Name)
	}
	want := []string{
		"ai-hub/z-image-turbo/z-pixel-art.safetensors=Pixel art", "ai-hub/z-image-turbo/z-realism.safetensors=Realism",
		"alias.safetensors=alias", "mine.safetensors=mine", "q.gguf=q", "styles/Ink.SAFETENSORS=styles/Ink",
	}
	if !slices.Equal(got, want) {
		t.Errorf("choices:\n got %v\nwant %v", got, want)
	}

	// A LoRA dropped from config leaves the folder; a copy stands in where a
	// hard link can't be made (another disk).
	e.LoRAs = []string{"z-realism"}
	old := linkFile
	linkFile = func(string, string) error { return errors.New("cross-device link") }
	t.Cleanup(func() { linkFile = old })
	os.Remove(e.LoraPath(e.LoraID("z-realism")))
	logs = nil
	if err := e.StageLoRAs(func(s string) { logs = append(logs, s) }); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.LoraPath("ai-hub/z-image-turbo/z-pixel-art.safetensors")); !os.IsNotExist(err) {
		t.Error("a LoRA no longer in config stayed in the folder")
	}
	a, _ := os.Lstat(e.LoraPath(e.LoraID("z-realism")))
	b, _ := os.Stat(blob)
	if a == nil || !a.Mode().IsRegular() || a.Size() != real.Size || os.SameFile(a, b) || len(logs) != 1 || !strings.Contains(logs[0], "copying") {
		t.Errorf("copy: %v %v", a, logs)
	}
	if _, err := os.Stat(filepath.Join(dir, LoraSubdir, "other-model", "theirs.safetensors")); err != nil {
		t.Error("another model's LoRAs must be left alone")
	}
}

func placeAt(t *testing.T, p string, size int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	fh.Truncate(size)
	fh.Close()
}
