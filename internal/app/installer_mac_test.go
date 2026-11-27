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

// macInstallerRig runs install.sh's macOS side from a scratch copy of the repo with
// stub uname/id/go/launchctl/curl/open, installing into temp folders whose
// names have spaces, like ~/Library/Application Support/AI Hub.
type macInstallerRig struct {
	repo, app, agents, logs, log string
	env                          []string
}

func newMacInstallerRig(t *testing.T) *macInstallerRig {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	r := &macInstallerRig{
		repo: filepath.Join(root, "repo"), app: filepath.Join(root, "Application Support", "AI Hub"),
		agents: filepath.Join(root, "LaunchAgents"), logs: filepath.Join(root, "Logs", "AI Hub"),
		log: filepath.Join(root, "calls.log"),
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	mustWriteFile(t, filepath.Join(r.repo, "install.sh"), 0)
	if err := os.WriteFile(filepath.Join(r.repo, "install.sh"), data, 0o755); err != nil {
		t.Fatal(err)
	}
	shims := filepath.Join(root, "shims")
	stub := func(name, body string) {
		if err := fakes.WriteExec(filepath.Join(shims, name), "#!/bin/sh\n"+body); err != nil {
			t.Fatal(err)
		}
	}
	mustWriteFile(t, filepath.Join(shims, ".keep"), 0)
	stub("uname", `echo "$FAKE_OS"`)
	stub("id", `[ "$1" = -u ] && echo "$FAKE_UID"`)
	stub("go", `echo "go $* in $(pwd)" >> "$LOG"; printf fresh > ai-hub`)
	stub("launchctl", `echo "launchctl $*" >> "$LOG"; [ "$1" = print ] && exit 113; exit 0`)
	stub("curl", `echo "curl $*" >> "$LOG"; exit "$FAKE_CURL"`)
	stub("open", `echo "open $*" >> "$LOG"`)
	stub("sleep", `exit 0`)
	r.env = append(os.Environ(),
		"PATH="+shims+string(os.PathListSeparator)+os.Getenv("PATH"),
		"LOG="+r.log, "APP_DIR="+r.app, "AGENTS_DIR="+r.agents, "LOG_DIR="+r.logs,
		"FAKE_OS=Darwin", "FAKE_UID=501", "FAKE_CURL=0", "WAIT_SECONDS=1", "NO_OPEN=",
	)
	return r
}

func (r *macInstallerRig) run(t *testing.T, args []string, extraEnv ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(r.repo, "install.sh")}, args...)...)
	cmd.Dir = r.repo
	cmd.Env = append(append([]string(nil), r.env...), extraEnv...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func (r *macInstallerRig) calls() string {
	b, _ := os.ReadFile(r.log)
	return string(b)
}

func TestMacInstallerInstallsALoginItem(t *testing.T) {
	r := newMacInstallerRig(t)
	out, err := r.run(t, nil)
	if err != nil {
		t.Fatalf("installer failed: %v\n%s", err, out)
	}
	if b, err := os.ReadFile(filepath.Join(r.app, "ai-hub")); err != nil || string(b) != "fresh" {
		t.Fatalf("binary: %q %v", b, err)
	}
	if st, _ := os.Stat(filepath.Join(r.app, "ai-hub")); st == nil || st.Mode().Perm()&0o111 == 0 {
		t.Error("the installed binary isn't executable")
	}
	plist := filepath.Join(r.agents, "ai.tokenetic.ai-hub.plist")
	b, err := os.ReadFile(plist)
	if err != nil {
		t.Fatal(err)
	}
	p := string(b)
	for _, want := range []string{
		"<string>ai.tokenetic.ai-hub</string>",
		"<string>" + filepath.Join(r.app, "ai-hub") + "</string>",
		"<string>-config</string>",
		"<string>" + filepath.Join(r.app, "config.yaml") + "</string>",
		"<key>RunAtLoad</key>\n    <true/>",
		"/opt/homebrew/bin:",
		"<string>" + filepath.Join(r.logs, "ai-hub.log") + "</string>",
	} {
		if !strings.Contains(p, want) {
			t.Errorf("plist lacks %q:\n%s", want, p)
		}
	}
	if plutil, err := exec.LookPath("plutil"); err == nil {
		if out, err := exec.Command(plutil, "-lint", plist).CombinedOutput(); err != nil {
			t.Errorf("plutil: %v %s", err, out)
		}
	}
	calls := r.calls()
	for _, want := range []string{
		"go build -o ai-hub ./cmd/ai-hub in " + r.repo,
		"launchctl bootout gui/501/ai.tokenetic.ai-hub",
		"launchctl enable gui/501/ai.tokenetic.ai-hub",
		"launchctl bootstrap gui/501 " + plist,
		"curl -sf http://localhost:8080/health",
		"open http://localhost:8080/",
	} {
		if !strings.Contains(calls, want) {
			t.Errorf("missing call %q in:\n%s", want, calls)
		}
	}
	if strings.Index(calls, "launchctl enable") > strings.Index(calls, "launchctl bootstrap") {
		t.Error("bootstrap before enable fails for a disabled login item")
	}
}

func TestMacInstallerUsesTheConfiguredPort(t *testing.T) {
	r := newMacInstallerRig(t)
	if err := os.MkdirAll(r.app, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(r.app, "config.yaml"), []byte("server_bin: x\nmanager_port: 8181   # the page\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := r.run(t, nil, "NO_OPEN=1"); err != nil {
		t.Fatalf("installer failed: %v\n%s", err, out)
	}
	calls := r.calls()
	if !strings.Contains(calls, "curl -sf http://localhost:8181/health") {
		t.Errorf("health check on the wrong port:\n%s", calls)
	}
	if strings.Contains(calls, "open ") {
		t.Errorf("NO_OPEN still opened the page:\n%s", calls)
	}
}

func TestMacInstallerUninstallKeepsData(t *testing.T) {
	r := newMacInstallerRig(t)
	if out, err := r.run(t, nil); err != nil {
		t.Fatalf("install: %v\n%s", err, out)
	}
	mustWriteFile(t, filepath.Join(r.app, "chats.db"), 0)
	out, err := r.run(t, []string{"--uninstall"})
	if err != nil {
		t.Fatalf("uninstall: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(r.agents, "ai.tokenetic.ai-hub.plist")); !os.IsNotExist(err) {
		t.Errorf("the login item is still there: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.app, "chats.db")); err != nil {
		t.Errorf("uninstall removed the chats: %v", err)
	}
	if _, err := os.Stat(filepath.Join(r.app, "ai-hub")); !os.IsNotExist(err) {
		t.Errorf("uninstall left the program: %v", err)
	}
}

func TestInstallerRefusesRootOnMacAndOtherSystems(t *testing.T) {
	r := newMacInstallerRig(t)
	if out, err := r.run(t, nil, "FAKE_UID=0"); err == nil || !strings.Contains(out, "without sudo") {
		t.Errorf("as root: %v %s", err, out)
	}
	if out, err := r.run(t, nil, "FAKE_OS=FreeBSD"); err == nil || !strings.Contains(out, "supports macOS and Linux") {
		t.Errorf("on FreeBSD: %v %s", err, out)
	}
	if _, err := os.Stat(filepath.Join(r.agents, "ai.tokenetic.ai-hub.plist")); !os.IsNotExist(err) {
		t.Error("a refused run still wrote the login item")
	}
}

func TestMacInstallerSaysWhenItDoesntAnswer(t *testing.T) {
	r := newMacInstallerRig(t)
	out, err := r.run(t, nil, "FAKE_CURL=7")
	if err != nil {
		t.Fatalf("installer failed: %v\n%s", err, out)
	}
	if !strings.Contains(out, "doesn't answer") || strings.Contains(r.calls(), "open ") {
		t.Errorf("no warning, or opened a page that isn't there:\n%s\n%s", out, r.calls())
	}
}
