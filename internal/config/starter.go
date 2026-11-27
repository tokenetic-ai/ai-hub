package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// programPlaces are where AI Hub's programs usually are when they aren't on
// PATH (a service's PATH is short): Homebrew on Apple silicon and Intel, a
// Linux package, then builds (or llama.cpp's release archives, which unpack
// to build/bin) in the home folder or /opt. A * matches one folder (a build
// preset's name). install.sh looks in the same places for llama-server.
var programPlaces = map[string][]string{
	"llama-server": {"/opt/homebrew/bin/llama-server", "/usr/local/bin/llama-server", "/usr/bin/llama-server",
		"~/llama.cpp/build/bin/llama-server", "~/workspace/llama.cpp/build/bin/llama-server", "/opt/llama.cpp/build/bin/llama-server"},
	"sd-server": {"/opt/homebrew/bin/sd-server", "/usr/local/bin/sd-server", "~/stable-diffusion.cpp/build/bin/sd-server",
		"/opt/stable-diffusion.cpp/build/bin/sd-server"},
	"audiocpp_server": {"/opt/homebrew/bin/audiocpp_server", "/usr/local/bin/audiocpp_server", "~/audio.cpp/build/*/bin/audiocpp_server",
		"/opt/audio.cpp/build/*/bin/audiocpp_server"},
	"tailscale": {"/opt/homebrew/bin/tailscale", "/usr/local/bin/tailscale", "/usr/bin/tailscale",
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale"},
	// The crawler's browser: Google Chrome or Chromium. Ubuntu's chromium is
	// a snap, tried last (its private /tmp needs care, see crawl_chrome.go).
	"chrome": {"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome", "~/Applications/Google Chrome.app/Contents/MacOS/Google Chrome",
		"/Applications/Chromium.app/Contents/MacOS/Chromium", "/opt/homebrew/bin/chromium",
		"/usr/bin/google-chrome-stable", "/usr/bin/google-chrome", "/opt/google/chrome/chrome", "/usr/bin/chromium", "/usr/bin/chromium-browser",
		"/usr/local/bin/chromium", "/snap/bin/chromium"},
	// Docker Desktop on a Mac, Docker Engine on Linux.
	"docker": {"/usr/local/bin/docker", "/opt/homebrew/bin/docker", "/usr/bin/docker",
		"/Applications/Docker.app/Contents/Resources/bin/docker"},
}

// DetectProgram finds one of AI Hub's programs (llama-server, sd-server,
// audiocpp_server, tailscale, docker, chrome): on PATH, then in the usual
// places. It returns "" when there is none.
func DetectProgram(name string) string {
	if name == "chrome" {
		// Chrome's program has other names on PATH.
		for _, n := range []string{"google-chrome-stable", "google-chrome", "chromium", "chromium-browser"} {
			if p, err := exec.LookPath(n); err == nil && !strings.HasPrefix(p, "/snap/") {
				if abs, err := filepath.Abs(p); err == nil {
					return abs
				}
				return p
			}
		}
	} else if p, err := exec.LookPath(name); err == nil {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	home, _ := os.UserHomeDir()
	for _, p := range programPlaces[name] {
		if rest, ok := cutHome(p); ok {
			if home == "" {
				continue
			}
			p = filepath.Join(home, rest)
		}
		matches, _ := filepath.Glob(p)
		for _, m := range matches {
			if st, err := os.Stat(m); err == nil && st.Mode().IsRegular() && st.Mode().Perm()&0o111 != 0 {
				return m
			}
		}
	}
	return ""
}

// DetectServerBin finds llama-server; "" when there is none.
func DetectServerBin() string { return DetectProgram("llama-server") }

// DetectPrograms finds every program Settings can point at, by name.
func DetectPrograms() map[string]string {
	out := map[string]string{}
	for name := range programPlaces {
		out[name] = DetectProgram(name)
	}
	return out
}

func cutHome(p string) (string, bool) {
	if len(p) > 2 && p[:2] == "~/" {
		return p[2:], true
	}
	return "", false
}

// DetectGPUBackend picks gpu_backend for this machine: Metal on a Mac, CUDA
// with NVIDIA's tools, ROCm with AMD's, else Vulkan, which most GPUs run.
func DetectGPUBackend() string {
	if runtime.GOOS == "darwin" {
		return "metal"
	}
	if _, err := exec.LookPath("nvidia-smi"); err == nil {
		return "cuda"
	}
	if _, err := exec.LookPath("rocm-smi"); err == nil {
		return "rocm"
	}
	if _, err := os.Stat("/opt/rocm/bin/rocm-smi"); err == nil {
		return "rocm"
	}
	return "vulkan"
}

// StarterConfig is the config.yaml AI Hub writes when it starts without one:
// llama-server and the GPU backend as found on this machine, model servers
// only on this machine, and no models yet (the admin adds them in the web
// UI). serverBin "" (none found) is written as plain llama-server, so a
// later install on PATH works without editing the file.
func StarterConfig(serverBin, backend string) []byte {
	note := "the llama.cpp server that runs the models"
	if serverBin == "" {
		serverBin = "llama-server"
		note = "not found when this file was made: install llama.cpp, or put its path here"
	}
	return []byte(fmt.Sprintf(`# AI Hub made this file on its first start. Add models and change most
# settings in the web UI; example.config.yaml in the AI Hub repository lists
# every key.
server_bin: %s   # %s
manager_port: 8080          # the web page and /v1
gpu_backend: %s
host: 127.0.0.1             # model servers are reached only through AI Hub
instances: []
`, serverBin, note, backend))
}

// WriteStarterConfig writes StarterConfig to path when there is no file
// there yet. It reports whether it made one; an existing file is never
// touched.
func WriteStarterConfig(path string) (made bool, serverBin, backend string, err error) {
	if _, err := os.Stat(path); err == nil {
		return false, "", "", nil
	} else if !errors.Is(err, fs.ErrNotExist) {
		return false, "", "", err
	}
	serverBin, backend = DetectServerBin(), DetectGPUBackend()
	if dir := filepath.Dir(path); dir != "" {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return false, "", "", err
		}
	}
	// O_EXCL: two AI Hubs started at once must not both write the file.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, "", "", nil
		}
		return false, "", "", err
	}
	if _, err := f.Write(StarterConfig(serverBin, backend)); err != nil {
		f.Close()
		os.Remove(path)
		return false, "", "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return false, "", "", err
	}
	return true, serverBin, backend, nil
}
