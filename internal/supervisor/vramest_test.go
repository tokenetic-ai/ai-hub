package supervisor

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

func writeSized(t *testing.T, path string, mb int64) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(mb << 20); err != nil {
		t.Fatal(err)
	}
	f.Close()
}

// estRig is a config whose server_bin is the fake llama-server behind a
// wrapper script, so a llama-fit-params can sit next to it.
type estRig struct {
	cfg *config.Config
	v   *vramState
	dir string
}

func newEstRig(t *testing.T) *estRig {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "llama-server")
	if err := fakes.WriteExec(bin, "#!/bin/sh\nexec '"+fakes.FakeServerBin(t)+"' \"$@\"\n"); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HF_HUB_CACHE", filepath.Join(dir, "hub"))
	t.Setenv("LLAMA_CACHE", filepath.Join(dir, "llama-cache"))
	cfg := &config.Config{ServerBin: bin, GPUBackend: "rocm", Host: "0.0.0.0", NGL: 99, ContextLength: 8192, CacheTypeK: "q8_0", CacheTypeV: "q8_0", VRAMMarginMB: 1024}
	return &estRig{cfg: cfg, v: newVRAMState(cfg, NewManager(cfg)), dir: dir}
}

func (r *estRig) model(t *testing.T, mb int64) string {
	t.Helper()
	p := filepath.Join(r.dir, "models", "qwen-Q4_K_M.gguf")
	writeSized(t, p, mb)
	return p
}

func confWith(model string, gpus []int, extra ...string) config.InstanceConf {
	return config.InstanceConf{Name: "qwen", Model: model, Port: 9100, GPUIDs: gpus, ExtraArgs: &extra}
}

func TestIdentifyHashesWhatMemoryDependsOn(t *testing.T) {
	r := newEstRig(t)
	model := r.model(t, 1)
	base := Identify(confWith(model, []int{2}), r.cfg)
	if !base.Ok || len(base.Hash) != 32 {
		t.Fatalf("identify: %+v", base)
	}
	same := confWith(model, []int{2})
	same.Port, same.Name = 9200, "other"
	if Identify(same, r.cfg).Hash != base.Hash {
		t.Error("port and name (--alias) don't change memory")
	}
	r.cfg.Host = "127.0.0.1"
	if Identify(confWith(model, []int{2}), r.cfg).Hash != base.Hash {
		t.Error("--host doesn't change memory")
	}
	ctx := 32768
	c := confWith(model, []int{2})
	c.ContextLength = &ctx
	for what, ic := range map[string]config.InstanceConf{"context": c, "GPUs": confWith(model, []int{3}), "args": confWith(model, []int{2}, "-np", "4")} {
		if Identify(ic, r.cfg).Hash == base.Hash {
			t.Errorf("a different %s must hash differently", what)
		}
	}
	later := time.Now().Add(time.Hour)
	_ = os.Chtimes(model, later, later)
	if Identify(confWith(model, []int{2}), r.cfg).Hash == base.Hash {
		t.Error("a replaced model file must hash differently")
	}
	if id := Identify(confWith(filepath.Join(r.dir, "missing.gguf"), []int{0}), r.cfg); id.Ok || !strings.Contains(id.note, "not found") {
		t.Errorf("missing file: %+v", id)
	}
	if id := Identify(confWith("unsloth/Qwen3-8B-GGUF:Q4_K_M", []int{0}), r.cfg); id.Ok || id.note != "unknown until the model is downloaded" {
		t.Errorf("-hf not downloaded: %+v", id)
	}
}

