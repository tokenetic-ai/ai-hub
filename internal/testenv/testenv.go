// Package testenv keeps tests away from the machine they run on. Every
// package's TestMain that could read a model cache calls IsolateHome first.
package testenv

import (
	"os"
	"path/filepath"
)

// RealHome is $HOME before IsolateHome (the manual interop checks give it
// back to npx).
var RealHome string

// IsolateHome points $HOME and every model cache the manager reads (the HF
// hub cache, llama.cpp's caches) at an empty temp folder, so no test reads
// the developer's or the server's real models: on a server with hundreds
// of GB of them the dashboard's storage scan alone took seconds. Tests that
// need a cache t.Setenv their own.
func IsolateHome() (cleanup func()) {
	RealHome = os.Getenv("HOME")
	dir, err := os.MkdirTemp("", "lm-test-home-")
	if err != nil {
		panic(err)
	}
	for k, v := range map[string]string{
		"HOME":                  filepath.Join(dir, "home"),
		"XDG_CACHE_HOME":        filepath.Join(dir, "cache"),
		"HF_HOME":               filepath.Join(dir, "hf"),
		"HF_HUB_CACHE":          filepath.Join(dir, "hf", "hub"),
		"HUGGINGFACE_HUB_CACHE": "",
		"LLAMA_CACHE":           filepath.Join(dir, "llama.cpp"),
	} {
		if v == "" {
			os.Unsetenv(k)
		} else {
			os.Setenv(k, v)
		}
	}
	return func() { os.RemoveAll(dir) }
}
