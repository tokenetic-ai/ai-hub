package supervisor

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// forgetBuilds empties the build cache for a test that changes what the
// fake says, and again afterwards.
func forgetBuilds(t *testing.T) {
	t.Helper()
	reset := func() {
		builds.Lock()
		builds.m = map[string]int{}
		builds.Unlock()
	}
	reset()
	t.Cleanup(reset)
}

// setBuild pretends bin's --version said build.
func setBuild(t *testing.T, bin string, build int) {
	t.Helper()
	forgetBuilds(t)
	builds.Lock()
	builds.m[buildKey(bin)] = build
	builds.Unlock()
}

func lmOf(args []string) string {
	if i := slices.Index(args, "-lm"); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestLoadModeFlag(t *testing.T) {
	bin := filepath.Join(t.TempDir(), "llama-server")
	if err := os.WriteFile(bin, []byte("x"), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{ServerBin: bin, Host: "127.0.0.1", NGL: 99, ContextLength: 4096, GPUBackend: "rocm"}
	ic := config.InstanceConf{Name: "m", Model: "/m.gguf", Port: 9001, GPUIDs: []int{1}}
	launch := func() launchSpec {
		t.Helper()
		spec, err := BuildLaunch(ic, cfg)
		if err != nil {
			t.Fatal(err)
		}
		return spec
	}
	setBuild(t, bin, 12211)
	if spec := launch(); lmOf(spec.Args) != "" || slices.Contains(spec.Args, "-lm") {
		t.Errorf("default must pass no -lm: %v", spec.Args)
	}
	cfg.LoadMode = "dio"
	if spec := launch(); lmOf(spec.Args) != "dio" {
		t.Errorf("global dio: %v", spec.Args)
	}
	ic.LoadMode = config.LoadModeDefault
	if spec := launch(); slices.Contains(spec.Args, "-lm") {
		t.Errorf("an instance's default overrides the global mode: %v", spec.Args)
	}
	ic.LoadMode = "none"
	if spec := launch(); lmOf(spec.Args) != "none" {
		t.Errorf("instance none: %v", spec.Args)
	}
	extra := []string{"-lm", "mmap+mlock"}
	ic.ExtraArgs = &extra
	if spec := launch(); strings.Count(strings.Join(spec.Args, " "), "-lm") != 1 || lmOf(spec.Args) != "mmap+mlock" {
		t.Errorf("extra_args' -lm wins: %v", spec.Args)
	}
	ic.ExtraArgs = nil

	// A build known to predate -lm gets no flag and a warning; an unknown
	// one (0, or not read) gets the flag the admin picked.
	setBuild(t, bin, 9000)
	spec := launch()
	if slices.Contains(spec.Args, "-lm") || len(spec.warnings) != 1 || !strings.Contains(spec.warnings[0], "older than b10105") {
		t.Errorf("old build: %v %v", spec.Args, spec.warnings)
	}
	setBuild(t, bin, 0)
	if spec := launch(); lmOf(spec.Args) != "none" || len(spec.warnings) != 0 {
		t.Errorf("build 0: %v %v", spec.Args, spec.warnings)
	}
	forgetBuilds(t)
	if spec := launch(); lmOf(spec.Args) != "none" {
		t.Errorf("unread build: %v", spec.Args)
	}

	// The load mode doesn't change VRAM: the measured figures stay.
	model := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(model, []byte("gguf"), 0o644); err != nil {
		t.Fatal(err)
	}
	ic.Model, ic.LoadMode, cfg.LoadMode = model, "", ""
	h1 := Identify(ic, cfg).Hash
	cfg.LoadMode = "dio"
	if h2 := Identify(ic, cfg).Hash; h1 == "" || h1 != h2 {
		t.Errorf("load_mode changed the config hash: %s vs %s", h1, h2)
	}
}

func TestLoadModeReachesTheProcess(t *testing.T) {
	rig := newFakeRig(t, "healthy", "a")
	rig.cfg.LoadMode = "none"
	forgetBuilds(t)
	mgr := NewManager(rig.cfg)
	t.Cleanup(mgr.Shutdown)
	if err := mgr.StartInstance("a"); err != nil {
		t.Fatal(err)
	}
	inst := mgr.Get("a")
	inst.Mu.Lock()
	args := inst.proc.spec.Args
	inst.Mu.Unlock()
	if lmOf(args) != "none" {
		t.Errorf("args: %v", args)
	}
	if b, ok := cachedBuild(rig.cfg.ServerBin); !ok || b != fakes.FakeBuild {
		t.Errorf("the start didn't read the build first: %d %v", b, ok)
	}
	if w := InstanceWarnings(inst); len(w) != 0 {
		t.Errorf("warnings: %v", w)
	}
}

func decodeAndValidate(s string) (*config.Config, error) {
	cfg, err := config.DecodeConfig([]byte(s))
	if err != nil {
		return nil, err
	}
	return cfg, cfg.Validate()
}

func TestRemovedFlags(t *testing.T) {
	// A file that has them still loads (a running server mustn't break on
	// upgrade), with a warning at boot and on the instance.
	cfg, err := decodeAndValidate("server_bin: /x\nextra_args: [--mlock]\ninstances:\n  - {name: a, model: /m.gguf, port: 9001, gpu_ids: [0], extra_args: [-c, '4096', --no-mmap]}\n  - {name: b, model: /m.gguf, port: 9002, gpu_ids: [0]}\n")
	if err != nil {
		t.Fatalf("a config with removed flags must still load: %v", err)
	}
	w := cfg.RemovedFlagWarnings()
	if len(w) != 2 || !strings.Contains(w[0], "--mlock was removed in llama.cpp b10875") || !strings.Contains(w[1], "instance a extra_args: --no-mmap") {
		t.Errorf("boot warnings: %q", w)
	}
	a, b := NewInstance(cfg.Instances[0], cfg), NewInstance(cfg.Instances[1], cfg)
	if w := InstanceWarnings(a); len(w) != 1 || !strings.Contains(w[0], "include --no-mmap") || !strings.Contains(w[0], "config.yaml") {
		t.Errorf("a: %q", w)
	}
	if w := InstanceWarnings(b); len(w) != 1 || !strings.Contains(w[0], "include --mlock") || !strings.Contains(w[0], "Server defaults") {
		t.Errorf("b uses the global extra_args: %q", w)
	}
	// The settings API refuses them.
	cfg.Path = filepath.Join(t.TempDir(), "config.yaml")
	for _, f := range []string{"--no-mmap", "--mlock", "--mmap", "-dio", "--direct-io"} {
		args := []string{"-fa", "on", f}
		if _, err := cfg.UpdateSettings(config.Settings{ExtraArgs: &args}, true); err == nil || !strings.Contains(err.Error(), "use load_mode") {
			t.Errorf("%s: %v", f, err)
		}
	}
	ok := []string{"-lm", "none"}
	if _, err := cfg.UpdateSettings(config.Settings{ExtraArgs: &ok}, true); err != nil {
		t.Error(err)
	}
}