func TestResolveHFModelAndProjector(t *testing.T) {
	r := newEstRig(t)
	snap := filepath.Join(r.dir, "hub", "models--unsloth--Qwen3.5-4B-GGUF", "snapshots", "main")
	writeSized(t, filepath.Join(snap, "Qwen3.5-4B-Q4_K_M.gguf"), 2)
	writeSized(t, filepath.Join(snap, "Qwen3.5-4B-Q8_0.gguf"), 4)
	writeSized(t, filepath.Join(snap, "mmproj-BF16.gguf"), 1)
	writeSized(t, filepath.Join(snap, "mmproj-F16.gguf"), 1)
	writeSized(t, filepath.Join(snap, "UD-Q4_K_XL", "Qwen3.5-4B-UD-Q4_K_XL-00001-of-00002.gguf"), 1)
	writeSized(t, filepath.Join(snap, "UD-Q4_K_XL", "Qwen3.5-4B-UD-Q4_K_XL-00002-of-00002.gguf"), 1)
	for ref, want := range map[string]string{
		"unsloth/Qwen3.5-4B-GGUF:Q8_0":       "Qwen3.5-4B-Q8_0.gguf",
		"unsloth/Qwen3.5-4B-GGUF:q8_0":       "Qwen3.5-4B-Q8_0.gguf",
		"unsloth/Qwen3.5-4B-GGUF":            "Qwen3.5-4B-Q4_K_M.gguf",
		"unsloth/Qwen3.5-4B-GGUF:UD-Q4_K_XL": "Qwen3.5-4B-UD-Q4_K_XL-00001-of-00002.gguf",
		"unsloth/Qwen3.5-4B-GGUF:Q2_K":       "",
	} {
		p, ok := resolveHFModel(ref)
		if filepath.Base(p) != want && !(want == "" && !ok) {
			t.Errorf("%s -> %q %v, want %s", ref, p, ok, want)
		}
	}
	m, _ := resolveHFModel("unsloth/Qwen3.5-4B-GGUF:UD-Q4_K_XL")
	if p := projectorFor(nil, m, "unsloth/Qwen3.5-4B-GGUF:UD-Q4_K_XL"); filepath.Base(p) != "mmproj-F16.gguf" {
		t.Errorf("a quant in a subfolder finds the snapshot's F16 projector: %q", p)
	}
	if p := projectorFor([]string{"--no-mmproj"}, m, "unsloth/Qwen3.5-4B-GGUF"); p != "" {
		t.Errorf("--no-mmproj: %q", p)
	}
	if p := projectorFor([]string{"--mmproj", "/x/mm.gguf"}, "/x/m.gguf", ""); p != "/x/mm.gguf" {
		t.Errorf("--mmproj: %q", p)
	}
	if p := projectorFor([]string{"--mmproj", "/x/mm.gguf", "--no-mmproj-offload"}, "/x/m.gguf", ""); p != "" {
		t.Errorf("a projector kept on the CPU takes no VRAM: %q", p)
	}
	if p := projectorFor(nil, "/x/m.gguf", ""); p != "" {
		t.Errorf("a local model without --mmproj has none: %q", p)
	}
	// llama.cpp's flat cache: owner_repo_file, other repos' projectors ignored.
	flat := filepath.Join(r.dir, "llama-cache")
	writeSized(t, filepath.Join(flat, "ggml-org_gemma-3-4b-it-GGUF_gemma-3-4b-it-Q4_K_M.gguf"), 1)
	writeSized(t, filepath.Join(flat, "ggml-org_gemma-3-4b-it-GGUF_mmproj-model-f16.gguf"), 1)
	writeSized(t, filepath.Join(flat, "other_repo-GGUF_mmproj-F16.gguf"), 1)
	fm, ok := resolveHFModel("ggml-org/gemma-3-4b-it-GGUF:Q4_K_M")
	if !ok || filepath.Base(fm) != "ggml-org_gemma-3-4b-it-GGUF_gemma-3-4b-it-Q4_K_M.gguf" {
		t.Fatalf("flat cache: %q %v", fm, ok)
	}
	if p := projectorFor(nil, fm, "ggml-org/gemma-3-4b-it-GGUF:Q4_K_M"); filepath.Base(p) != "ggml-org_gemma-3-4b-it-GGUF_mmproj-model-f16.gguf" {
		t.Errorf("flat cache projector: %q", p)
	}
	id := Identify(confWith("unsloth/Qwen3.5-4B-GGUF:Q8_0", []int{4}), r.cfg)
	if !id.Ok || filepath.Base(id.mmproj) != "mmproj-F16.gguf" {
		t.Errorf("identify -hf: %+v", id)
	}
}

