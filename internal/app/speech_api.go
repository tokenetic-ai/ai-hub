package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/speech"
	"github.com/tokenetic-ai/ai-hub/internal/speech/speechtext"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// handleChatSpeech reads one part of a reply aloud: POST
// /api/chats/{id}/messages/{mid}/speech with {variant_id, part, model, voice,
// lang}. The answer is WAV; X-Speech-Parts says how many parts there are.
func (ws *WebServer) handleChatSpeech(w http.ResponseWriter, r *http.Request, chatID, msgID string) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ws.Speech == nil {
		http.Error(w, "text to speech is off; an admin turns it on in Settings, Add-ons, Read aloud", http.StatusNotFound)
		return
	}
	var req struct {
		VariantID string `json:"variant_id"`
		Part      int    `json:"part"`
		Model     string `json:"model"`
		Voice     string `json:"voice"`
		Lang      string `json:"lang"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
		return
	}
	v, err := ws.Chats.Store.Reply(chatID, msgID, req.VariantID)
	if err != nil {
		ws.chatErr(w, err)
		return
	}
	if v.Status == store.VariantStreaming {
		http.Error(w, "the reply is still being written; play it when it's done", http.StatusConflict)
		return
	}
	rs, err := ws.Speech.Prepare(req.Model, req.Voice, req.Lang, speechtext.SpeechText(v.Content))
	if err != nil {
		speech.WriteSpeechErr(w, err)
		return
	}
	if req.Part < 0 || req.Part >= len(rs.Parts) {
		http.Error(w, fmt.Sprintf("part %d doesn't exist: the reply has %d", req.Part, len(rs.Parts)), http.StatusBadRequest)
		return
	}
	start := time.Now()
	running := ws.Mgr.Stats.Begin()
	wav, err := ws.Speech.Speak(r.Context(), rs.Entry, rs.Voice, rs.Lang, rs.Parts[req.Part])
	running()
	if r.Context().Err() == nil {
		rec := supervisor.StatRec{At: start, Source: supervisor.SrcChat, Route: "speech", Model: rs.Entry.Name, DurMs: time.Since(start).Milliseconds(), TTFTMs: -1}
		if err != nil {
			rec.Outcome, rec.ErrMsg = supervisor.OutcomeError, err.Error()
		}
		ws.Mgr.Stats.Record(rec)
	}
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		speech.WriteSpeechErr(w, err)
		return
	}
	w.Header().Set("X-Speech-Parts", strconv.Itoa(len(rs.Parts)))
	w.Header().Set("X-Speech-Lang", rs.Lang)
	speech.WriteWAV(w, wav)
}
