package config

import (
	"errors"
	"fmt"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const ImageGenName = "image-gen" // the instance of the single-model form

const RoleImageGen = "image_gen"

const defaultImageGenPort = 9096

const defaultImageModel = "flux2-klein-4b"

const defaultImageWait = 10 * time.Minute

// ImageFile is one file a preset loads, pinned to a commit so the size and
// hash checked after download can't drift.
type ImageFile struct {
	Flag   string // the sd-server option that loads it; unused for a LoRA (imagelora.go)
	Repo   string
	Rev    string
	Path   string // inside the repo
	Size   int64
	SHA256 string
}

// EditMode is what a model does with images attached to the message.
type EditMode string

const (
	EditNone EditMode = "none" // makes images from a description only
	EditYes  EditMode = "yes"  // makes images, or edits the attached ones
	EditOnly EditMode = "only" // edits: needs an attached image
)

type ImagePreset struct {
	Label   string
	Ref     string // shown as the instance's model
	License string
	Files   []ImageFile
	LoRA    string   // a built-in LoRA applied to every image (imageLoRAs)
	Args    []string // load options the model needs
	Steps   int
	CFG     float64
	Sampler string
	// FlowShift and Sigmas override sd-server's schedule when set.
	FlowShift float64
	Sigmas    []float64
	Align     int // width and height must be multiples of it
	Edit      EditMode
	MaxRefs   int
	GPUs      int // 2: the text encoder runs on the second GPU
	Wait      time.Duration
	// VRAMMB is the README table's figure per GPU (in gpu_ids order), the
	// fit check's estimate until a run has been measured.
	VRAMMB []int
}

// Files several presets share are downloaded once.
var (
	fileFlux2VAE = ImageFile{Flag: "--vae", Repo: "Comfy-Org/Flux-2-Klein-4B", Rev: "5b3abca5c0dc1ecd4eaf3340868d09063fc1c965",
		Path: "split_files/vae/flux2-vae.safetensors", Size: 336211292, SHA256: "868fe7b343cc8f3a19dbcfcafbc3d5f888802be3f89bd81b65b3621a066ce8f3"}
	// The same Qwen3-4B text encoder serves FLUX.2 klein 4B and Z-Image (their
	// published safetensors are byte-identical).
	fileQwen3_4B = ImageFile{Flag: "--llm", Repo: "unsloth/Qwen3-4B-GGUF", Rev: "22c9fc8a8c7700b76a1789366280a6a5a1ad1120",
		Path: "Qwen3-4B-Q8_0.gguf", Size: 4280405792, SHA256: "eed555233267a33c7e8ee31682762cc7751b3f6d224039086e0e846f05fffa5d"}
	fileQwenImageVAE = ImageFile{Flag: "--vae", Repo: "Comfy-Org/Qwen-Image", Rev: "1f12b17be14c89b026c51a91d67c32f84bb047bc",
		Path: "split_files/vae/qwen_image_vae.safetensors", Size: 253806246, SHA256: "a70580f0213e67967ee9c95f05bb400e8fb08307e017a924bf3441223e023d1f"}
	fileQwen25VL = ImageFile{Flag: "--llm", Repo: "mradermacher/Qwen2.5-VL-7B-Instruct-GGUF", Rev: "cfa2baa09946b211c107e6e104948987a64dd2c1",
		Path: "Qwen2.5-VL-7B-Instruct.Q8_0.gguf", Size: 8098524160, SHA256: "577bfb3e41f93f00414e594c56a38bbe91207b3b636ab7faf343e34a20aa73ca"}
	FileQwen25VLVision = ImageFile{Flag: "--llm_vision", Repo: "mradermacher/Qwen2.5-VL-7B-Instruct-GGUF", Rev: "cfa2baa09946b211c107e6e104948987a64dd2c1",
		Path: "Qwen2.5-VL-7B-Instruct.mmproj-f16.gguf", Size: 1354162912, SHA256: "2f9b49529bf463c165223e21f10320655a74da61bb64bf7b9fa8b3892cc46926"}
)

// qwenImageEdit is Qwen-Image-Edit-2511 with the 4-step Lightning LoRA: the
// diffusion model at Q4_K_M fits one 32 GB card with its text encoder; Q8_0
// needs the text encoder on a second card.
func qwenImageEdit(quant string, f ImageFile, gpus int, vram []int) ImagePreset {
	return ImagePreset{
		Label: "Qwen-Image-Edit 2511 (Lightning)", Ref: "unsloth/Qwen-Image-Edit-2511-GGUF:" + quant, License: "Apache-2.0",
		Files: []ImageFile{f, fileQwenImageVAE, fileQwen25VL, FileQwen25VLVision}, LoRA: LightningLoRA,
		// Without zero_cond_t, 2511's edits degrade badly (sd.cpp docs).
		Args:  []string{"--model-args", "qwen_image_zero_cond_t=true"},
		Steps: 4, CFG: 1, Sampler: "euler", FlowShift: 3, Align: 16, Edit: EditOnly, MaxRefs: 3, GPUs: gpus, Wait: 20 * time.Minute,
		VRAMMB: vram,
	}
}

// ImagePresets are the image models AI Hub can run. Each file is
// Q8_0 or F16 where it matters: some older GPUs have no BF16 or FP8 math.
var ImagePresets = map[string]ImagePreset{
	"flux2-klein-4b": {
		Label: "FLUX.2 klein 4B", Ref: "leejet/FLUX.2-klein-4B-GGUF:Q8_0", License: "Apache-2.0",
		Files: []ImageFile{
			{Flag: "--diffusion-model", Repo: "leejet/FLUX.2-klein-4B-GGUF", Rev: "3b1f5a9dc3abb32238b053aeb3d823c30afdacbd",
				Path: "flux-2-klein-4b-Q8_0.gguf", Size: 4300629440, SHA256: "0bba6951258ec8f92d51114a8fa13e66828297bfff58a738f52729b3ef66fa28"},
			fileFlux2VAE, fileQwen3_4B,
		},
		Steps: 4, CFG: 1, Sampler: "euler", Align: 16, Edit: EditYes, MaxRefs: 4, VRAMMB: []int{10240},
	},
	"flux3-klein": {
		Label: "FLUX.3 Klein", Ref: "leejet/flux-3-image-klein-GGUF:Q8_0", License: "FLUX Kommunity: commercial output only under US$5M revenue",
		Files: []ImageFile{
			{Flag: "--diffusion-model", Repo: "leejet/flux-3-image-klein-GGUF", Rev: "1c2ad2f9b9247ccca6506a23bdb033fdb0873321",
				Path: "flux3-image-klein-Q8_0.gguf", Size: 6151716032, SHA256: "8b71ffd749bcacbd50cc0acca4f2d31a044c94412743e1e780db99bf13f89752"},
			fileFlux2VAE,
			{Flag: "--llm", Repo: "Qwen/Qwen3-VL-4B-Instruct-GGUF", Rev: "1cd86afb9a95c410a6038ab3b40d8b578c892266",
				Path: "Qwen3VL-4B-Instruct-Q8_0.gguf", Size: 4280406144, SHA256: "054721f478bc5fa6beffb7f38eae575d45298f88cbb8d2f83ef675a727863eb1"},
		},
		Steps: 16, CFG: 1, Sampler: "euler", Align: 16, Edit: EditYes, MaxRefs: 10, VRAMMB: []int{12288},
	},
	"z-image-turbo": {
		Label: "Z-Image Turbo", Ref: "leejet/Z-Image-Turbo-GGUF:Q8_0", License: "Apache-2.0",
		Files: []ImageFile{
			{Flag: "--diffusion-model", Repo: "leejet/Z-Image-Turbo-GGUF", Rev: "c61c0e422dc8b541b7548cf33a4ef8302b0f8085",
				Path: "z_image_turbo-Q8_0.gguf", Size: 6577440704, SHA256: "df1c5baa86d1398c979495a6072dbcee79444fdb884a2445582ba0769c44e9a1"},
			{Flag: "--vae", Repo: "Comfy-Org/Z-Image-Turbo", Rev: "6fc90a3b1b653e935a0d175e260736de25b84df5",
				Path: "split_files/vae/ae.safetensors", Size: 335304388, SHA256: "afc8e28272cd15db3919bacdb6918ce9c1ed22e96cb12c4d5ed0fba823529e38"},
			fileQwen3_4B,
		},
		Steps: 8, CFG: 1, Sampler: "euler", Align: 16, Edit: EditNone, VRAMMB: []int{12288},
	},
	"qwen-image-2.1-turbo": {
		Label: "Qwen-Image 2.1 Turbo", Ref: "unsloth/Qwen-Image-2.1-Turbo-GGUF:Q8_0", License: "Qwen Research License: non-commercial",
		Files: []ImageFile{
			{Flag: "--diffusion-model", Repo: "unsloth/Qwen-Image-2.1-Turbo-GGUF", Rev: "5d1f9f759ea877ae556cda88dbec958b62ad3809",
				Path: "qwen-image-2.1-turbo-Q8_0.gguf", Size: 7640860480, SHA256: "399d2ddc3636f36456e2f5bfa57187da4e38721bc046430317f42a9eab5b1712"},
			{Flag: "--vae", Repo: "Comfy-Org/Qwen-Image-2.1", Rev: "aacf31a6d48e707f352ecba714cee0680da3479b",
				Path: "vae/qwen_image_2.1_vae_bf16.safetensors", Size: 675509688, SHA256: "bb21f7473051e1ac368515dd3f2e15cd44d7a11748ee8823e1ddca3e4876b7c9"},
			{Flag: "--llm", Repo: "Qwen/Qwen3-VL-8B-Instruct-GGUF", Rev: "f982a07559d4a2f6c8744d840bf6fccab30eea96",
				Path: "Qwen3VL-8B-Instruct-Q8_0.gguf", Size: 8709519456, SHA256: "0d264b3941185d00a74f75c4245521dae088ff1efc90ab8d1754e83f5844adb0"},
			// The vision weights let it edit attached images.
			{Flag: "--llm_vision", Repo: "Qwen/Qwen3-VL-8B-Instruct-GGUF", Rev: "f982a07559d4a2f6c8744d840bf6fccab30eea96",
				Path: "mmproj-Qwen3VL-8B-Instruct-F16.gguf", Size: 1159029824, SHA256: "ca524100ebf825c9a870db1c580d03879e0da0ab2541697e2458e64891cf9d38"},
		},
		// Turbo is distilled to this fixed 8-step schedule (its model card).
		Steps: 8, CFG: 1, Sampler: "euler", Sigmas: []float64{1.0, 0.978453, 0.95418, 0.926626, 0.89508, 0.845148, 0.704534, 0.414568, 0.0},
		Align: 32, Edit: EditYes, MaxRefs: 4, VRAMMB: []int{20480},
	},
	"qwen-image-edit-2511": qwenImageEdit("Q4_K_M", ImageFile{Flag: "--diffusion-model", Repo: "unsloth/Qwen-Image-Edit-2511-GGUF", Rev: "52838251db242ddd8e8d0118de36c71006d7c397",
		Path: "qwen-image-edit-2511-Q4_K_M.gguf", Size: 12842830432, SHA256: "07951f61941a81e236cbd4a9b6f250d49626b3ba518f260135bf2e01a87cf1c8"}, 1, []int{24576}),
	"qwen-image-edit-2511-q8": qwenImageEdit("Q8_0", ImageFile{Flag: "--diffusion-model", Repo: "unsloth/Qwen-Image-Edit-2511-GGUF", Rev: "52838251db242ddd8e8d0118de36c71006d7c397",
		Path: "qwen-image-edit-2511-Q8_0.gguf", Size: 22354590304, SHA256: "0bf71797bf27dac40e3d8c1dc344309cb53f2a08beed6a96120dd77164b3806f"}, 2, []int{26624, 9216}),
}

func imagePresetNames() []string {
	names := make([]string, 0, len(ImagePresets))
	for n := range ImagePresets {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func PresetByKey(m string) (string, ImagePreset, bool) {
	k := strings.ToLower(strings.TrimSpace(m))
	if k == "" {
		k = defaultImageModel
	}
	p, ok := ImagePresets[k]
	return k, p, ok
}

// Files are the preset's files and its own LoRA's.
func (p ImagePreset) AllFiles() []ImageFile {
	out := append([]ImageFile(nil), p.Files...)
	if p.LoRA != "" {
		out = append(out, ImageLoRAs[p.LoRA].File)
	}
	return out
}

// ImageGenConf runs sd-server for one or more image models. Either
// model/port/gpu_ids/extra_args name one model, run as the instance
// image-gen, or Models lists several.
type ImageGenConf struct {
	Enabled   bool     `yaml:"enabled" json:"enabled"`
	ServerBin string   `yaml:"server_bin,omitempty" json:"server_bin,omitempty"`
	Model     string   `yaml:"model,omitempty" json:"model,omitempty"`
	Port      int      `yaml:"port,omitempty" json:"port,omitempty"`
	GPUIDs    []int    `yaml:"gpu_ids,omitempty" json:"gpu_ids,omitempty"`
	ExtraArgs []string `yaml:"extra_args,omitempty" json:"extra_args,omitempty"`
	Timeout   Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	LoraDir   string   `yaml:"lora_dir,omitempty" json:"lora_dir,omitempty"`
	LoRAs     []string `yaml:"loras,omitempty" json:"loras,omitempty"`
	// Load is the single model's load mode: always (default) or on_demand.
	Load   string           `yaml:"load,omitempty" json:"load,omitempty"`
	Models []ImageModelConf `yaml:"models,omitempty" json:"models,omitempty"`
}

// ImageModelConf is one image model of image_generation.models.
type ImageModelConf struct {
	Name      string   `yaml:"name,omitempty" json:"name,omitempty"` // default: the model's name
	Model     string   `yaml:"model" json:"model"`
	Port      int      `yaml:"port,omitempty" json:"port,omitempty"` // default: 9096 + its position
	GPUIDs    []int    `yaml:"gpu_ids,omitempty" json:"gpu_ids,omitempty"`
	ExtraArgs []string `yaml:"extra_args,omitempty" json:"extra_args,omitempty"`
	Timeout   Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	// LoraDir is a folder of the user's own LoRA files for this model; LoRAs
	// picks built-in ones (imageLoRAs) to download and offer.
	LoraDir string   `yaml:"lora_dir,omitempty" json:"lora_dir,omitempty"`
	LoRAs   []string `yaml:"loras,omitempty" json:"loras,omitempty"`
	// Load is always (the default: started at boot) or on_demand: loaded on
	// its GPU when a picture is asked for and unloaded when idle or to make
	// room for another on-request image model (with on_demand.enabled).
	Load string `yaml:"load,omitempty" json:"load,omitempty"`
}

// ImageEntry is one image model as it runs: an instance with its preset.
type ImageEntry struct {
	Name    string
	Key     string
	Preset  ImagePreset
	Port    int
	GPUIDs  []int
	Extra   []string
	Wait    time.Duration
	LoraDir string
	LoRAs   []string
	Load    string
}

// rawModels is the section as a list, the single-model form included.
func (c ImageGenConf) rawModels() []ImageModelConf {
	if len(c.Models) > 0 {
		return c.Models
	}
	return []ImageModelConf{{Name: ImageGenName, Model: c.Model, Port: c.Port, GPUIDs: c.GPUIDs, ExtraArgs: c.ExtraArgs, LoraDir: c.LoraDir, LoRAs: c.LoRAs, Load: c.Load}}
}

// Entries resolves every image model with its defaults filled in.
func (c ImageGenConf) Entries() []ImageEntry {
	raw := c.rawModels()
	out := make([]ImageEntry, len(raw))
	for i, m := range raw {
		key, p, _ := PresetByKey(m.Model)
		e := ImageEntry{Name: m.Name, Key: key, Preset: p, Port: m.Port,
			GPUIDs: append([]int(nil), m.GPUIDs...), Extra: append([]string{}, m.ExtraArgs...), Wait: m.Timeout.Duration,
			LoraDir: m.LoraDir, LoRAs: append([]string(nil), m.LoRAs...), Load: m.Load}
		if e.Name == "" {
			e.Name = key
		}
		if e.Port == 0 {
			e.Port = defaultImageGenPort + i
		}
		if len(e.GPUIDs) == 0 {
			e.GPUIDs = []int{0}
		}
		for _, w := range []time.Duration{c.Timeout.Duration, p.Wait, defaultImageWait} {
			if e.Wait <= 0 {
				e.Wait = w
			}
		}
		out[i] = e
	}
	return out
}

func (c ImageGenConf) EntryFor(name string) (ImageEntry, bool) {
	for _, e := range c.Entries() {
		if e.Name == name {
			return e, true
		}
	}
	return ImageEntry{}, false
}

func (e ImageEntry) InstanceConf() InstanceConf {
	extra := append([]string{}, e.Extra...)
	return InstanceConf{Name: e.Name, Model: e.Preset.Ref, Port: e.Port, GPUIDs: append([]int(nil), e.GPUIDs...), ExtraArgs: &extra, Load: e.Load, Role: RoleImageGen}
}

// OnDemand reports whether the image model loads on request.
func (e ImageEntry) OnDemand() bool { return e.Load == LoadOnDemand }

func (c ImageGenConf) Check() error {
	var errs []error
	add := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if c.Enabled && strings.TrimSpace(c.ServerBin) == "" {
		add("image_generation.server_bin is required: the path to stable-diffusion.cpp's sd-server")
	}
	if c.Timeout.Duration < 0 {
		add("image_generation.timeout must be >= 0")
	}
	if len(c.Models) > 0 && (c.Model != "" || c.Port != 0 || len(c.GPUIDs) > 0 || len(c.ExtraArgs) > 0 || c.LoraDir != "" || len(c.LoRAs) > 0 || c.Load != "") {
		add("image_generation: list the models under models, or set model, port, gpu_ids, extra_args, lora_dir, loras and load at the top for a single one, not both")
	}
	names, ports := map[string]bool{}, map[int]bool{}
	raw := c.rawModels()
	for i, e := range c.Entries() {
		at := "image_generation"
		if len(c.Models) > 0 {
			at = fmt.Sprintf("image_generation.models[%d] (%s)", i, e.Name)
		}
		if _, _, ok := PresetByKey(raw[i].Model); !ok {
			add("%s: model %q is unknown; use %s", at, raw[i].Model, strings.Join(imagePresetNames(), ", "))
			continue
		}
		if err := validateInstanceName(e.Name); err != nil {
			add("%s: %v", at, err)
		}
		if raw[i].Port != 0 && !validPort(raw[i].Port) {
			add("%s: port must be 1-65535", at)
		}
		if names[e.Name] {
			add("%s: the name %q is used twice; give one a name", at, e.Name)
		}
		if ports[e.Port] {
			add("%s: port %d is used twice", at, e.Port)
		}
		names[e.Name], ports[e.Port] = true, true
		switch need := max(e.Preset.GPUs, 1); {
		case len(e.GPUIDs) > 2:
			add("%s: gpu_ids lists at most two GPUs (the second runs the text encoder)", at)
		case len(e.GPUIDs) < need:
			add("%s: %s needs %d GPUs (the second runs the text encoder); list them in gpu_ids", at, e.Key, need)
		case len(e.GPUIDs) == 2 && e.GPUIDs[0] == e.GPUIDs[1]:
			add("%s: gpu_ids lists GPU %d twice", at, e.GPUIDs[0])
		}
		for _, id := range e.GPUIDs {
			if id < 0 {
				add("%s: gpu id %d must be >= 0", at, id)
			}
		}
		if raw[i].Timeout.Duration < 0 {
			add("%s: timeout must be >= 0", at)
		}
		switch e.Load {
		case "", LoadAlways, LoadOnDemand:
		default:
			add("%s: load %q must be always or on_demand", at, e.Load)
		}
		if d := e.LoraDir; d != "" && (!filepath.IsAbs(d) || strings.ContainsRune(d, 0)) {
			add("%s: lora_dir must be an absolute path to a folder of LoRA files", at)
		}
		picked := map[string]bool{}
		for _, k := range e.LoRAs {
			l, ok := ImageLoRAs[k]
			switch {
			case !ok || l.Fixed || !l.fits(e.Key):
				if names := loraNamesFor(e.Key); len(names) > 0 {
					add("%s: %q isn't a built-in LoRA for %s; use %s", at, k, e.Key, strings.Join(names, ", "))
				} else {
					add("%s: %s has no built-in LoRAs; put your own in lora_dir", at, e.Key)
				}
			case picked[k]:
				add("%s: the LoRA %s is listed twice", at, k)
			}
			picked[k] = true
		}
	}
	return errors.Join(errs...)
}

// clash reports an instance that would collide with an image model.
func (c ImageGenConf) clash(ic InstanceConf) error {
	if !c.Enabled {
		return nil
	}
	for _, e := range c.Entries() {
		if ic.Name == e.Name {
			return fmt.Errorf("the name %q belongs to image generation (Settings, Add-ons, Image generation); pick another name", e.Name)
		}
		if ic.Port == e.Port {
			return fmt.Errorf("port %d is used by image generation (Settings, Add-ons, Image generation); pick another port", ic.Port)
		}
	}
	return nil
}

func (f ImageFile) SnapshotDir(rev string) string {
	return filepath.Join(HuggingfaceHubDir(), "models--"+strings.ReplaceAll(f.Repo, "/", "--"), "snapshots", rev)
}

// LocalPath finds the file in the HF hub cache: at its pinned commit, where
// image models download it, or under main when the Models page fetched the
// same file, as long as the size matches.
func (f ImageFile) LocalPath() (string, bool) {
	for _, rev := range []string{f.Rev, "main"} {
		p := filepath.Join(f.SnapshotDir(rev), filepath.FromSlash(f.Path))
		if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() && fi.Size() == f.Size {
			return p, true
		}
	}
	return "", false
}

var ErrImageFilesMissing = errors.New("its model files aren't downloaded yet; AI Hub fetches them when it starts or when you start the image model")