func TestParseMeasureOutput(t *testing.T) {
	out := []byte("some log on stdout\n" + measureLinePrefix + `{"state":"measuring","payload":{"result":"measured","n_ctx_train":262144,` +
		`"min":{"n_ctx":8192,"devices":[{"kind":"device","name":"ROCm0","total":34342961152,"free":30000000000,"model":10737418240,"context":1073741824,"compute":536870912},` +
		`{"kind":"device","name":"ROCm1","total":34342961152,"free":30000000000,"model":10737418240,"context":1073741824,"compute":1},` +
		`{"kind":"buffer_type","name":"ROCm0_Split","model":5,"context":0,"compute":0},{"kind":"host","name":"Host","model":314572800,"context":0,"compute":20971520}]},` +
		`"max":{"n_ctx":8192,"devices":[{"kind":"device","name":"ROCm0","total":34342961152,"free":30000000000,"model":10737418240,"context":1073741824,"compute":536870912},` +
		`{"kind":"device","name":"ROCm1","total":34342961152,"free":30000000000,"model":10737418240,"context":1073741824,"compute":1}]}}}` + "\n")
	parts, err := parseMeasureOutput(out, []int{2, 3})
	want := map[int]MemParts{2: {Model: 10240, Context: 1024, Compute: 512}, 3: {Model: 10240, Context: 1024, Compute: 1}}
	if err != nil || !reflect.DeepEqual(parts, want) {
		t.Errorf("parts %v %v, want %v", parts, err, want)
	}
	if _, err := parseMeasureOutput([]byte(measureLinePrefix+`{"state":"measuring","payload":{"result":"failed","error":"model not found"}}`), []int{0}); err == nil || !strings.Contains(err.Error(), "model not found") {
		t.Errorf("failure payload: %v", err)
	}
	if _, err := parseMeasureOutput([]byte("version: 0.7.0\n"), []int{0}); err != errNoMeasurement {
		t.Errorf("no line: %v", err)
	}
	if _, err := parseMeasureOutput([]byte(measureLinePrefix+`{"state":"loading","payload":{}}`), []int{0}); err != errNoMeasurement {
		t.Errorf("another state is not a measurement: %v", err)
	}
}

func TestParseFitPrint(t *testing.T) {
	// common_fit_print leaves a space before each newline.
	out := []byte("ROCm0 9216 1024 512 \nROCm1 9000 1000 400 \nHost 300 0 20 \n")
	parts, err := parseFitPrint(out, []int{1, 4})
	if err != nil || !reflect.DeepEqual(parts, map[int]MemParts{1: {Model: 9216, Context: 1024, Compute: 512}, 4: {Model: 9000, Context: 1000, Compute: 400}}) {
		t.Errorf("parts %v %v", parts, err)
	}
	if _, err := parseFitPrint([]byte("Host 300 0 20\n"), []int{0}); err == nil {
		t.Error("only a Host line: no GPU sizes")
	}
	args := fitArgs([]string{"-hf", "x/y", "--port", "9", "-c", "8192", "-ngl", "99", "--mmproj", "/m.gguf", "-kvu", "-np", "2", "--flash-attn=on", "--swa-full", "--jinja"}, "/models/y.gguf", false)
	if got := strings.Join(args, " "); got != "-m /models/y.gguf -c 8192 -ngl 99 -np 2 --flash-attn=on --swa-full --fit-print on" {
		t.Errorf("fitArgs = %s", got)
	}
	if got := strings.Join(fitArgs([]string{"-c", "8192", "-np", "2", "--swa-full", "-ctk", "q8_0"}, "/m.gguf", true), " "); got != "-m /m.gguf -c 8192 -ctk q8_0 --fit-print on" {
		t.Errorf("minimal fitArgs = %s", got)
	}
	// A shallow clone says build 1 whatever its age: unknown, like none.
	if parseBuild("version: 0.8.0 (build 11960, commit 1a2b3c)\nbuilt with cc for x86_64") != 11960 || parseBuild("version: 4589 (a1b2c3d4)\n") != 4589 || parseBuild("") != 0 ||
		parseBuild("version: 0.8.0-dev (build 1, commit 785322d)\nbuilt with GNU 11.4.0 for Linux x86_64") != 0 || parseBuild("version: 0.8.0 (build 0, commit 785322d)") != 0 {
		t.Error("parseBuild")
	}
}

