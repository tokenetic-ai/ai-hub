package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// warmupSide is the warm-up picture's width and height: a multiple of every
// preset's Align, and small enough to take a moment once the model is in.
const warmupSide = 256

// imageWarmup is the tiny picture a run of a newer sd-server makes before it
// counts as running (imageReady). Guarded by Instance.Mu.
type imageWarmup struct {
	run  *proc  // the run it belongs to; another run starts over
	job  string // sd-server's job id, "" before it is sent
	done bool
}

// imageReady is sd-server's health check. It has no /health; its
// models/status says how far the model is. Builds before 2026-11-24 load
// every weight at start and report "ready" once they're in. Later builds
// report "configured" at once and load the weights for the first picture, so
// AI Hub asks for one tiny picture first. That way "running" still means the
// weights are in memory: the first picture in the chat doesn't wait for the
// disk, the VRAM recorded after the start is the model's, and running out of
// memory shows while starting, not in someone's chat.
func (inst *Instance) imageReady(ctx context.Context, client *http.Client) bool {
	var s struct {
		State string `json:"state"`
	}
	if code, _ := inst.sdCall(ctx, client, http.MethodGet, "/sdcpp/v1/models/status", nil, &s); code != http.StatusOK {
		return false
	}
	switch s.State {
	case "ready":
		return true
	case "configured":
		return inst.warmedUp(ctx, client)
	}
	return false
}

// warmedUp sends the warm-up picture, then follows it on later checks: true
// once sd-server has made it.
func (inst *Instance) warmedUp(ctx context.Context, client *http.Client) bool {
	inst.Mu.Lock()
	p := inst.proc
	if inst.warm.run != p {
		inst.warm = imageWarmup{run: p}
	}
	w := inst.warm
	inst.Mu.Unlock()
	set := func(job string, done bool) {
		inst.Mu.Lock()
		if inst.warm.run == p {
			inst.warm.job, inst.warm.done = job, done
		}
		inst.Mu.Unlock()
	}
	if w.done {
		return true
	}
	name := inst.Conf.Name

	if w.job == "" {
		var out struct {
			ID string `json:"id"`
		}
		code, refused := inst.sdCall(ctx, client, http.MethodPost, "/sdcpp/v1/img_gen", inst.warmupBody(), &out)
		switch {
		case (code == http.StatusAccepted || code == http.StatusOK) && out.ID != "":
			log.Printf("[%s] loading the model with a warm-up picture", name)
			set(out.ID, false)
		case code == http.StatusBadRequest || code == http.StatusUnprocessableEntity:
			// A build that takes other fields than these: better a slow
			// first picture than a model that never starts.
			log.Printf("[%s] sd-server refused the warm-up picture (%s); it loads the model on the first picture instead", name, refused)
			set("", true)
			return true
		}
		// Busy, not answering yet, or no id: try again on the next check.
		return false
	}

	var j struct {
		Status string `json:"status"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	code, _ := inst.sdCall(ctx, client, http.MethodGet, "/sdcpp/v1/jobs/"+url.PathEscape(w.job), nil, &j)
	switch {
	case code == http.StatusNotFound || code == http.StatusGone:
		set("", false) // forgotten: send another
	case code != http.StatusOK:
	case j.Status == "completed":
		set(w.job, true)
		return true
	case j.Status == "cancelled":
		set("", false)
	case j.Status == "failed":
		reason := "couldn't load the model"
		if j.Error != nil && strings.TrimSpace(j.Error.Message) != "" {
			reason += ": " + textx.TruncateRunes(strings.TrimSpace(j.Error.Message), 300)
		}
		// Ending the run makes it a crash like a load that fails at start:
		// with an out-of-memory line in its log it says so and isn't retried.
		if p != nil {
			inst.killProcess(p, reason)
		}
	}
	return false
}

// warmupBody is the smallest picture the model's own settings allow: one step,
// warmupSide square. Everything else is what sd-server was started with.
func (inst *Instance) warmupBody() map[string]any {
	sample := map[string]any{"sample_steps": 1}
	inst.Cfg.Mu.RLock()
	e, ok := inst.Cfg.ImageGeneration.EntryFor(inst.Conf.Name)
	inst.Cfg.Mu.RUnlock()
	// A schedule set by --sigmas fixes the step count, so it gets one step's
	// worth of it.
	if s := e.Preset.Sigmas; ok && len(s) >= 2 {
		sample["custom_sigmas"] = []float64{s[0], s[len(s)-1]}
	}
	return map[string]any{
		"prompt": "a plain grey square", "width": warmupSide, "height": warmupSide, "seed": 1, "batch_count": 1,
		"sample_params": sample, "output_format": "png", "preview": "none",
	}
}

// sdCall sends one request to this run's sd-server and decodes a 2xx answer
// into out. It returns the HTTP status (0 when there was no answer it could
// read) and, for a refusal, sd-server's text.
func (inst *Instance) sdCall(ctx context.Context, client *http.Client, method, path string, body, out any) (int, string) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, ""
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, inst.BaseURL()+path, rd)
	if err != nil {
		return 0, ""
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, ""
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
		return resp.StatusCode, textx.TruncateRunes(strings.TrimSpace(string(b)), 300)
	}
	// A finished job carries its picture inline.
	if out != nil && json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(out) != nil {
		return 0, ""
	}
	return resp.StatusCode, ""
}
