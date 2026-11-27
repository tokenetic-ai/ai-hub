package app

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func TestOnDemandSettingsAPI(t *testing.T) {
	ws, cfg := newTestServer(t)
	cfg.OnDemand = config.DefaultOnDemand()
	var s config.Settings
	json.Unmarshal(doJSON(t, ws, "GET", "/api/settings", nil).Body.Bytes(), &s)
	if od := s.OnDemand; od == nil || *od.Enabled || *od.IdleUnload != "30m0s" || *od.LoadTimeout != "10m0s" || *od.KeepMin != "1m0s" || *od.MaxWaiting != 64 {
		t.Fatalf("GET: %+v", s.OnDemand)
	}
	// Only what is sent changes.
	if rr := doJSON(t, ws, "PUT", "/api/settings", map[string]any{"on_demand": map[string]any{"enabled": true, "idle_unload": "5m"}}); rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body)
	}
	want := config.DefaultOnDemand()
	want.Enabled, want.IdleUnload = true, config.Duration{Duration: 5 * time.Minute}
	if cfg.OnDemand != want {
		t.Errorf("after PUT: %+v", cfg.OnDemand)
	}
	b, _ := os.ReadFile(cfg.Path)
	if !strings.Contains(string(b), "on_demand:") || !strings.Contains(string(b), "idle_unload: 5m0s") {
		t.Errorf("not saved:\n%s", b)
	}
	// Other settings leave it alone.
	if rr := doJSON(t, ws, "PUT", "/api/settings", map[string]any{"vram_margin_mb": 2048}); rr.Code != http.StatusOK || cfg.OnDemand != want {
		t.Errorf("an unrelated PUT changed on_demand: %d %+v", rr.Code, cfg.OnDemand)
	}
	for _, bad := range []map[string]any{
		{"load_timeout": "1s"}, {"load_timeout": "0s"}, {"max_waiting": 0}, {"idle_unload": "soon"}, {"keep_min": "-1m"},
	} {
		if rr := doJSON(t, ws, "PUT", "/api/settings", map[string]any{"on_demand": bad}); rr.Code != http.StatusBadRequest {
			t.Errorf("%v: %d", bad, rr.Code)
		}
	}
	if cfg.OnDemand != want {
		t.Errorf("a rejected PUT changed on_demand: %+v", cfg.OnDemand)
	}
	// "never" and turning it off.
	if rr := doJSON(t, ws, "PUT", "/api/settings", map[string]any{"on_demand": map[string]any{"enabled": false, "idle_unload": "0s"}}); rr.Code != http.StatusOK ||
		cfg.OnDemand.Enabled || cfg.OnDemand.IdleUnload.Duration != 0 {
		t.Errorf("off and never: %d %+v", rr.Code, cfg.OnDemand)
	}
}

func TestInstanceEditorLoadFields(t *testing.T) {
	rig := newFakeRig(t, "healthy")
	ws := newFakeWebServer(t, rig)
	cfg := rig.cfg
	port := fakes.FreePort(t)
	ic := map[string]any{"name": "big", "model": "/dev/null", "port": port, "gpu_ids": []int{0}, "auto_start": true, "load": "on_demand", "idle_unload": "2h"}
	if rr := doJSON(t, ws, "POST", "/api/config/instances", ic); rr.Code != http.StatusOK {
		t.Fatalf("POST: %d %s", rr.Code, rr.Body)
	}
	got := cfg.GetInstances()[0]
	if got.Load != config.LoadOnDemand || got.AutoStart || got.IdleUnload == nil || got.IdleUnload.Duration != 2*time.Hour {
		t.Fatalf("stored: %+v", got)
	}
	if st := ws.Mgr.Get("big").State(); st != supervisor.StateStopped {
		t.Errorf("an on-request model must not start when added: %s", st)
	}
	// An older page sends auto_start but not load: load and idle_unload stay.
	old := map[string]any{"name": "big", "model": "/dev/null", "port": port, "gpu_ids": []int{0}, "auto_start": false}
	if rr := doJSON(t, ws, "PUT", "/api/config/instances/big", old); rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body)
	}
	if got := cfg.GetInstances()[0]; got.Load != config.LoadOnDemand || got.IdleUnload == nil {
		t.Errorf("an edit without load dropped it: %+v", got)
	}
	// ...unless it changes auto_start, which then decides.
	old["auto_start"] = true
	old["load"] = nil
	delete(old, "load")
	if rr := doJSON(t, ws, "PUT", "/api/config/instances/big", old); rr.Code != http.StatusOK {
		t.Fatalf("PUT: %d %s", rr.Code, rr.Body)
	}
	if got := cfg.GetInstances()[0]; got.Load != "" || !got.AutoStart || got.LoadModeOrDefault() != config.LoadAlways {
		t.Errorf("auto_start turned on: %+v", got)
	}
	ws.Mgr.StopInstance("big")
	bad := map[string]any{"name": "x", "model": "/dev/null", "port": fakes.FreePort(t), "gpu_ids": []int{0}, "load": "lazy"}
	if rr := doJSON(t, ws, "POST", "/api/config/instances", bad); rr.Code != http.StatusBadRequest {
		t.Errorf("a bad load: %d", rr.Code)
	}
	var list []supervisor.InstanceStatus
	json.Unmarshal(doJSON(t, ws, "GET", "/api/instances", nil).Body.Bytes(), &list)
	if len(list) != 1 || list[0].Load != config.LoadAlways {
		t.Errorf("status load: %+v", list)
	}
}
