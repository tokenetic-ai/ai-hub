package supervisor

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/procgroup"
)

// imageInst is an image model of the given preset whose sd-server is up.
func imageInst(t *testing.T, preset string, up *httptest.Server) *Instance {
	t.Helper()
	cfg := newTestConfig(t)
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, Model: preset, Port: portOf(t, up.URL)}
	return NewInstance(cfg.ImageGeneration.Entries()[0].InstanceConf(), cfg)
}

// TestImageGenWarmsUpANewerServer: an sd-server that loads the model for the
// first picture says "configured" at once. It makes one tiny picture first,
// and only then counts as ready.
func TestImageGenWarmsUpANewerServer(t *testing.T) {
	sd := fakes.NewFakeSD()
	sd.State = "configured"
	up := httptest.NewServer(sd)
	t.Cleanup(up.Close)
	inst := imageInst(t, "qwen-image-2.1-turbo", up)
	ctx := context.Background()
	checks := 0
	for !inst.CheckHealth(ctx) {
		if checks++; checks > 10 {
			t.Fatal("still not ready after the warm-up picture")
		}
	}
	// The fake job: queued, two steps, done; the first check sends it.
	if checks != 4 {
		t.Errorf("ready after %d failed checks, want 4", checks)
	}
	bodies, _ := sd.Snapshot()
	if len(bodies) != 1 {
		t.Fatalf("%d warm-up pictures, want 1", len(bodies))
	}
	b := bodies[0]
	sample, _ := b["sample_params"].(map[string]any)
	if b["width"] != 256.0 || b["height"] != 256.0 || b["preview"] != "none" || b["batch_count"] != 1.0 ||
		sample["sample_steps"] != 1.0 || fmt.Sprint(sample["custom_sigmas"]) != "[1 0]" {
		t.Errorf("warm-up picture: %v", b)
	}
	for range 3 {
		if !inst.CheckHealth(ctx) {
			t.Error("a warmed-up model counted as unhealthy")
		}
	}
	if bodies, _ := sd.Snapshot(); len(bodies) != 1 {
		t.Errorf("warmed up %d times, want once", len(bodies))
	}

	// A new run warms up again.
	inst.Mu.Lock()
	inst.proc = &proc{host: "127.0.0.1", done: make(chan struct{})}
	inst.Mu.Unlock()
	if inst.CheckHealth(ctx) {
		t.Error("a new run counted as ready before its warm-up")
	}
	if bodies, _ := sd.Snapshot(); len(bodies) != 2 {
		t.Errorf("the new run sent %d pictures in all, want 2", len(bodies))
	}
}

// TestImageGenWarmUpWithoutSigmas: a preset without its own schedule just
// asks for one step.
func TestImageGenWarmUpWithoutSigmas(t *testing.T) {
	sd := fakes.NewFakeSD()
	sd.State = "configured"
	up := httptest.NewServer(sd)
	t.Cleanup(up.Close)
	inst := imageInst(t, "flux2-klein-4b", up)
	inst.CheckHealth(context.Background())
	bodies, _ := sd.Snapshot()
	if len(bodies) != 1 {
		t.Fatalf("%d warm-up pictures, want 1", len(bodies))
	}
	if s := bodies[0]["sample_params"]; fmt.Sprint(s) != "map[sample_steps:1]" {
		t.Errorf("sample_params: %v", s)
	}
}

