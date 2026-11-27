package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// shortVRAMTimes makes recording and the starting poll fast.
func shortVRAMTimes(t *testing.T) {
	t.Helper()
	oldDelay, oldEvery, oldFor, oldPoll := supervisor.VramRecordDelay, supervisor.VramRecordEvery, supervisor.VramRecordFor, supervisor.StartingPollInterval
	supervisor.VramRecordDelay, supervisor.VramRecordEvery, supervisor.VramRecordFor, supervisor.StartingPollInterval = 30*time.Millisecond, 30*time.Millisecond, 300*time.Millisecond, 30*time.Millisecond
	t.Cleanup(func() {
		supervisor.VramRecordDelay, supervisor.VramRecordEvery, supervisor.VramRecordFor, supervisor.StartingPollInterval = oldDelay, oldEvery, oldFor, oldPoll
	})
}

// newVRAMWeb is a web server on gpu_backend rocm: rocm-smi faked (two
// 32 GB cards, usedMB on card 0), a fake KFD tree the fake servers write
// themselves into, and instances made by mk from that tree's path.
func newVRAMWeb(t *testing.T, usedMB int64, mk func(kfd string) []config.InstanceConf) (*WebServer, string) {
	t.Helper()
	root := t.TempDir()
	if err := writeKFDTopology(root, []kfdNode{{0, 0}, {1001, 0x03}, {1002, 0x23}}); err != nil {
		t.Fatal(err)
	}
	stubKFD(t, root, nil)
	smi := `{"card0": {"Card Series": "MI50", "PCI Bus": "0000:03:00.0", "VRAM Total Memory (B)": "34342961152", "VRAM Total Used Memory (B)": "%d"},
	         "card1": {"Card Series": "MI50", "PCI Bus": "0000:23:00.0", "VRAM Total Memory (B)": "34342961152", "VRAM Total Used Memory (B)": "0"}}`
	stubGPUTools(t, map[string]bool{"rocm-smi": true}, func(string, ...string) ([]byte, error) {
		return []byte(fmt.Sprintf(smi, usedMB<<20)), nil
	})
	resetHIPCache(t)
	gpu.RunRocminfo = func(context.Context) ([]byte, error) { return nil, errors.New("no rocminfo") }
	rig := newFakeRig(t, "healthy")
	rig.cfg.GPUBackend, rig.cfg.VRAMMarginMB = "rocm", 1024
	for _, ic := range mk(root) {
		ic.Port = fakes.FreePort(t)
		rig.cfg.Instances = append(rig.cfg.Instances, ic)
	}
	return newFakeWebServer(t, rig), root
}

func fakeInst(name string, gpus []int, extra ...string) config.InstanceConf {
	return config.InstanceConf{Name: name, Model: "/dev/null", GPUIDs: gpus, ExtraArgs: &extra}
}

func instanceStatuses(t *testing.T, ws *WebServer) map[string]supervisor.InstanceStatus {
	t.Helper()
	rr := doJSON(t, ws, "GET", "/api/instances", nil)
	var list []supervisor.InstanceStatus
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatalf("%s: %v", rr.Body, err)
	}
	out := map[string]supervisor.InstanceStatus{}
	for _, s := range list {
		out[s.Name] = s
	}
	return out
}

