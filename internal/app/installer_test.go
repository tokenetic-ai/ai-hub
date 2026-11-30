//go:build unix

package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// installerRig runs install.sh's Linux side from a scratch copy of the repo
// with stub uname/id/whoami/systemctl/go/sudo/chown, installing into temp
// dirs.
type installerRig struct {
	repo, bin, conf, unit, log string
	env                        []string
}

func newInstallerRig(t *testing.T) *installerRig {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir()) // the script reports resolved paths (/var -> /private/var on macOS)
	if err != nil {
		t.Fatal(err)
	}
	r := &installerRig{
		repo: filepath.Join(root, "repo"), bin: filepath.Join(root, "bin"),
		conf: filepath.Join(root, "etc"), unit: filepath.Join(root, "systemd"),
		log: filepath.Join(root, "calls.log"),
	}
	for _, f := range []string{"install.sh", "ai-hub.service"} {
		data, err := os.ReadFile(filepath.Join("..", "..", f))
		if err != nil {
			t.Fatal(err)
		}
		mustWriteFile(t, filepath.Join(r.repo, f), 0)
		if err := os.WriteFile(filepath.Join(r.repo, f), data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	shims := filepath.Join(root, "shims")
	stub := func(name, body string) {
		if err := fakes.WriteExec(filepath.Join(shims, name), "#!/bin/sh\n"+body); err != nil {
			t.Fatal(err)
		}
	}
	mustWriteFile(t, filepath.Join(shims, ".keep"), 0)
	stub("uname", `echo Linux`)
	stub("id", `case "$1" in -u) echo "$FAKE_UID";; -gn) echo testgroup;; *) [ "$1" = testuser ];; esac`)
	stub("whoami", `echo "$FAKE_WHOAMI"`)
	stub("systemctl", `echo "systemctl $*" >> "$LOG"; [ "$1" = status ] && exit 3; exit 0`)
	stub("go", `echo "go $* in $(pwd)" >> "$LOG"; printf fresh > ai-hub`)
	stub("chown", `echo "chown $*" >> "$LOG"`)
	stub("sudo", `echo "sudo $*" >> "$LOG"; if [ "$1" = -u ]; then shift 2; exec "$@"; fi; exit 0`)
	r.env = append(os.Environ(),
		"PATH="+shims+string(os.PathListSeparator)+os.Getenv("PATH"),
		"LOG="+r.log, "BIN_DIR="+r.bin, "CONF_DIR="+r.conf, "UNIT_DIR="+r.unit,
		"SERVICE_USER=", "SUDO_USER=", "FAKE_UID=0", "FAKE_WHOAMI=testuser",
	)
	return r
}

func (r *installerRig) run(t *testing.T, dir string, extraEnv ...string) (string, error) {
	t.Helper()
	return r.runScript(t, filepath.Join(r.repo, "install.sh"), dir, extraEnv...)
}

func (r *installerRig) runScript(t *testing.T, script, dir string, extraEnv ...string) (string, error) {
	t.Helper()
	return r.runArgs(t, []string{script}, dir, extraEnv...)
}

func (r *installerRig) runArgs(t *testing.T, args []string, dir string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", args...)
	cmd.Dir = dir
	cmd.Env = append(append([]string(nil), r.env...), extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r *installerRig) calls() string {
	b, _ := os.ReadFile(r.log)
	return string(b)
}

// TestInstallerFreshInstall: a fresh install starts the service at once. It
// no longer copies example.config.yaml (whose models would start a 24B
// download): AI Hub writes a starter config with no models on its first
// start, into the folder the service user owns, and the page asks for the
// admin account. The binary is renamed into place, not cp'd over it.
func TestInstallerFreshInstall(t *testing.T) {
	r := newInstallerRig(t)
	out, err := r.run(t, r.repo, "SUDO_USER=testuser")
	if err != nil {
		t.Fatalf("installer failed: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(r.bin, "ai-hub")); string(b) != "fresh" {
		t.Errorf("installed binary = %q, want the fresh build", b)
	}
	if _, err := os.Stat(filepath.Join(r.bin, "ai-hub.new")); !os.IsNotExist(err) {
		t.Error("temporary ai-hub.new left behind")
	}
	if _, err := os.Stat(filepath.Join(r.conf, "config.yaml")); !os.IsNotExist(err) {
		t.Errorf("the installer wrote a config; AI Hub makes its own: %v", err)
	}
	unit, _ := os.ReadFile(filepath.Join(r.unit, "ai-hub.service"))
	if !strings.Contains(string(unit), "User=testuser") || !strings.Contains(string(unit), "Group=testgroup") {
		t.Errorf("unit file user/group not set:\n%s", unit)
	}
	calls := r.calls()
	if !strings.Contains(calls, "sudo -u testuser") {
		t.Errorf("build did not run as the invoking user:\n%s", calls)
	}
	if !strings.Contains(calls, "chown testuser:testgroup "+r.conf) {
		t.Errorf("the config folder isn't the service user's, so AI Hub can't write its config:\n%s", calls)
	}
	if !strings.Contains(calls, "systemctl enable ai-hub") || !strings.Contains(calls, "systemctl restart ai-hub") {
		t.Errorf("service not enabled and started:\n%s", calls)
	}
	if !strings.Contains(out, "create the admin account") {
		t.Errorf("no word about the admin account:\n%s", out)
	}
}

// TestInstallerUninstallLinux: --uninstall stops the service and removes it
// and the binary, but keeps the config and chats.
func TestInstallerUninstallLinux(t *testing.T) {
	r := newInstallerRig(t)
	if out, err := r.run(t, r.repo, "SUDO_USER=testuser"); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	mustWriteFile(t, filepath.Join(r.conf, "chats.db"), 0)
	script := filepath.Join(r.repo, "install.sh")
	// As yourself it re-runs under sudo (the stub only records that)...
	if out, err := r.runArgs(t, []string{script, "--uninstall"}, r.repo, "FAKE_UID=1000"); err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	if !strings.Contains(r.calls(), "sudo bash "+script+" --uninstall") {
		t.Errorf("didn't re-run as root:\n%s", r.calls())
	}
	// ...where it stops and removes the service.
	if out, err := r.runArgs(t, []string{script, "--uninstall"}, r.repo, "FAKE_UID=0"); err != nil {
		t.Fatalf("uninstall as root: %v\n%s", err, out)
	}
	if !strings.Contains(r.calls(), "systemctl disable --now ai-hub") {
		t.Errorf("service not stopped:\n%s", r.calls())
	}
	for _, gone := range []string{filepath.Join(r.unit, "ai-hub.service"), filepath.Join(r.bin, "ai-hub")} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s is still there: %v", gone, err)
		}
	}
	if _, err := os.Stat(filepath.Join(r.conf, "chats.db")); err != nil {
		t.Errorf("uninstall removed the chats: %v", err)
	}
}

// TestInstallerUpgradeRebuildsAndRestarts (P2): a re-run after `git pull`
// reinstalled the stale binary (it only built when none existed), and a failing
// `systemctl status` aborted the script under set -e.
func TestInstallerUpgradeRebuildsAndRestarts(t *testing.T) {
	r := newInstallerRig(t)
	mustWriteFile(t, filepath.Join(r.conf, "config.yaml"), 1)
	if err := os.WriteFile(filepath.Join(r.repo, "ai-hub"), []byte("stale"), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := r.run(t, r.repo, "SUDO_USER=testuser")
	if err != nil {
		t.Fatalf("installer failed: %v\n%s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(r.bin, "ai-hub")); string(b) != "fresh" {
		t.Errorf("installed binary = %q, want a rebuild", b)
	}
	if !strings.Contains(r.calls(), "systemctl restart ai-hub") {
		t.Errorf("existing install not restarted:\n%s", r.calls())
	}
}

// TestInstallerRefusesRoot (P2): from a root shell (no SUDO_USER) the service
// was silently installed as root.
func TestInstallerRefusesRoot(t *testing.T) {
	r := newInstallerRig(t)
	out, err := r.run(t, r.repo, "FAKE_WHOAMI=root")
	if err == nil || !strings.Contains(out, "refusing to install the service as root") {
		t.Fatalf("installer did not refuse root: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(r.bin, "ai-hub")); !os.IsNotExist(err) {
		t.Error("binary installed despite refusing")
	}
	if out, err := r.run(t, r.repo, "FAKE_WHOAMI=root", "SERVICE_USER=testuser"); err != nil {
		t.Fatalf("SERVICE_USER override failed: %v\n%s", err, out)
	}
}

// TestInstallerReexecUsesAbsolutePath (P2): `exec sudo "$0"` failed for
// `bash install.sh` ($0 has no slash) and after the build step's cd.
func TestInstallerReexecUsesAbsolutePath(t *testing.T) {
	for name, invoke := range map[string]func(r *installerRig) (script, dir string){
		"bash install.sh":        func(r *installerRig) (string, string) { return "install.sh", r.repo },
		"bash ./repo/install.sh": func(r *installerRig) (string, string) { return "./repo/install.sh", filepath.Dir(r.repo) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newInstallerRig(t)
			script, dir := invoke(r)
			if out, err := r.runScript(t, script, dir, "FAKE_UID=1000"); err != nil {
				t.Fatalf("installer failed: %v\n%s", err, out)
			}
			want := "sudo bash " + filepath.Join(r.repo, "install.sh") + " --built"
			if !strings.Contains(r.calls(), want) {
				t.Fatalf("re-exec:\n%s\nwant %q", r.calls(), want)
			}
			if !strings.Contains(r.calls(), "go build -o ai-hub ./cmd/ai-hub in "+r.repo) {
				t.Errorf("build did not run in the repo:\n%s", r.calls())
			}
		})
	}
}

// TestInstallerSaysHowToGetLlamaServer: a first install on Linux without
// llama-server anywhere AI Hub looks says how to get it; with one, it says
// nothing about it.
func TestInstallerSaysHowToGetLlamaServer(t *testing.T) {
	r := newInstallerRig(t)
	// Only the stubs and the system's own folders: not this machine's
	// llama-server.
	path := "PATH=" + filepath.Join(filepath.Dir(r.bin), "shims") + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
	out, err := r.run(t, r.repo, "SUDO_USER=testuser", path, "LLAMA_PLACES=")
	if err != nil {
		t.Fatalf("installer failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "llama-server wasn't found") || !strings.Contains(out, "github.com/ggml-org/llama.cpp/releases") || !strings.Contains(out, "cmake") {
		t.Errorf("no word on getting llama-server:\n%s", out)
	}

	r = newInstallerRig(t)
	built := filepath.Join(t.TempDir(), "llama-server")
	if err := fakes.WriteExec(built, "#!/bin/sh\n"); err != nil {
		t.Fatal(err)
	}
	path = "PATH=" + filepath.Join(filepath.Dir(r.bin), "shims") + string(os.PathListSeparator) + "/usr/bin" + string(os.PathListSeparator) + "/bin"
	out, err = r.run(t, r.repo, "SUDO_USER=testuser", path, "LLAMA_PLACES=/nowhere/llama-server "+built)
	if err != nil || strings.Contains(out, "llama-server wasn't found") {
		t.Errorf("found, yet (%v):\n%s", err, out)
	}
}

// TestInstallerStampsReleaseTag: in a git checkout with a release tag, the
// build stamps that tag as the version (the update check compares it);
// without a tag, outside a checkout, or with a tag that isn't vX.Y.Z, it
// builds as before and the version stays "dev". Both build paths: as the
// invoking user through sudo, and directly.
func TestInstallerStampsReleaseTag(t *testing.T) {
	stamped := "go build -ldflags -X github.com/tokenetic-ai/ai-hub/internal/app.Version=v0.2.0 -o ai-hub ./cmd/ai-hub in "
	plain := "go build -o ai-hub ./cmd/ai-hub in "
	for _, tc := range []struct {
		name, tag, sudoUser string
		checkout            bool
		want                string
	}{
		{"tag through sudo", "v0.2.0", "testuser", true, stamped},
		{"tag directly", "v0.2.0", "", true, stamped},
		{"no tag", "", "testuser", true, plain},
		{"not a release tag", "v1-beta", "testuser", true, plain},
		{"not a checkout", "v0.2.0", "testuser", false, plain},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newInstallerRig(t)
			if tc.checkout {
				mustWriteFile(t, filepath.Join(r.repo, ".git", "HEAD"), 0)
			}
			git := `echo "git $*" >> "$LOG"; [ -n "$FAKE_TAG" ] || exit 128; echo "$FAKE_TAG"`
			if err := fakes.WriteExec(filepath.Join(filepath.Dir(r.bin), "shims", "git"), "#!/bin/sh\n"+git); err != nil {
				t.Fatal(err)
			}
			out, err := r.run(t, r.repo, "SUDO_USER="+tc.sudoUser, "FAKE_TAG="+tc.tag)
			if err != nil {
				t.Fatalf("installer failed: %v\n%s", err, out)
			}
			if calls := r.calls(); !strings.Contains(calls, tc.want+r.repo) {
				t.Errorf("want %q in:\n%s", tc.want+r.repo, calls)
			}
			if !tc.checkout && strings.Contains(r.calls(), "git ") {
				t.Error("ran git outside a checkout (a Mac without the developer tools would pop up an installer)")
			}
		})
	}
}