// TestImageGenRefusedWarmUpStillStarts: a build that refuses the warm-up
// picture's fields starts anyway, loading the model on the first picture;
// one that is busy is asked again.
func TestImageGenRefusedWarmUpStillStarts(t *testing.T) {
	var sent atomic.Int32
	var code atomic.Int32
	code.Store(http.StatusServiceUnavailable)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sdcpp/v1/models/status":
			fmt.Fprint(w, `{"state":"configured"}`)
		case "/sdcpp/v1/img_gen":
			sent.Add(1)
			w.WriteHeader(int(code.Load()))
			fmt.Fprint(w, `{"error":"invalid generation parameters"}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(up.Close)
	inst := imageInst(t, "", up)
	ctx := context.Background()
	if inst.CheckHealth(ctx) || inst.CheckHealth(ctx) {
		t.Error("a model whose warm-up couldn't be sent counted as ready")
	}
	code.Store(http.StatusBadRequest)
	if !inst.CheckHealth(ctx) || !inst.CheckHealth(ctx) {
		t.Error("a refused warm-up kept the model from starting")
	}
	if n := sent.Load(); n != 3 {
		t.Errorf("sent %d warm-ups, want 3 (two while busy, one refused)", n)
	}
}

// TestImageGenFailedWarmUpEndsTheRun: a warm-up the model can't make (it
// couldn't load) ends the run with sd-server's reason, like a load that
// fails at start, instead of leaving it starting for ever.
func TestImageGenFailedWarmUpEndsTheRun(t *testing.T) {
	sd := fakes.NewFakeSD()
	sd.State, sd.Outcome = "configured", "failed"
	up := httptest.NewServer(sd)
	t.Cleanup(up.Close)
	inst := imageInst(t, "", up)
	cmd := exec.Command("sleep", "30")
	procgroup.SetProcAttrs(cmd)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan struct{})
	go func() { _ = cmd.Wait(); close(exited) }()
	t.Cleanup(func() { procgroup.KillGroup(cmd.Process); <-exited })
	inst.Mu.Lock()
	inst.proc = &proc{cmd: cmd, host: "127.0.0.1", done: make(chan struct{})}
	inst.Mu.Unlock()
	for range 5 {
		if inst.CheckHealth(context.Background()) {
			t.Fatal("a failed warm-up counted as ready")
		}
	}
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("the run wasn't ended")
	}
	if st := inst.Status(); st.LastError != "couldn't load the model: out of memory" {
		t.Errorf("last error %q", st.LastError)
	}
}

// startImageModel starts the default image model on the fake sd-server with
// these extra arguments, its files in place.
func startImageModel(t *testing.T, extra ...string) (*Manager, *Instance) {
	t.Helper()
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	old := StartingPollInterval
	StartingPollInterval = 30 * time.Millisecond
	t.Cleanup(func() { StartingPollInterval = old })
	cfg := newTestConfig(t)
	cfg.GPUBackend = "metal"
	cfg.HealthCheckTimeout = config.Duration{Duration: time.Second}
	cfg.RestartDelay = config.Duration{Duration: 50 * time.Millisecond}
	cfg.ImageGeneration = config.ImageGenConf{Enabled: true, ServerBin: fakes.FakeServerBin(t), Port: fakes.FreePort(t), ExtraArgs: extra}
	_, p, _ := config.PresetByKey("")
	for i, f := range p.Files {
		rev := f.Rev
		if i == 2 {
			rev = "main"
		}
		placeFile(t, f, rev, f.Size)
	}
	m := NewManager(cfg)
	t.Cleanup(m.Shutdown)
	if err := m.StartInstance(config.ImageGenName); err != nil {
		t.Fatal(err)
	}
	return m, m.Get(config.ImageGenName)
}

func TestImageGenStartsOnANewerServer(t *testing.T) {
	_, inst := startImageModel(t, "--fake-sd-state", "configured")
	fakes.WaitFor(t, 10*time.Second, "the image model running", func() bool { return inst.State() == StateRunning })
}

func TestImageGenOutOfMemoryInTheWarmUpIsNotRetried(t *testing.T) {
	m, inst := startImageModel(t, "--fake-sd-state", "configured", "--fake-sd-outcome", "failed")
	fakes.WaitFor(t, 10*time.Second, "the supervisor to give up", func() bool {
		return inst.State() == StateCrashed && !m.IsSupervised(config.ImageGenName)
	})
	st := inst.Status()
	if !st.OutOfMemory || !strings.HasPrefix(st.LastError, "out of VRAM") || st.RestartCount != 0 {
		t.Errorf("status: oom %v, restarts %d, error %q", st.OutOfMemory, st.RestartCount, st.LastError)
	}
}
