package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/catalog"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// The model list (Models page): every chat model Unsloth publishes as GGUF,
// each fitted to this machine in each of its quantizations, the three
// recommended for it, and one click to download a model (pinned and
// checked) and set it up as an Always-on instance.

// loadCatalog is the model list; tests replace it.
var loadCatalog = catalog.Load

// hostHardware is this machine for the catalog; tests replace it.
var hostHardware = func(ws *WebServer) catalog.Hardware {
	ws.Cfg.Mu.RLock()
	backend := ws.Cfg.GPUBackend
	ws.Cfg.Mu.RUnlock()
	stats, _ := gpu.ReadGPUs(backend)
	h := catalog.Hardware{Backend: backend, RAMMB: gpu.SystemRAMMB(), Arch: runtime.GOARCH}
	for _, g := range stats {
		h.GPUs = append(h.GPUs, catalog.GPU{Index: g.Index, Name: g.Name, MemMB: g.MemTotalMB})
	}
	return h
}

// catalogStartWait is how long the one-click setup waits for the new model
// to answer before calling it done.
var catalogStartWait = 5 * time.Minute

// catalogVariant is one quantization of a model, fitted to this machine.
type catalogVariant struct {
	Bits      string `json:"bits"`
	Quant     string `json:"quant"`
	SizeBytes int64  `json:"size_bytes"`
	Parts     int    `json:"parts,omitempty"`
	// Fits: it fits here, at Context; Comfortable: with 32K or more.
	Fits        bool    `json:"fits"`
	Comfortable bool    `json:"comfortable,omitempty"`
	Context     int     `json:"context,omitempty"`
	RequiredGB  float64 `json:"required_gb,omitempty"`
	Downloaded  bool    `json:"downloaded"`
	// Instance is the instance that runs it already, if any.
	Instance string `json:"instance,omitempty"`
}

// catalogModel is one model of the list, for the Models page.
type catalogModel struct {
	ID            string  `json:"id"`
	Name          string  `json:"name"`
	Family        string  `json:"family"`
	SizeLabel     string  `json:"size_label,omitempty"`
	Maker         string  `json:"maker"`
	URL           string  `json:"url"`
	License       string  `json:"license,omitempty"`
	Commercial    bool    `json:"commercial"`
	Downloads     int     `json:"downloads"`
	Likes         int     `json:"likes"`
	Created       string  `json:"created"`
	ParamsB       float64 `json:"params_b"`
	ActiveParamsB float64 `json:"active_params_b,omitempty"`
	ContextLength int     `json:"context_length"`
	Vision        bool    `json:"vision"`
	Thinking      bool    `json:"thinking"`
	Tools         bool    `json:"tools"`
	Code          bool    `json:"code"`
	MoE           bool    `json:"moe"`
	// Best is the quantization to offer first here ("": none fits), with
	// why it fits and whether it answers at a comfortable pace.
	Best     string           `json:"best"`
	Reason   string           `json:"reason,omitempty"`
	Fast     bool             `json:"fast,omitempty"`
	Variants []catalogVariant `json:"variants"`
	// Instance is an instance that runs one of its quantizations.
	Instance string `json:"instance,omitempty"`
}

// commercialLicenses are licences that allow business use without a size
// or field limit; anything else shows "Check the licence before business
// use".
var commercialLicenses = []string{"apache-2.0", "mit", "bsd-3-clause", "bsd-2-clause"}

func catalogView(c *catalog.Catalog, m *catalog.Model, h catalog.Hardware, models map[string]string) catalogModel {
	v := catalogModel{ID: m.ID, Name: m.Name, Family: m.Family, SizeLabel: m.SizeLabel, Maker: m.Maker, URL: m.URL(),
		License: m.License, Commercial: slices.Contains(commercialLicenses, strings.ToLower(m.License)),
		Downloads: m.Downloads, Likes: m.Likes, Created: m.Created, ParamsB: m.ParamsB, ActiveParamsB: m.ActiveParamsB,
		ContextLength: m.ContextLength, Vision: m.Vision, Thinking: m.Thinking, Tools: m.Tools, Code: m.Code, MoE: m.MoE}
	if ch, ok := c.Best(m, h); ok {
		v.Best, v.Reason, v.Fast = ch.Variant.Quant, ch.Reason, ch.Fast
	}
	for i := range m.Variants {
		q := &m.Variants[i]
		cv := catalogVariant{Bits: q.Bits, Quant: q.Quant, SizeBytes: q.SizeBytes}
		if len(q.Files) > 1 {
			cv.Parts = len(q.Files)
		}
		if ch, ok := c.FitVariant(m, q, h); ok {
			cv.Fits, cv.Comfortable, cv.Context, cv.RequiredGB = true, ch.Comfortable, ch.Context, math.Round(ch.RequiredGB*10)/10
		}
		files := m.Files(q)
		cv.Downloaded = true
		for _, f := range files {
			if _, ok := f.LocalPath(); !ok {
				cv.Downloaded = false
				break
			}
		}
		if p, ok := files[0].LocalPath(); ok {
			cv.Instance = models[p]
			if cv.Instance != "" {
				v.Instance = cv.Instance
			}
		}
		v.Variants = append(v.Variants, cv)
	}
	return v
}

