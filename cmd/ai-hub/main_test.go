package main

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The fakes turn a process into a fake server when certain environment
// variables are set, and testenv redirects HOME: neither may be linked into
// the real binary.
func TestBinaryLinksNoTestSupport(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", ".").Output()
	if err != nil {
		t.Skipf("go list: %v", err)
	}
	for _, p := range strings.Fields(string(out)) {
		for _, bad := range []string{"/internal/fakes", "/internal/testenv", "/mcpfake"} {
			if strings.HasSuffix(p, bad) {
				t.Errorf("cmd/ai-hub links %s", p)
			}
		}
	}
}

// TestVersionFlag: a binary built with the version stamped in (as a release
// is) prints it for -version and exits.
func TestVersionFlag(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "ai-hub")
	build := exec.Command("go", "build", "-o", bin, "-ldflags", "-X github.com/tokenetic-ai/ai-hub/internal/app.Version=v9.8.7", ".")
	if out, err := build.CombinedOutput(); err != nil {
		t.Skipf("go build: %v\n%s", err, out)
	}
	out, err := exec.Command(bin, "-version").CombinedOutput()
	if err != nil || !strings.HasPrefix(string(out), "ai-hub v9.8.7 (") {
		t.Fatalf("-version: %v %q", err, out)
	}
}