func TestMeasureRoleEstimate(t *testing.T) {
	r := newEstRig(t)
	model := r.model(t, 1)
	mm := filepath.Join(r.dir, "models", "mmproj-F16.gguf")
	writeSized(t, mm, 100)
	ic := confWith(model, []int{2, 3}, "--fake-mem", "model=18000,ctx=2000,compute=1000", "--mmproj", mm)
	est, done := r.v.Estimate(context.Background(), ic, false)
	if !done || est.Source != SrcEstimate {
		t.Fatalf("estimate: %+v done=%v", est, done)
	}
	want := map[int]MemParts{2: {Model: 9000, Context: 1000, Compute: 500, Mmproj: 110}, 3: {Model: 9000, Context: 1000, Compute: 500}}
	if !reflect.DeepEqual(est.Breakdown, want) || est.Need[2] != 10610 || est.Need[3] != 10500 {
		t.Errorf("breakdown %v need %v", est.Breakdown, est.Need)
	}
	// Cached by config: the next ask runs nothing.
	if e, pending := r.v.Peek(ic, false); e.Source != SrcEstimate || pending || e.Need[2] != 10610 {
		t.Errorf("cached: %+v %v", e, pending)
	}
}

func TestMeasureRoleFallbacks(t *testing.T) {
	r := newEstRig(t)
	model := r.model(t, 4096)

	t.Run("failure payload, no fit-params: rough", func(t *testing.T) {
		est := r.v.runEstimate(context.Background(), confWith(model, []int{0}), Identify(confWith(model, []int{0}, "--fake-mem", "fail=boom"), r.cfg))
		if est.Source != srcRough || est.Need[0] != 4096+1536 || !strings.Contains(est.Note, "boom") || !strings.Contains(est.Note, "llama-fit-params: not installed") {
			t.Errorf("%+v", est)
		}
	})
	t.Run("no line, fit-params next to the binary", func(t *testing.T) {
		fit := filepath.Join(r.dir, "llama-fit-params")
		if err := fakes.WriteExec(fit, "#!/bin/sh\necho \"$@\" > '"+filepath.Join(r.dir, "fit-args")+"'\necho 'load: something' >&2\nprintf 'ROCm0 3900 300 200 \\nHost 10 0 1 \\n'\n"); err != nil {
			t.Fatal(err)
		}
		defer os.Remove(fit)
		ic := confWith(model, []int{1})
		est := r.v.runEstimate(context.Background(), ic, Identify(ic, r.cfg))
		if est.Source != srcFitParams || est.Need[1] != 4400 || !strings.Contains(est.Note, "no measurement") {
			t.Errorf("%+v", est)
		}
		b, _ := os.ReadFile(filepath.Join(r.dir, "fit-args"))
		if got := strings.TrimSpace(string(b)); got != "-m "+model+" -ngl 99 -c 8192 -mg 0 -ctk q8_0 -ctv q8_0 --fit-print on" {
			t.Errorf("fit-params args: %s", got)
		}
	})
	t.Run("old build: skipped without running it", func(t *testing.T) {
		t.Setenv("AI_HUB_FAKE_BUILD", "11553")
		forgetBuilds(t)
		v := newVRAMState(r.cfg, NewManager(r.cfg))
		ic := confWith(model, []int{0}, "--fake-mem", "model=1,ctx=1,compute=1")
		_, err := v.measureRole(context.Background(), Identify(ic, r.cfg), ic.GPUIDs)
		if err == nil || !strings.Contains(err.Error(), "build 11553 is older than b11930") {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("a build that ignores the role can't bind the held port", func(t *testing.T) {
		t.Setenv("AI_HUB_FAKE_BUILD", "0")
		forgetBuilds(t)
		v := newVRAMState(r.cfg, NewManager(r.cfg))
		ic := confWith(model, []int{0}, "--fake-mem", "old")
		start := time.Now()
		_, err := v.measureRole(context.Background(), Identify(ic, r.cfg), ic.GPUIDs)
		if err == nil || !strings.Contains(err.Error(), "no measurement") || time.Since(start) > 10*time.Second {
			t.Errorf("err = %v after %s", err, time.Since(start))
		}
	})
	t.Run("timeout kills it", func(t *testing.T) {
		old := MeasureTimeout
		MeasureTimeout = 300 * time.Millisecond
		defer func() { MeasureTimeout = old }()
		ic := confWith(model, []int{0}, "--fake-mem", "hang")
		start := time.Now()
		_, err := r.v.measureRole(context.Background(), Identify(ic, r.cfg), ic.GPUIDs)
		if err == nil || !strings.Contains(err.Error(), "longer than") || time.Since(start) > 5*time.Second {
			t.Errorf("err = %v after %s", err, time.Since(start))
		}
	})
}

func TestPresetVRAMFigures(t *testing.T) {
	for name, p := range config.ImagePresets {
		want := max(1, p.GPUs)
		if len(p.VRAMMB) != want {
			t.Errorf("image preset %s: VRAMMB %v for %d GPU(s)", name, p.VRAMMB, want)
		}
		for _, mb := range p.VRAMMB {
			if mb < 1024 || mb > 32768 {
				t.Errorf("image preset %s: %d MB", name, mb)
			}
		}
	}
	for name, p := range config.SpeechPresets {
		if p.VRAMMB < 512 || p.VRAMMB > 32768 {
			t.Errorf("voice preset %s: VRAMMB %d", name, p.VRAMMB)
		}
	}
	cfg := &config.Config{ImageGeneration: config.ImageGenConf{Enabled: true, Models: []config.ImageModelConf{{Model: "qwen-image-edit-2511-q8", GPUIDs: []int{3, 4}}}},
		TextToSpeech: config.SpeechConf{Enabled: true, Models: []config.SpeechModelConf{{Model: "ming3-tts", GPUIDs: []int{4}}}}}
	var img, tts config.InstanceConf
	for _, ic := range cfg.ManagedInstancesLocked() {
		switch ic.Role {
		case config.RoleImageGen:
			img = ic
		case config.RoleSpeech:
			tts = ic
		}
	}
	if e, ok := presetEstimate(img, cfg); !ok || e.Source != srcPreset || !reflect.DeepEqual(e.Need, map[int]int64{3: 26624, 4: 9216}) {
		t.Errorf("two-GPU image preset: %+v", e)
	}
	if e, ok := presetEstimate(tts, cfg); !ok || !reflect.DeepEqual(e.Need, map[int]int64{4: 2048}) {
		t.Errorf("voice preset: %+v", e)
	}
	// A service model is identified by its preset, never by building its
	// launch (audiocpp_server's would write a config file).
	v := newVRAMState(cfg, NewManager(cfg))
	if e, pending := v.Peek(tts, true); e.Source != srcPreset || pending {
		t.Errorf("voice model peek: %+v %v", e, pending)
	}
}
