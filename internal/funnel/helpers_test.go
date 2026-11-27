package funnel

import (
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// funnelRig runs the funnel supervisor against the fake tailscale.
type funnelRig struct {
	f    *Funnel
	dir  string
	keys atomic.Bool
}

func newFunnelRig(t *testing.T, mode string, port int) *funnelRig {
	t.Helper()
	for _, v := range []struct {
		p *time.Duration
		d time.Duration
	}{{&FunnelKeyPoll, 30 * time.Millisecond}, {&FunnelConfirmAfter, 300 * time.Millisecond}, {&FunnelRetryFirst, 50 * time.Millisecond}, {&FunnelRetryMax, 100 * time.Millisecond}, {&FunnelStopWait, 2 * time.Second}} {
		old := *v.p
		*v.p = v.d
		t.Cleanup(func() { *v.p = old })
	}
	rig := &funnelRig{dir: t.TempDir()}
	t.Setenv(fakes.FakeTailscaleMode, mode)
	t.Setenv(fakes.FakeTailscaleDir, rig.dir)
	rig.keys.Store(true)
	rig.f = NewFunnel(config.PublicAPIConf{TailscaleFunnel: true, TailscaleBin: os.Args[0], HTTPSPort: port}, 8099, rig.keys.Load)
	t.Cleanup(rig.f.Close)
	return rig
}

func (rig *funnelRig) runs() []string {
	b, _ := os.ReadFile(filepath.Join(rig.dir, "args"))
	return strings.Fields(strings.ReplaceAll(strings.TrimSpace(string(b)), " ", "_"))
}

func (rig *funnelRig) stopped() bool {
	_, err := os.Stat(filepath.Join(rig.dir, "stopped"))
	return err == nil
}

func (rig *funnelRig) waitState(t *testing.T, state string) *FunnelStatus {
	t.Helper()
	var st *FunnelStatus
	fakes.WaitFor(t, 5*time.Second, "funnel state "+state, func() bool { st = rig.f.Status(); return st.State == state })
	return st
}
