package app

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/funnel"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// fillAdminStatus adds what only admins see on the Instances page: launch
// warnings and how much of the model files the RAM tier holds.
func (ws *WebServer) fillAdminStatus(insts []*supervisor.Instance, statuses []supervisor.InstanceStatus) {
	for i, inst := range insts {
		statuses[i].Warnings = supervisor.InstanceWarnings(inst)
		statuses[i].Check = ws.checkStatus(inst)
		if pct, ok := ws.Mgr.Ram.InstancePct(inst.Conf.Name); ok {
			statuses[i].RAMPct = &pct
		}
	}
}

// fillVRAM adds the vram field to admins' instance statuses.
func (ws *WebServer) fillVRAM(insts []*supervisor.Instance, statuses []supervisor.InstanceStatus) {
	snap := ws.Mgr.Vram.Snapshot(false)
	for i := range statuses {
		statuses[i].VRAM = ws.Mgr.Vram.StatusFor(snap, insts[i], statuses[i])
	}
}

func (ws *WebServer) gpuViews(stats []gpu.GPUStat) []supervisor.GpuView {
	ws.Mgr.Vram.NoteGPUs(stats)
	snap := ws.Mgr.Vram.Snapshot(false)
	out := make([]supervisor.GpuView, 0, len(stats))
	for _, g := range stats {
		gv := supervisor.GpuView{GPUStat: g}
		if l := snap.Gpus[g.Index]; l != nil {
			cp := *l
			if !snap.PerProc {
				cp.Ours = []supervisor.GpuShare{}
			}
			gv.VRAM = &cp
		}
		out = append(out, gv)
	}
	return out
}

// handleMeasure answers POST /api/instances/{name}/measure: a running
// instance's real use is read now, a stopped one is estimated again.
func (ws *WebServer) handleMeasure(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	v := ws.Mgr.Vram
	st := ws.Mgr.Status(inst)
	if st.State == supervisor.StateRunning || st.State == supervisor.StateUnhealthy {
		use, ok := v.Use(true)
		if u := use[st.Name]; ok && len(u) > 0 {
			if id := supervisor.Identify(inst.Conf, ws.Cfg); id.Ok {
				v.UpdateRun(id.Hash, st.Name, func(run *supervisor.ModelRun) { run.VRAM = u })
			}
		}
		if e, _ := v.Peek(inst.Conf, false); e.Source == "" || e.Source == supervisor.SrcMeasured && len(e.Breakdown) == 0 {
			v.Estimate(r.Context(), inst.Conf, false)
		}
	} else {
		v.Estimate(r.Context(), inst.Conf, true)
	}
	st.VRAM = v.StatusFor(v.Snapshot(true), inst, st)
	httpx.WriteJSON(w, http.StatusOK, st)
}

// handleFitCheck answers POST /api/config/instances/check: the editor's
// draft instance, estimated and checked against the GPUs it picks.
// ?instance=NAME is the instance being edited, whose VRAM counts as free.
func (ws *WebServer) handleFitCheck(w http.ResponseWriter, r *http.Request) {
	var ic config.InstanceConf
	var pw passwordField
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	body, err := io.ReadAll(r.Body)
	if err == nil {
		err = json.Unmarshal(body, &ic)
	}
	if err == nil {
		err = json.Unmarshal(body, &pw)
	}
	if err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	if ic.Name == "" {
		ic.Name = "draft"
	}
	if ic.Port == 0 {
		ic.Port = 1
	}
	if err := config.ValidateInstance(ic); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	// The check may run llama-server with the draft's exact arguments, so
	// arguments other than the saved instance's need the password as a save
	// would.
	saved, _ := findInstanceConf(ws.Cfg.GetInstances(), r.URL.Query().Get("instance"))
	if !ws.confirmArgs(w, r, saved.ExtraArgs, ic.ExtraArgs, pw.Password) {
		return
	}
	var victims []string
	if name := r.URL.Query().Get("instance"); name != "" && ws.Mgr.Get(name) != nil {
		victims = append(victims, name)
	}
	rep := ws.Mgr.Vram.CheckFit(r.Context(), ic, supervisor.MeasureTimeout+supervisor.FitParamsTimeout, nil, victims...)
	rep.Instance = ""
	httpx.WriteJSON(w, http.StatusOK, rep)
}

// startGuard refuses a manual start that won't fit (409 with the numbers)
// unless ?force=1. It reports whether the start may go ahead.
func (ws *WebServer) startGuard(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance) bool {
	if r.URL.Query().Get("force") == "1" {
		return true
	}
	rep := ws.Mgr.Vram.CheckFit(r.Context(), inst.Conf, supervisor.VramGuardWait, nil)
	if rep.Fits == nil || *rep.Fits {
		return true
	}
	httpx.WriteJSON(w, http.StatusConflict, map[string]any{"error": rep.Sentence(), "need": rep.Need, "free": rep.Free, "short": rep.Short,
		"margin_mb": rep.MarginMB, "source": rep.Source})
	return false
}

// handleRAMCache is GET /api/ramcache (admins): the Settings card.
func (ws *WebServer) handleRAMCache(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	st := ws.Mgr.Ram.Status()
	if time.Since(time.Unix(st.At, 0)) > supervisor.RamFreshAfter {
		ws.Mgr.Ram.Kick()
	}
	httpx.WriteJSON(w, http.StatusOK, st)
}

// handleWarm is POST /api/instances/{name}/warm: the chat page asks for a
// sleeping on-request model to load when it is picked or its chat opened.
// Users may call it (userMay); only on-request models with the switch on.
func (ws *WebServer) handleWarm(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !ws.Cfg.OnDemandParams().Enabled || inst.Conf.LoadModeOrDefault() != config.LoadOnDemand {
		httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": inst.Conf.Name + " isn't loaded on request"})
		return
	}
	key := funnel.ClientIP(r)
	if u := auth.UserOf(r); u != nil && u.ID != "" {
		key = "user:" + u.ID
	}
	if !ws.warms.Allow(key, time.Now()) {
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]string{"error": "one warm-up every " + supervisor.FmtSpan(supervisor.WarmEvery)})
		return
	}
	status, reason, err := ws.Mgr.Sched.Warm(r.Context(), inst)
	if err != nil {
		httpx.WriteJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
		return
	}
	out := map[string]string{"status": status}
	if reason != "" {
		out["reason"] = reason
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}
