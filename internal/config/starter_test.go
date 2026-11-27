package config

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestStarterConfigIsValid(t *testing.T) {
	for _, bin := range []string{"/opt/homebrew/bin/llama-server", ""} {
		for _, backend := range []string{"metal", "cuda", "rocm", "vulkan"} {
			cfg, err := DecodeConfig(StarterConfig(bin, backend))
			if err != nil {
				t.Fatalf("%q %s: %v", bin, backend, err)
			}
			if err := cfg.Validate(); err != nil {
				t.Errorf("%q %s: %v", bin, backend, err)
			}
			want := bin
			if want == "" {
				want = "llama-server"
			}
			if cfg.ServerBin != want || cfg.GPUBackend != backend || cfg.Host != "127.0.0.1" || len(cfg.Instances) != 0 || cfg.ManagerPort != 8080 {
				t.Errorf("%q %s: %+v", bin, backend, cfg)
			}
		}
	}
}

func TestWriteStarterConfigOnlyWhenMissing(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "config.yaml")
	made, _, backend, err := WriteStarterConfig(path)
	if err != nil || !made {
		t.Fatalf("first start: made=%v err=%v", made, err)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("starter file: %v %v", st, err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatalf("the starter config loads: %v", err)
	}
	if cfg.GPUBackend != backend {
		t.Errorf("gpu_backend %q, detected %q", cfg.GPUBackend, backend)
	}

	mine := []byte("server_bin: /x/llama-server\nmanager_port: 9000\n")
	if err := os.WriteFile(path, mine, 0o600); err != nil {
		t.Fatal(err)
	}
	if made, _, _, err := WriteStarterConfig(path); err != nil || made {
		t.Fatalf("an existing config: made=%v err=%v", made, err)
	}
	if b, _ := os.ReadFile(path); string(b) != string(mine) {
		t.Errorf("an existing config was changed: %s", b)
	}
}

func TestStarterConfigSaysWhenLlamaServerIsMissing(t *testing.T) {
	if s := string(StarterConfig("", "metal")); !strings.Contains(s, "not found") || !strings.Contains(s, "server_bin: llama-server") {
		t.Errorf("%s", s)
	}
}

// TestDetectLlamaServer: llama-server is found on PATH first, then where a
// Mac (Homebrew) or Linux (a package, a release unpacked or a build in the
// home folder or /opt) usually has it.
func TestDetectLlamaServer(t *testing.T) {
	bin := t.TempDir()
	stub := filepath.Join(bin, "llama-server")
	if err := os.WriteFile(stub, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	if got := DetectProgram("llama-server"); got != stub {
		t.Errorf("on PATH: %q", got)
	}

	for _, want := range []string{"/usr/bin/llama-server", "~/llama.cpp/build/bin/llama-server", "~/workspace/llama.cpp/build/bin/llama-server", "/opt/llama.cpp/build/bin/llama-server"} {
		if !slices.Contains(programPlaces["llama-server"], want) {
			t.Errorf("not looked for: %s", want)
		}
	}
	// A build in the home folder, with nothing on PATH.
	home := t.TempDir()
	built := filepath.Join(home, "workspace", "llama.cpp", "build", "bin", "llama-server")
	os.MkdirAll(filepath.Dir(built), 0o755)
	if err := os.WriteFile(built, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", t.TempDir())
	t.Setenv("HOME", home)
	saved := programPlaces["llama-server"]
	t.Cleanup(func() { programPlaces["llama-server"] = saved })
	var homeOnly []string // this machine's own llama-server mustn't answer
	for _, p := range saved {
		if strings.HasPrefix(p, "~/") {
			homeOnly = append(homeOnly, p)
		}
	}
	programPlaces["llama-server"] = homeOnly
	if got := DetectProgram("llama-server"); got != built {
		t.Errorf("in ~/workspace: %q", got)
	}
}
