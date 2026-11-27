package supervisor

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// sparseModel puts a preset's file in the HF cache at its size without
// writing it (a sparse file), as if it had been downloaded.
func sparseModel(t *testing.T, f config.ImageFile) string {
	t.Helper()
	p := filepath.Join(f.SnapshotDir(f.Rev), filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Create(p)
	if err != nil {
		t.Fatal(err)
	}
	if err := fh.Truncate(f.Size); err != nil {
		t.Fatal(err)
	}
	fh.Close()
	return p
}

func TestDocModelInstancesAndLaunch(t *testing.T) {
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	cfg := newTestConfig(t)
	cfg.GPUBackend, cfg.Host, cfg.ExtraArgs, cfg.CacheTypeK, cfg.ManagerPort = "rocm", "0.0.0.0", []string{"-np", "1", "--draft-max", "8"}, "q8_0", 8080
	cfg.Docs = config.DocsConf{Enabled: true, Embedder: "qwen3-embedding-0.6b", Reranker: "qwen3-reranker-0.6b", RerankerArgs: []string{"-fa", "off"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	byName := map[string]config.InstanceConf{}
	for _, ic := range cfg.ManagedInstancesLocked() {
		byName[ic.Name] = ic
	}
	emb, rer := byName[config.DocEmbedderName], byName[config.DocRerankerName]
	if emb.Role != config.RoleDocEmbed || rer.Role != config.RoleDocRerank || emb.Port != 9130 || rer.Port != 9131 || !reflect.DeepEqual(emb.GPUIDs, []int{0}) ||
		!reflect.DeepEqual(rer.GPUIDs, []int{0}) || emb.BootStart() || emb.LoadModeOrDefault() != config.LoadAlways {
		t.Fatalf("instances: %+v %+v", emb, rer)
	}
	// Not downloaded yet: the launch only looks.
	if _, err := BuildLaunch(emb, cfg); !errors.Is(err, errDocModelMissing) {
		t.Fatalf("missing file: %v", err)
	}
	embFile := sparseModel(t, config.DocModelPresets["qwen3-embedding-0.6b"].File)
	rerFile := sparseModel(t, config.DocModelPresets["qwen3-reranker-0.6b"].File)
	for _, tc := range []struct {
		ic   config.InstanceConf
		file string
		want []string
		not  []string
	}{
		{emb, embFile, []string{"--embeddings", "--pooling last", "-np 2", "-b 2048", "-ub 2048", "-c 4096", "-ctk f16", "-ctv f16", "--port 9130", "--host 127.0.0.1", "--alias doc-embedder",
			"--log-verbosity 2", "-fit off"}, []string{"--draft-max", "--jinja", "--no-jinja", "-np 1", "--reranking", "-hf"}},
		{rer, rerFile, []string{"--reranking", "-np 2", "-c 4096", "-ctk f16", "--port 9131", "--host 127.0.0.1", "-fa off", "-fit off"},
			[]string{"--draft-max", "--embeddings", "--pooling"}},
	} {
		spec, err := BuildLaunch(tc.ic, cfg)
		if err != nil {
			t.Fatal(err)
		}
		line := " " + strings.Join(spec.Args, " ") + " "
		if config.ArgValue(spec.Args, "-m") != tc.file || spec.host != "127.0.0.1" || !slices.Contains(spec.Env, "HIP_VISIBLE_DEVICES=0") || spec.bin != cfg.ServerBin {
			t.Errorf("%s: %+v", tc.ic.Name, spec)
		}
		for _, w := range tc.want {
			if !strings.Contains(line, " "+w+" ") {
				t.Errorf("%s lacks %q: %s", tc.ic.Name, w, line)
			}
		}
		for _, w := range tc.not {
			if strings.Contains(line, " "+w+" ") {
				t.Errorf("%s has %q: %s", tc.ic.Name, w, line)
			}
		}
	}
	// The ledger's figure is the preset's, on the Docs GPU.
	mgr := NewManager(cfg)
	if est, _ := mgr.Vram.Peek(emb, false); est.Source != srcPreset || est.Need[0] != 1600 {
		t.Errorf("VRAM estimate: %+v", est)
	}
	// Another card only by asking; Docs off or no model: no instances.
	gpu := 2
	cfg.Docs.GPU = &gpu
	if ic := cfg.Docs.Models()[0].InstanceConf(); !reflect.DeepEqual(ic.GPUIDs, []int{2}) {
		t.Errorf("gpu 2: %v", ic.GPUIDs)
	}
	for _, c := range []config.DocsConf{{Embedder: "qwen3-embedding-0.6b"}, {Enabled: true}} {
		if n := len(c.Models()); n != 0 {
			t.Errorf("%+v: %d models", c, n)
		}
	}
	// Ports and names are theirs.
	for name, mod := range map[string]func(*config.Config){
		"manager port": func(c *config.Config) { c.ManagerPort = 9130 },
		"reader port":  func(c *config.Config) { c.ImageRecognition = config.ImageRecConf{Enabled: true, Port: 9131} },
		"instance port": func(c *config.Config) {
			c.Instances = []config.InstanceConf{{Name: "x", Model: "/m.gguf", Port: 9130, GPUIDs: []int{0}}}
		},
		"instance name": func(c *config.Config) {
			c.Instances = []config.InstanceConf{{Name: config.DocRerankerName, Model: "/m.gguf", Port: 9200, GPUIDs: []int{0}}}
		},
		"speech port": func(c *config.Config) {
			c.TextToSpeech = config.SpeechConf{Enabled: true, Model: "qwen3-tts", Port: 9130, Voices: []config.SpeechVoiceConf{{Name: "v", File: "/v.wav"}}}
		},
	} {
		c := newTestConfig(t)
		c.ManagerPort = 8080
		c.Docs = config.DocsConf{Enabled: true, Embedder: "qwen3-embedding-0.6b", Reranker: "gte-reranker-modernbert-base"}
		mod(c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s: no clash found", name)
		}
	}
	c := newTestConfig(t)
	c.Docs = config.DocsConf{Enabled: true, Embedder: "harrier-0.6b"}
	if err := c.CheckInstanceLocked(config.InstanceConf{Name: "y", Model: "/m.gguf", Port: 9130, GPUIDs: []int{0}}); err == nil {
		t.Error("an instance took the embedder's port")
	}
}

func TestDocModelArgsAndChecks(t *testing.T) {
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	// The model's own flags replace the preset's and the launch's: each once
	// on the line (llama-server warns about a flag given twice).
	cfg := newTestConfig(t)
	cfg.ManagerPort = 8080
	cfg.Docs = config.DocsConf{Enabled: true, Embedder: "qwen3-embedding-0.6b",
		EmbedderArgs: []string{"-np", "4", "-c", "8192", "-fa", "off", "--n-gpu-layers", "50", "-ctk", "q8_0", "--cache-type-v=q8_0", "--fit", "on", "-lv", "3"}}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	sparseModel(t, config.DocModelPresets["qwen3-embedding-0.6b"].File)
	spec, err := BuildLaunch(cfg.Docs.Models()[0].InstanceConf(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	count := func(flag string) int {
		n := 0
		for _, a := range spec.Args {
			if a == flag {
				n++
			}
		}
		return n
	}
	if count("-c") != 1 || config.ArgValue(spec.Args, "-c") != "8192" || count("-np") != 1 || config.ArgValue(spec.Args, "-np") != "4" ||
		config.ArgValue(spec.Args, "--pooling") != "last" || config.ArgValue(spec.Args, "-ub") != "2048" || config.ArgValue(spec.Args, "-fa") != "off" ||
		config.HasArg(spec.Args, "-ngl") || config.ArgValue(spec.Args, "--n-gpu-layers") != "50" || count("-ctk") != 1 || config.ArgValue(spec.Args, "-ctk") != "q8_0" ||
		config.HasArg(spec.Args, "-ctv") || config.ArgValue(spec.Args, "--cache-type-v") != "q8_0" || config.HasArg(spec.Args, "-fit") || config.ArgValue(spec.Args, "--fit") != "on" ||
		config.HasArg(spec.Args, "--log-verbosity") || config.ArgValue(spec.Args, "-lv") != "3" {
		t.Errorf("own args: %v", spec.Args)
	}
	if got := keepLastArgs([]string{"-m", "x", "-c", "1", "--port", "9", "--ctx-size=2", "-c"}, config.DocArgFlags); !reflect.DeepEqual(got, []string{"-m", "x", "--port", "9", "-c"}) {
		t.Errorf("keepLastArgs: %v", got)
	}
	e := config.DocModelEntry{Key: "qwen3-embedding-0.6b", Role: config.RoleDocEmbed, Preset: config.DocModelPresets["qwen3-embedding-0.6b"], Extra: []string{"--parallel=2", "--ctx-size=4096", "--pooling", "mean"}}
	args, ctx := e.LaunchArgs()
	if ctx != 4096 || config.HasArg(args, "-np") || config.ArgValue(args, "-np", "--parallel") != "2" || config.ArgValue(args, "--pooling") != "mean" ||
		slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--ctx-size") }) || slices.Contains(args, "last") {
		t.Errorf("long forms: %d %v", ctx, args)
	}
	// Slots or micro-batches too small for the inputs are refused, with
	// what to raise.
	for _, tc := range []struct {
		conf config.DocsConf
		want string
	}{
		{config.DocsConf{Enabled: true, Embedder: "qwen3-embedding-0.6b", EmbedderArgs: []string{"-np", "4"}}, "docs.embedder_args: -c 4096 over -np 4 gives each slot 1024 tokens"},
		{config.DocsConf{Enabled: true, Reranker: "qwen3-reranker-0.6b", RerankerArgs: []string{"-ub", "512"}}, "docs.reranker_args: -ub 512"},
	} {
		if err := tc.conf.Check(); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%+v: %v", tc.conf, err)
		}
	}
	// NoJinja turns jinja off; a removed preset says what to use instead.
	p := config.DocModelPresets["qwen3-embedding-0.6b"]
	p.NoJinja = true
	if args, _ := (config.DocModelEntry{Preset: p}).LaunchArgs(); !config.HasArg(args, "--no-jinja") {
		t.Errorf("no jinja: %v", args)
	}
	if args, _ := (config.DocModelEntry{Preset: p, Extra: []string{"--jinja"}}).LaunchArgs(); config.HasArg(args, "--no-jinja") {
		t.Errorf("own --jinja: %v", args)
	}
	err = config.DocsConf{Enabled: true, Reranker: "bge-reranker-v2-m3"}.Check()
	if err == nil || !strings.Contains(err.Error(), `docs.reranker "bge-reranker-v2-m3" was removed`) || !strings.Contains(err.Error(), "use gte-reranker-modernbert-base or qwen3-reranker-0.6b") {
		t.Errorf("removed preset: %v", err)
	}
	if err := (config.DocsConf{Embedder: "nope"}).Check(); err == nil || !strings.Contains(err.Error(), "use harrier-0.6b, qwen3-embedding-0.6b or qwen3-embedding-4b") {
		t.Errorf("unknown embedder: %v", err)
	}
}
