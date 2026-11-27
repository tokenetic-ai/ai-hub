package funnel

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

func TestClientIPTrustsForwardedOnlyFromFunnel(t *testing.T) {
	for _, c := range []struct {
		remote string
		funnel bool
		want   string
	}{
		{"127.0.0.1:5000", true, "203.0.113.5"},
		{"[::1]:5000", true, "203.0.113.5"},
		{"127.0.0.1:5000", false, "127.0.0.1"},
		{"192.168.1.20:5000", true, "192.168.1.20"},
	} {
		r := httptest.NewRequest("GET", "/v1/models", nil)
		r.RemoteAddr = c.remote
		r.Header.Set("X-Forwarded-For", "10.9.9.9, 203.0.113.5")
		if c.funnel {
			r.Header.Set(FunnelHeader, "?1")
		}
		if got := ClientIP(r); got != c.want {
			t.Errorf("%s funnel=%v: %s, want %s", c.remote, c.funnel, got, c.want)
		}
	}
}

func TestFunnelRunsAndStopsTheCLI(t *testing.T) {
	rig := newFunnelRig(t, "ok", 0)
	rig.f.Start()
	st := rig.waitState(t, FunnelOn)
	if st.URL != "https://"+fakes.FakeTailnetHost+"/v1" || st.Port != 443 {
		t.Errorf("status: %+v", st)
	}
	if runs := rig.runs(); len(runs) != 1 || runs[0] != "funnel_--https=443_--set-path_/v1_http://127.0.0.1:8099/v1" {
		t.Errorf("command: %q", runs)
	}
	rig.f.Close()
	if !rig.stopped() {
		t.Error("closing must stop the CLI (that takes /v1 off the internet)")
	}
}

func TestFunnelWaitsForAKey(t *testing.T) {
	rig := newFunnelRig(t, "ok", 8443)
	rig.keys.Store(false)
	rig.f.Start()
	rig.waitState(t, FunnelNoKey)
	time.Sleep(100 * time.Millisecond)
	if len(rig.runs()) != 0 {
		t.Fatal("tailscale ran without a key")
	}
	rig.keys.Store(true)
	st := rig.waitState(t, FunnelOn)
	if !strings.HasSuffix(rig.runs()[0], "--https=8443_--set-path_/v1_http://127.0.0.1:8099/v1") {
		t.Errorf("command: %q", rig.runs())
	}
	_ = st
	rig.keys.Store(false)
	rig.waitState(t, FunnelNoKey)
	fakes.WaitFor(t, 3*time.Second, "CLI stopped", rig.stopped)
}

func TestFunnelReportsWhatTheCLISays(t *testing.T) {
	t.Run("approval", func(t *testing.T) {
		rig := newFunnelRig(t, "approval", 0)
		rig.f.Start()
		if st := rig.waitState(t, FunnelApproval); st.ApproveURL != "https://login.tailscale.com/f/funnel?node=fakeNode" {
			t.Errorf("%+v", st)
		}
	})
	t.Run("denied", func(t *testing.T) {
		rig := newFunnelRig(t, "denied", 0)
		rig.f.Start()
		st := rig.waitState(t, FunnelError)
		if !strings.Contains(st.Error, "Access denied") || !strings.Contains(st.Error, "sudo tailscale set --operator=") {
			t.Errorf("%+v", st)
		}
	})
	t.Run("quiet", func(t *testing.T) {
		rig := newFunnelRig(t, "quiet", 10000)
		rig.f.Start()
		if st := rig.waitState(t, FunnelOn); st.URL != "https://"+fakes.FakeTailnetHost+":10000/v1" {
			t.Errorf("%+v", st)
		}
	})
	t.Run("killed", func(t *testing.T) {
		rig := newFunnelRig(t, "ok", 0)
		rig.f.Start()
		rig.waitState(t, FunnelOn)
		b, err := os.ReadFile(filepath.Join(rig.dir, "pid"))
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		if err != nil || pid <= 0 {
			t.Fatalf("pid file: %v %q", err, b)
		}
		_ = syscall.Kill(pid, syscall.SIGKILL)
		st := rig.waitState(t, FunnelError)
		if !strings.Contains(st.Error, "killed") || strings.Contains(st.Error, "Ctrl+C") {
			t.Errorf("why it stopped: %+v", st)
		}
		rig.waitState(t, FunnelOn)
	})
	t.Run("crash", func(t *testing.T) {
		rig := newFunnelRig(t, "crash", 0)
		rig.f.Start()
		if st := rig.waitState(t, FunnelError); !strings.Contains(st.Error, "boom") {
			t.Errorf("%+v", st)
		}
		fakes.WaitFor(t, 3*time.Second, "a retry", func() bool { return len(rig.runs()) >= 2 })
	})
	t.Run("missing", func(t *testing.T) {
		rig := newFunnelRig(t, "ok", 0)
		rig.f.bin = filepath.Join(t.TempDir(), "no-tailscale")
		rig.f.Start()
		if st := rig.waitState(t, FunnelError); !strings.Contains(st.Error, "no-tailscale") {
			t.Errorf("%+v", st)
		}
	})
}