func TestVRAMStatusRecordAndAPI(t *testing.T) {
	shortVRAMTimes(t)
	ws, kfd := newVRAMWeb(t, 0, func(kfd string) []config.InstanceConf {
		return []config.InstanceConf{fakeInst("q", []int{1}, "--fake-mem", "model=6000,ctx=1000,compute=500", "--fake-kfd", kfd)}
	})
	// Stopped: an estimate starts in the background and shows up.
	fakes.WaitFor(t, 10*time.Second, "an estimate", func() bool {
		v := instanceStatuses(t, ws)["q"].VRAM
		return v != nil && v.Source == supervisor.SrcEstimate
	})
	v := instanceStatuses(t, ws)["q"].VRAM
	if v.Need[1] != 7500 || v.Breakdown[1].Context != 1000 || v.Fits == nil || !*v.Fits || v.Free[1] != 32752 || v.MarginMB != 1024 {
		t.Fatalf("stopped q: %+v", v)
	}

	if rr := doJSON(t, ws, "POST", "/api/instances/q/start", nil); rr.Code != http.StatusOK {
		t.Fatalf("start: %d %s", rr.Code, rr.Body)
	}
	inst := ws.Mgr.Get("q")
	fakes.WaitFor(t, 5*time.Second, "q running", func() bool { return inst.State() == supervisor.StateRunning })
	id := supervisor.Identify(inst.Conf, ws.Cfg)
	fakes.WaitFor(t, 5*time.Second, "the recorded run", func() bool { r, ok := ws.Mgr.Vram.Run(id.Hash); return ok && r.VRAM[1] == 7500 && r.Loads == 1 })
	r, _ := ws.Mgr.Vram.Run(id.Hash)
	if r.LoadMs <= 0 || r.LoadAvgMs != r.LoadMs || r.Estimate == nil {
		t.Errorf("run: %+v", r)
	}
	v = instanceStatuses(t, ws)["q"].VRAM
	if v.Used[1] != 7500 || v.Source != supervisor.SrcMeasured || v.Need[1] != 7500 || v.Fits != nil || v.LoadMs != r.LoadMs {
		t.Errorf("running q: %+v", v)
	}

	var gpus struct {
		GPUs []supervisor.GpuView `json:"gpus"`
	}
	json.Unmarshal(doJSON(t, ws, "GET", "/api/gpus", nil).Body.Bytes(), &gpus)
	if len(gpus.GPUs) != 2 || gpus.GPUs[1].VRAM == nil || len(gpus.GPUs[1].VRAM.Ours) != 1 || gpus.GPUs[1].VRAM.Ours[0] != (supervisor.GpuShare{Instance: "q", MB: 7500}) || gpus.GPUs[1].MemTotalMB != 32752 {
		t.Errorf("/api/gpus: %+v", gpus.GPUs)
	}

	rr := doJSON(t, ws, "POST", "/api/instances/q/measure", nil)
	var st supervisor.InstanceStatus
	if json.Unmarshal(rr.Body.Bytes(), &st); rr.Code != http.StatusOK || st.VRAM == nil || st.VRAM.Used[1] != 7500 {
		t.Errorf("measure: %d %s", rr.Code, rr.Body)
	}

	var dash dashResp
	json.Unmarshal(doJSON(t, ws, "GET", "/api/dashboard?range=1h", nil).Body.Bytes(), &dash)
	if len(dash.Models) != 1 || dash.Models[0].VRAMMB != 7500 || dash.Models[0].NeedMB != 7500 || dash.Models[0].VRAMSource != supervisor.SrcMeasured {
		t.Errorf("dashboard models: %+v", dash.Models)
	}

	if err := ws.Mgr.StopInstance("q"); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(filepath.Join(kfd, "proc")); len(ents) != 0 {
		t.Errorf("the fake left its KFD entry: %v", ents)
	}
	// Stopped again: the measured run is the estimate, and a re-measure
	// forgets it and asks llama-server again.
	if v := instanceStatuses(t, ws)["q"].VRAM; v.Source != supervisor.SrcMeasured || v.Fits == nil {
		t.Errorf("stopped after a run: %+v", v)
	}
	json.Unmarshal(doJSON(t, ws, "POST", "/api/instances/q/measure", nil).Body.Bytes(), &st)
	if st.VRAM == nil || st.VRAM.Source != supervisor.SrcEstimate || st.VRAM.Need[1] != 7500 {
		t.Errorf("re-measured: %+v", st.VRAM)
	}
}

