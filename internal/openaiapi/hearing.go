package openaiapi

import (
	"context"
	"net/http"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// LocalHearing is the model the chat's microphone uses: the first model on
// this machine that hears speech (a llama-server model with an audio
// projector), in the order audioInstance tries them. Never a cloud model:
// the family's voices stay in the house.
//
// With ask, a running model is asked (/props, once per run); without, only
// what is already known counts, so the status poll costs nothing. A model
// that isn't running but heard on its last run comes last: load on request
// wakes it.
func (ws *V1API) LocalHearing(ctx context.Context, ask bool) *supervisor.Instance {
	var cands []*supervisor.Instance
	if dm := ws.defaultModel(); dm != "" {
		if inst := ws.Mgr.Get(dm); inst != nil {
			cands = append(cands, inst)
		}
	}
	all := ws.Mgr.Instances()
	for _, inst := range all {
		if inst.Conf.Role == "" || inst.Conf.Role == config.RoleReader {
			cands = append(cands, inst)
		}
	}
	for _, inst := range all {
		if inst.Conf.Role == config.RoleSpeech && ws.speechOnLlama(inst.Conf.Name) {
			cands = append(cands, inst)
		}
	}
	var asleep *supervisor.Instance
	for _, inst := range cands {
		if inst.Remote != nil || inst.Conf.Role == config.RoleImageGen {
			continue
		}
		running := inst.State() == supervisor.StateRunning
		if running && ask {
			if ws.hearsAudio(ctx, inst) {
				return inst
			}
			continue
		}
		p, ok := inst.LastProps()
		if !ok && running {
			// Not asked yet this run: ask in the background, so the next
			// status poll knows without waiting for it.
			ws.askAudioLater(inst)
		}
		if !ok || !p.Audio {
			continue
		}
		if running {
			return inst
		}
		if asleep == nil && ws.Mgr.Sched.Usable(inst) {
			asleep = inst
		}
	}
	return asleep
}

// askAudioLater asks a running model once per run whether it hears.
func (ws *V1API) askAudioLater(inst *supervisor.Instance) {
	key := inst.Conf.Name + "@" + inst.StartedAt().String()
	if _, asked := ws.askedAudio.LoadOrStore(key, true); asked {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		ws.hearsAudio(ctx, inst)
	}()
}

// ServeTranscription is /v1/audio/transcriptions, for the chat's
// microphone (/api/transcribe), which signs in with the page's cookie
// instead of an API key and names the model LocalHearing picked.
func (ws *V1API) ServeTranscription(w http.ResponseWriter, r *http.Request) {
	ws.transcribe(w, r, false)
}
