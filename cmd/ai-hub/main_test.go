package main

import (
	"os"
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

// TestBackupFlags: -backup makes an archive of a real AI Hub's files,
// -restore-check finds it whole without changing anything, and -restore
// brings it back on another "machine" (the account signs in there).
func TestBackupFlags(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the binary")
	}
	bin := filepath.Join(t.TempDir(), "ai-hub")
	if out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput(); err != nil {
		t.Skipf("go build: %v\n%s", err, out)
	}
	a := t.TempDir()
	conf := filepath.Join(a, "config.yaml")
	// A port nothing listens on, so -restore doesn't think AI Hub is running.
	if err := os.WriteFile(conf, []byte("manager_port: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	set := exec.Command(bin, "-config", conf, "-set-password", "admin")
	set.Stdin = strings.NewReader("pass-word-1\npass-word-1\n")
	if out, err := set.CombinedOutput(); err != nil {
		t.Fatalf("-set-password: %v %s", err, out)
	}
	archive := filepath.Join(t.TempDir(), "hub.tar.gz")
	out, err := exec.Command(bin, "-config", conf, "-backup", archive).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Backed up") {
		t.Fatalf("-backup: %v %s", err, out)
	}
	b := t.TempDir()
	confB := filepath.Join(b, "config.yaml")
	// Another machine's config, on a port nothing listens on (an AI Hub
	// answering on the port, 8080 without a config, makes -restore refuse).
	os.WriteFile(confB, []byte("manager_port: 2\n"), 0o600)
	out, err = exec.Command(bin, "-config", confB, "-restore-check", archive).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "The backup is whole") {
		t.Fatalf("-restore-check: %v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(b, "chats.db")); !os.IsNotExist(err) {
		t.Fatal("-restore-check changed something")
	}
	out, err = exec.Command(bin, "-config", confB, "-restore", archive).CombinedOutput()
	if err != nil || !strings.Contains(string(out), "Restored") || !strings.Contains(string(out), "config.yaml.before-restore-") {
		t.Fatalf("-restore: %v %s", err, out)
	}
	if got, _ := os.ReadFile(confB); string(got) != "manager_port: 1\n" {
		t.Errorf("restored config = %q", got)
	}
	if _, err := os.Stat(filepath.Join(b, "chats.db")); err != nil {
		t.Errorf("no restored chats.db: %v", err)
	}
	// The same account's password still works there.
	set = exec.Command(bin, "-config", confB, "-set-password", "admin")
	set.Stdin = strings.NewReader("pass-word-2\npass-word-2\n")
	if out, err := set.CombinedOutput(); err != nil || strings.Contains(string(out), "created") {
		t.Errorf("the restored database lacks the account: %v %s", err, out)
	}
	// A file that isn't a backup.
	junk := filepath.Join(t.TempDir(), "junk")
	os.WriteFile(junk, []byte("hello"), 0o600)
	if out, err := exec.Command(bin, "-config", confB, "-restore-check", junk).CombinedOutput(); err == nil {
		t.Errorf("-restore-check accepted junk: %s", out)
	}
}