// handleCatalog is GET /api/catalog: this machine, the three models
// recommended for it, and every model with each quantization fitted.
func (ws *WebServer) handleCatalog(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	c, err := loadCatalog()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	h := hostHardware(ws)
	running := map[string]string{}
	for _, ic := range ws.Cfg.GetInstances() {
		if _, taken := running[ic.Model]; !taken {
			running[ic.Model] = ic.Name
		}
	}
	all := make([]catalogModel, 0, len(c.Models))
	byID := map[string]int{}
	for i := range c.Models {
		byID[c.Models[i].ID] = i
		all = append(all, catalogView(c, &c.Models[i], h, running))
	}
	picks := []catalogModel{}
	for _, ch := range c.Pick(h) {
		if len(picks) == 3 {
			break
		}
		v := all[byID[ch.Model.ID]]
		v.Best, v.Reason, v.Fast = ch.Variant.Quant, ch.Reason, ch.Fast
		picks = append(picks, v)
	}
	gpus := []catalog.GPU{}
	if h.GPUs != nil {
		gpus = h.GPUs
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"hardware": map[string]any{"backend": h.Backend, "class": h.Class(), "capacity_gb": math.Round(h.Capacity()*10) / 10,
			"ram_gb": math.Round(float64(h.RAMMB) / 1024), "gpus": gpus},
		"picks":  picks,
		"models": all,
		"source": map[string]string{"provider": c.Source.Provider, "url": c.Source.URL, "fetched": c.Source.Fetched},
		"busy":   ws.dlm.GetStatus().Active,
	})
}