func TestStartGuardAndBulkStart(t *testing.T) {
	ws, _ := newVRAMWeb(t, 4000, func(string) []config.InstanceConf {
		return []config.InstanceConf{
			fakeInst("big", []int{0}, "--fake-mem", "model=30000,ctx=1000,compute=500"),
			fakeInst("a", []int{0}, "--fake-mem", "model=13000,ctx=1000,compute=0"),
			fakeInst("b", []int{0}, "--fake-mem", "model=13000,ctx=1000,compute=0"),
			fakeInst("other-gpu", []int{1}, "--fake-mem", "model=13000,ctx=1000,compute=0"),
		}
	})
	rr := doJSON(t, ws, "POST", "/api/instances/big/start", nil)
	if rr.Code != http.StatusConflict {
		t.Fatalf("a start that doesn't fit: %d %s", rr.Code, rr.Body)
	}
	var refusal struct {
		Error string        `json:"error"`
		Need  map[int]int64 `json:"need"`
		Free  map[int]int64 `json:"free"`
		Short map[int]int64 `json:"short"`
	}
	json.Unmarshal(rr.Body.Bytes(), &refusal)
	if refusal.Need[0] != 31500 || refusal.Free[0] != 32752-4000 || refusal.Short[0] != 31500+1024-28752 ||
		!strings.Contains(refusal.Error, "big needs 30.8 GB on GPU 0 (28.1 GB free)") {
		t.Errorf("refusal: %s", rr.Body)
	}
	if ws.Mgr.Get("big").State() != supervisor.StateStopped {
		t.Error("a refused start must not start")
	}
	if rr := doJSON(t, ws, "POST", "/api/instances/big/start?force=1", nil); rr.Code != http.StatusOK {
		t.Fatalf("forced start: %d %s", rr.Code, rr.Body)
	}
	if err := ws.Mgr.StopInstance("big"); err != nil {
		t.Fatal(err)
	}

	// Start all: a fits, b doesn't once a is counted, big never does; the
	// other GPU is unaffected.
	rr = doJSON(t, ws, "POST", "/api/instances/all/start", nil)
	var bulk struct {
		Skipped []supervisor.FitReport `json:"skipped"`
	}
	json.Unmarshal(rr.Body.Bytes(), &bulk)
	var names []string
	for _, s := range bulk.Skipped {
		names = append(names, s.Instance)
	}
	if rr.Code != http.StatusOK || strings.Join(names, ",") != "big,b" {
		t.Errorf("bulk start: %d %s", rr.Code, rr.Body)
	}
	for name, want := range map[string]bool{"a": true, "b": false, "big": false, "other-gpu": true} {
		if got := ws.Mgr.Get(name).State() != supervisor.StateStopped; got != want {
			t.Errorf("%s started = %v, want %v", name, got, want)
		}
	}

	// The editor's check of a draft, counting the edited instance as freed.
	rr = doJSON(t, ws, "POST", "/api/config/instances/check?instance=a", fakeInst("", []int{0}, "--fake-mem", "model=20000,ctx=2000,compute=1000"))
	var rep supervisor.FitReport
	json.Unmarshal(rr.Body.Bytes(), &rep)
	if rr.Code != http.StatusOK || rep.Source != supervisor.SrcEstimate || rep.Parts[0] != (supervisor.MemParts{Model: 20000, Context: 2000, Compute: 1000}) || rep.Fits == nil {
		t.Errorf("check: %d %s", rr.Code, rr.Body)
	}
	if rr := doJSON(t, ws, "POST", "/api/config/instances/check", map[string]any{"model": "", "gpu_ids": []int{0}}); rr.Code != http.StatusBadRequest {
		t.Errorf("a draft without a model: %d", rr.Code)
	}
}

func TestVRAMIsAdminOnly(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	code, out := admin.do("GET", "/api/instances", nil)
	if code != http.StatusOK || !strings.Contains(string(out), `"vram":{`) {
		t.Errorf("admin: %d %s", code, out)
	}
	code, out = bob.do("GET", "/api/instances", nil)
	if code != http.StatusOK || strings.Contains(string(out), "vram") {
		t.Errorf("user sees vram: %d %s", code, out)
	}
	code, out = bob.do("GET", "/api/instances/c", nil)
	if code != http.StatusOK || strings.Contains(string(out), "vram") {
		t.Errorf("user sees vram of one instance: %d %s", code, out)
	}
	for _, p := range []string{"/api/instances/c/measure", "/api/config/instances/check"} {
		if code, _ := bob.do("POST", p, map[string]any{}); code != http.StatusForbidden {
			t.Errorf("user POST %s: %d", p, code)
		}
	}
}

func TestVRAMMarginSetting(t *testing.T) {
	ws, cfg := newTestServer(t)
	if rr := doJSON(t, ws, "PUT", "/api/settings", map[string]any{"vram_margin_mb": 9000}); rr.Code != http.StatusBadRequest {
		t.Errorf("9000: %d", rr.Code)
	}
	if rr := doJSON(t, ws, "PUT", "/api/settings", map[string]any{"vram_margin_mb": 2048}); rr.Code != http.StatusOK || cfg.VRAMMarginMB != 2048 {
		t.Errorf("2048: %d %s, now %d", rr.Code, rr.Body, cfg.VRAMMarginMB)
	}
	if rr := doJSON(t, ws, "PUT", "/api/settings", map[string]any{"vram_margin_mb": 0}); rr.Code != http.StatusOK || cfg.VRAMMarginMB != 0 {
		t.Errorf("0: %d, now %d", rr.Code, cfg.VRAMMarginMB)
	}
	c, err := config.DecodeConfig([]byte("server_bin: /x\n"))
	if err != nil || c.VRAMMarginMB != config.DefaultVRAMMarginMB {
		t.Errorf("default margin: %v %v", c, err)
	}
	c, _ = config.DecodeConfig([]byte("server_bin: /x\nvram_margin_mb: -1\n"))
	if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "vram_margin_mb") {
		t.Errorf("validate -1: %v", err)
	}
}
