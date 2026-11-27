package chat

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"log"
	"math/rand/v2"
	"net/http"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/enhancer"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// generateImage makes the picture for reply t: the last user message is the
// prompt and its images are references. It runs as an sd-server job, polled
// for progress, and the result is saved with this version of the reply.
func (cs *ChatService) generateImage(ctx context.Context, g *generation, inst *supervisor.Instance, p ChatParams) genDone {
	t := g.t
	start := time.Now()
	var st imagegen.ImageStats
	running := supervisor.StatsOf(cs.mgr).Begin()
	finish := func(status, errMsg string, img *store.AttachmentMeta) genDone {
		running()
		st.TotalMs = time.Since(start).Milliseconds()
		rec := supervisor.StatRec{At: start, Source: supervisor.SrcChat, Route: "images", Model: inst.Conf.Name, DurMs: st.TotalMs, TTFTMs: -1, WaitMs: supervisor.WaitMs(g.waited)}
		if status == store.VariantError {
			rec.Outcome, rec.ErrMsg = supervisor.OutcomeError, errMsg
		}
		supervisor.StatsOf(cs.mgr).Record(rec)
		v := store.Variant{ID: t.VariantID, Status: status, Error: errMsg}
		v.Stats, _ = json.Marshal(st)
		if err := cs.Store.SaveVariant(v); err != nil {
			log.Printf("chat %s: saving image reply: %v", t.ChatID, err)
		}
		d := genDone{MessageID: t.MessageID, VariantID: t.VariantID, Status: status, Error: errMsg, Stats: v.Stats}
		if img != nil {
			d.Images = []store.AttachmentMeta{*img}
		}
		return d
	}
	ig := cs.Images
	name := inst.Conf.Name
	if ig == nil {
		return finish(store.VariantError, "image generation is off: an admin turns it on in Settings, Add-ons", nil)
	}
	e, ok := ig.Model(name)
	if !ok {
		return finish(store.VariantError, name+" isn't an image model", nil)
	}
	pr := e.Preset
	hist, err := cs.Store.History(t.ChatID, t.Seq)
	if err != nil {
		return finish(store.VariantError, "reading chat history: "+err.Error(), nil)
	}
	if len(hist) == 0 || hist[len(hist)-1].Role != "user" {
		return finish(store.VariantError, "there is no message to make an image from", nil)
	}
	last := hist[len(hist)-1]
	prompt := strings.TrimSpace(last.Content)
	var refs []string
	var firstRef []byte
	for _, a := range last.Attachments {
		if a.Kind != "image" {
			return finish(store.VariantError, fmt.Sprintf("%s makes images from a description and reference images; it can't read %s. Remove that file and send again.", name, a.Name), nil)
		}
		if firstRef == nil {
			firstRef = a.Data
		}
		refs = append(refs, "data:"+a.Mime+";base64,"+base64.StdEncoding.EncodeToString(a.Data))
	}
	switch {
	case len(refs) > 0 && pr.Edit == config.EditNone:
		return finish(store.VariantError, fmt.Sprintf("%s (%s) makes images from a description only and can't edit the attached image. Pick an image model that edits, or send the message without the image.", name, pr.Label), nil)
	case len(refs) == 0 && pr.Edit == config.EditOnly:
		return finish(store.VariantError, fmt.Sprintf("%s (%s) edits images: attach one, or press Edit on a picture, and say what to change.", name, pr.Label), nil)
	case pr.MaxRefs > 0 && len(refs) > pr.MaxRefs:
		return finish(store.VariantError, fmt.Sprintf("%s takes at most %d images at once; attach fewer.", name, pr.MaxRefs), nil)
	case prompt == "":
		return finish(store.VariantError, "Describe the image you want, or what to change in the attached one.", nil)
	}
	align := max(pr.Align, 16)
	w, h := enhancer.ParseImageSize(p.Size, align)
	if firstRef != nil {
		if fw, fh, ok := imagegen.FitImageSize(firstRef, w*h, align); ok {
			w, h = fw, fh
		}
	}
	seed, ok := p.opts["seed"].(int64)
	if !ok || seed < 0 {
		seed = rand.Int64N(1 << 31)
	}
	st = imagegen.ImageStats{Width: w, Height: h, Steps: pr.Steps, Seed: seed, Refs: len(refs)}
	loras, labels, err := e.LoraRequest(p.LoRAs[name], false)
	if err != nil {
		return finish(store.VariantError, err.Error()+". Change the LoRAs in Chat settings.", nil)
	}
	st.LoRAs = labels
	sample := map[string]any{
		"sample_steps":  pr.Steps,
		"sample_method": pr.Sampler,
		"guidance":      map[string]any{"txt_cfg": pr.CFG},
	}
	if pr.FlowShift > 0 {
		sample["flow_shift"] = pr.FlowShift
	}
	if len(pr.Sigmas) > 0 {
		sample["custom_sigmas"] = pr.Sigmas
	}
	body := map[string]any{
		"prompt": prompt, "width": w, "height": h, "seed": seed, "batch_count": 1,
		"sample_params": sample, "output_format": "png",
		// The cheap latent projection gives a step count and a rough look at
		// the picture while it forms.
		"preview": "proj", "preview_interval": 1,
	}
	if len(refs) > 0 {
		body["ref_images"] = refs
	}
	if len(loras) > 0 {
		body["lora"] = loras
	}
	g.setStatus("Sending the prompt to " + name)
	id, err := ig.Submit(ctx, inst, body)
	if err != nil {
		if ctx.Err() != nil {
			return finish(store.VariantStopped, "", nil)
		}
		return finish(store.VariantError, err.Error(), nil)
	}

	deadline := time.NewTimer(e.Wait)
	defer deadline.Stop()
	tick := time.NewTicker(imagegen.ImagePollEvery)
	defer tick.Stop()
	fails, lastStep, phase := 0, -1, ""
	setPhase := func(s string) {
		if s != phase {
			phase = s
			g.setStatus(s)
		}
	}
	for {
		select {
		case <-ctx.Done():
			ig.CancelJob(inst, id)
			return finish(store.VariantStopped, "", nil)
		case <-deadline.C:
			ig.CancelJob(inst, id)
			return finish(store.VariantError, fmt.Sprintf("%s didn't finish the image within %s", name, e.Wait), nil)
		case <-tick.C:
		}
		j, err := ig.Job(ctx, inst, id)
		if err != nil {
			if ctx.Err() != nil {
				continue
			}
			if errors.Is(err, imagegen.ErrImageJobGone) {
				return finish(store.VariantError, name+": "+err.Error(), nil)
			}
			if fails++; fails >= imagegen.ImageJobFailLimit {
				return finish(store.VariantError, fmt.Sprintf("%s stopped answering: %v", name, err), nil)
			}
			continue
		}
		fails = 0
		switch j.Status {
		case "queued":
			if j.QueuePosition > 0 {
				setPhase(fmt.Sprintf("Waiting for %s (%d ahead)", name, j.QueuePosition))
			} else {
				setPhase("Waiting for " + name)
			}
		case "generating":
			if pv := j.Preview; pv != nil && pv.Step != lastStep {
				lastStep = pv.Step
				label := fmt.Sprintf("Step %d of %d", pv.Step, pv.Total)
				if pv.Total > 0 && pv.Step >= pv.Total {
					label = "Decoding the image"
				}
				phase = label
				g.setPreview(label, "data:image/png;base64,"+pv.B64)
			} else if j.Preview == nil {
				setPhase("Reading the prompt")
			}
		case "completed":
			if j.Result == nil || len(j.Result.Images) == 0 {
				return finish(store.VariantError, name+" finished without an image", nil)
			}
			data, err := base64.StdEncoding.DecodeString(j.Result.Images[0].B64)
			if err != nil || len(data) == 0 || len(data) > imagegen.MaxGenImageBytes || http.DetectContentType(data) != "image/png" {
				return finish(store.VariantError, name+" sent an image AI Hub can't read", nil)
			}
			if j.Started != nil && j.Completed != nil {
				st.GenMs = *j.Completed - *j.Started
			}
			meta, err := cs.Store.AddReplyImage(t, fmt.Sprintf("%s-%d.png", e.Key, seed), "image/png", data)
			if err != nil {
				return finish(store.VariantError, "saving the image: "+err.Error(), nil)
			}
			return finish(store.VariantDone, "", &meta)
		case "failed":
			msg := name + " couldn't make the image"
			if j.Error != nil && j.Error.Message != "" {
				msg += ": " + j.Error.Message
			}
			return finish(store.VariantError, msg, nil)
		case "cancelled":
			return finish(store.VariantStopped, "", nil)
		}
	}
}