// handleCatalogInstall is POST /api/catalog/install {"id", "quant"}: download
// the model in that quantization (the one offered first when quant is
// empty), pinned and checked, with its vision projector, then set it up as
// an Always-on instance and start it; the Models page follows the download
// status.
func (ws *WebServer) handleCatalogInstall(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	var req struct {
		ID    string `json:"id"`
		Quant string `json:"quant"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	c, err := loadCatalog()
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	m, ok := c.Get(req.ID)
	if !ok {
		http.Error(w, "There is no such model in the list.", http.StatusNotFound)
		return
	}
	h := hostHardware(ws)
	var ch catalog.Choice
	if req.Quant == "" {
		ch, ok = c.Best(m, h)
	} else {
		v, found := m.Variant(req.Quant)
		if !found {
			http.Error(w, fmt.Sprintf("%s has no %s file.", m.Name, req.Quant), http.StatusNotFound)
			return
		}
		ch, ok = c.FitVariant(m, v, h)
	}
	if !ok {
		http.Error(w, fmt.Sprintf("%s doesn't fit this machine: a model may use about %.0f GB here.", m.Name, h.Capacity()), http.StatusConflict)
		return
	}
	files := m.Files(ch.Variant)
	ic := config.InstanceConf{
		Name:          ws.freeInstanceName("assistant"),
		Label:         "Assistant",
		Port:          ws.freePort(),
		GPUIDs:        []int{max(ch.GPU, 0)},
		Load:          config.LoadAlways,
		ContextLength: &ch.Context,
		Jinja:         boolPtr(true),
	}
	if ic.Name != "assistant" {
		ic.Label = m.Name
	}
	if h.Class() == "cpu" {
		ic.NGL = intPtr(0)
	}
	proj, hasProj := m.ProjectorFile()
	after := func(ctx context.Context, logf func(string)) error {
		p, ok := files[0].LocalPath()
		if !ok {
			return errors.New("the downloaded model file is missing")
		}
		ic.Model = p
		if hasProj {
			pp, ok := proj.LocalPath()
			if !ok {
				return errors.New("the downloaded vision file is missing")
			}
			// An instance's extra_args replace the global ones: keep those
			// and add the projector.
			ws.Cfg.Mu.RLock()
			extra := append([]string(nil), ws.Cfg.ExtraArgs...)
			ws.Cfg.Mu.RUnlock()
			extra = append(extra, "--mmproj", pp)
			ic.ExtraArgs = &extra
		}
		return ws.setUpCatalogModel(ctx, ic, logf)
	}
	if err := ws.dlm.StartPinned(m.Repo, ch.Variant.Quant, files, after); err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	ws.Mgr.Events.Add(supervisor.EvDownload, ic.Name, "downloading "+m.Name+" "+ch.Variant.Quant+" from the model list")
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{"instance": ic.Name, "model": m.Name, "quant": ch.Variant.Quant, "context": ch.Context})
}

// setUpCatalogModel checks the downloaded model fits, adds it as an
// instance, starts it and waits until it answers (or says why not).
func (ws *WebServer) setUpCatalogModel(ctx context.Context, ic config.InstanceConf, logf func(string)) error {
	if err := config.ValidateInstance(ic); err != nil {
		return err
	}
	logf("checking that it fits")
	rep := ws.Mgr.Vram.CheckFit(ctx, ic, supervisor.MeasureTimeout+supervisor.FitParamsTimeout, nil)
	if rep.Fits != nil && !*rep.Fits {
		var short int64
		for _, s := range rep.Short {
			short = max(short, s)
		}
		return fmt.Errorf("it doesn't fit next to what's running now: about %d MB more graphics memory is needed. Stop another model and try again", short)
	}
	ic.SyncLoad()
	if err := ws.Cfg.AddInstance(ic); err != nil {
		return err
	}
	if err := ws.Mgr.AddInstance(ic); err != nil {
		return err
	}
	ws.Mgr.Events.Add(supervisor.EvConfig, ic.Name, "instance added from the model list")
	logf("starting " + ic.Name)
	if err := ws.Mgr.StartInstance(ic.Name); err != nil {
		return err
	}
	inst := ws.Mgr.Get(ic.Name)
	deadline := time.Now().Add(catalogStartWait)
	for time.Now().Before(deadline) {
		switch inst.State() {
		case supervisor.StateRunning:
			logf(ic.Name + " is ready: open the chat")
			return nil
		case supervisor.StateCrashed, supervisor.StateStopped:
			return startFailure(inst)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	logf(ic.Name + " is still loading; the Instances page shows when it's ready")
	return nil
}

// startFailure says why a new model didn't start, in plain words.
func startFailure(inst *supervisor.Instance) error {
	logs := strings.ToLower(strings.Join(inst.Logs(), "\n"))
	if strings.Contains(logs, "unknown model architecture") || strings.Contains(logs, "unknown architecture") {
		return errors.New("this model is newer than your llama-server: update llama.cpp (see the README, Quick start), then start it on the Instances page")
	}
	return fmt.Errorf("%s stopped while starting: see its log on the Instances page", inst.Conf.Name)
}

// freeInstanceName is base, or base-2, base-3… when taken.
func (ws *WebServer) freeInstanceName(base string) string {
	taken := func(n string) bool {
		if ws.Mgr.Get(n) != nil {
			return true
		}
		_, ok := findInstanceConf(ws.Cfg.GetInstances(), n)
		return ok
	}
	if !taken(base) {
		return base
	}
	for i := 2; ; i++ {
		if n := base + "-" + strconv.Itoa(i); !taken(n) {
			return n
		}
	}
}

// freePort is the next port after the instances' (from 9090), as the
// instance editor picks one, skipping any another program listens on.
func (ws *WebServer) freePort() int {
	used := map[int]bool{}
	next := 9089
	for _, ic := range ws.Cfg.GetInstances() {
		used[ic.Port] = true
		next = max(next, ic.Port)
	}
	for _, inst := range ws.Mgr.Instances() {
		used[inst.Conf.Port] = true
	}
	ws.Cfg.Mu.RLock()
	used[ws.Cfg.ManagerPort] = true
	ws.Cfg.Mu.RUnlock()
	p := next + 1
	for used[p] || !portFree(p) {
		p++
	}
	return p
}

// portFree reports whether nothing on this machine listens on port.
func portFree(port int) bool {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
	if err != nil {
		return false
	}
	ln.Close()
	return true
}

func boolPtr(b bool) *bool    { return &b }
func intPtr(i int) *int       { return &i }
func strPtr(s string) *string { return &s }
