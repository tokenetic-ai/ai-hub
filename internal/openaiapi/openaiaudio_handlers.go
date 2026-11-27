package openaiapi

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/speech"
	"github.com/tokenetic-ai/ai-hub/internal/speech/speechtext"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// handleV1Speech is OpenAI's text to speech: {model, input, voice,
// response_format, speed, stream_format}. "model" names a voice model's
// instance or preset; OpenAI's names (tts-1...) or none pick the first, and
// OpenAI's voices (alloy...) the model's first voice. "language" (not
// OpenAI's) sets the language; without it it is guessed. Without a
// response_format the answer is MP3, like OpenAI's (WAV without ffmpeg).
func (ws *V1API) handleV1Speech(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	if ws.Speech == nil {
		WriteAPIError(w, http.StatusNotFound, "model_not_found", "", "text to speech is off; an admin turns it on in Settings, Add-ons, Read aloud")
		return
	}
	var req struct {
		Model          string   `json:"model"`
		Input          string   `json:"input"`
		Voice          any      `json:"voice"`
		Language       string   `json:"language"`
		ResponseFormat string   `json:"response_format"`
		Speed          *float64 `json:"speed"`
		StreamFormat   string   `json:"stream_format"`
	}
	body, aerr := readAPIBody(w, r, httpx.MaxJSONBody)
	if aerr != nil {
		aerr.write(w)
		return
	}
	if err := json.Unmarshal(body, &req); err != nil {
		WriteAPIError(w, http.StatusBadRequest, "", "", "invalid json: "+err.Error())
		return
	}
	if strings.TrimSpace(req.Input) == "" {
		WriteAPIError(w, http.StatusBadRequest, "", "input", `"input" is required: the text to speak`)
		return
	}
	if utf8.RuneCountInString(req.Input) > speech.MaxSpeechInput {
		WriteAPIError(w, http.StatusBadRequest, "", "input", fmt.Sprintf(`"input" is over %d characters; split the text`, speech.MaxSpeechInput))
		return
	}
	format := strings.ToLower(req.ResponseFormat)
	if format == "" {
		format = "mp3" // OpenAI's default; WAV when ffmpeg isn't installed
	}
	if speechMIME[format] == "" {
		WriteAPIError(w, http.StatusBadRequest, "", "response_format", "response_format must be mp3, opus, aac, flac, wav or pcm")
		return
	}
	speed := 1.0
	if req.Speed != nil {
		speed = *req.Speed
	}
	if speed < 0.25 || speed > 4 {
		WriteAPIError(w, http.StatusBadRequest, "", "speed", "speed must be between 0.25 and 4.0")
		return
	}
	if req.StreamFormat != "" && req.StreamFormat != "audio" && req.StreamFormat != "sse" {
		WriteAPIError(w, http.StatusBadRequest, "", "stream_format", "stream_format must be audio or sse")
		return
	}
	sse := req.StreamFormat == "sse"
	model, aerr := ws.v1Voice(r.Context(), req.Model)
	if aerr != nil {
		aerr.write(w)
		return
	}
	// A custom voice is {"id": ...} in newer OpenAI clients.
	var voice string
	switch v := req.Voice.(type) {
	case string:
		voice = v
	case map[string]any:
		voice, _ = v["id"].(string)
	}
	if e, ok := ws.Speech.Pick(model); ok {
		if _, has := e.Voice(voice); !has && speech.OpenAIVoices[strings.ToLower(voice)] {
			voice = ""
		}
	}
	rs, err := ws.Speech.Prepare(model, voice, req.Language, speechtext.SpeechText(req.Input))
	if err != nil {
		speech.WriteSpeechErr(w, err)
		return
	}
	noteModel(r.Context(), rs.Entry.Name)
	// PCM at normal speed goes out part by part as it is spoken.
	if format == "pcm" && speed == 1 {
		ws.streamPCM(w, r, rs, sse)
		return
	}
	wavs := make([][]byte, 0, len(rs.Parts))
	for _, p := range rs.Parts {
		wav, err := ws.Speech.Speak(r.Context(), rs.Entry, rs.Voice, rs.Lang, p)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			speech.WriteSpeechErr(w, err)
			return
		}
		wavs = append(wavs, wav)
	}
	wav, err := speechtext.JoinWAVs(wavs)
	if err != nil {
		WriteAPIError(w, http.StatusBadGateway, "", "", rs.Entry.Name+" sent audio AI Hub can't join: "+err.Error())
		return
	}
	audio, mime := encodeSpeech(r.Context(), wav, format, speed)
	if sse {
		startSSE(w)
		sendSSE(w, "speech.audio.delta", map[string]any{"type": "speech.audio.delta", "audio": base64.StdEncoding.EncodeToString(audio)})
		sendSSE(w, "speech.audio.done", map[string]any{"type": "speech.audio.done", "usage": map[string]int{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}})
		return
	}
	h := w.Header()
	h.Set("Content-Type", mime)
	h.Set("Content-Length", strconv.Itoa(len(audio)))
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write(audio)
}

func (ws *V1API) streamPCM(w http.ResponseWriter, r *http.Request, rs speech.ReplySpeech, sse bool) {
	started := false
	for _, p := range rs.Parts {
		wav, err := ws.Speech.Speak(r.Context(), rs.Entry, rs.Voice, rs.Lang, p)
		if err == nil {
			var pcm []byte
			if pcm, err = wavToPCM(wav, pcmRate); err == nil {
				if !started {
					started = true
					if sse {
						startSSE(w)
					} else {
						w.Header().Set("Content-Type", speechMIME["pcm"])
						w.Header().Set("Cache-Control", "no-store")
						w.WriteHeader(http.StatusOK)
					}
				}
				if sse {
					sendSSE(w, "speech.audio.delta", map[string]any{"type": "speech.audio.delta", "audio": base64.StdEncoding.EncodeToString(pcm)})
				} else {
					_, _ = w.Write(pcm)
					if f, ok := w.(http.Flusher); ok {
						f.Flush()
					}
				}
				continue
			}
		}
		if r.Context().Err() != nil {
			return
		}
		if !started {
			speech.WriteSpeechErr(w, err)
			return
		}
		log.Printf("/v1/audio/speech: %v; the stream ends early", err)
		return
	}
	if sse && started {
		sendSSE(w, "speech.audio.done", map[string]any{"type": "speech.audio.done", "usage": map[string]int{"input_tokens": 0, "output_tokens": 0, "total_tokens": 0}})
	}
}

// hearsAudio asks llama-server's /props whether its model takes audio input,
// once per run.
func (ws *V1API) hearsAudio(ctx context.Context, inst *supervisor.Instance) bool {
	started := inst.StartedAt()
	if v, ok := ws.audioCaps.Load(inst.Conf.Name); ok && v.(audioCap).started.Equal(started) {
		return v.(audioCap).audio
	}
	p, err := inst.FetchProps(ctx)
	if err != nil {
		return false
	}
	ws.audioCaps.Store(inst.Conf.Name, audioCap{started, p.Audio})
	return p.Audio
}

// audioInstance picks the model for transcription and realtime: the named
// instance, else the fallback model, else the first running model that hears
// audio (has an audio projector).
func (ws *V1API) audioInstance(ctx context.Context, name string) (*supervisor.Instance, *apiError) {
	if inst := ws.findInstance(name); inst != nil {
		if !keyAllows(ctx, inst.Conf.Name) {
			return nil, noAccess(name)
		}
		if inst.Conf.Role == config.RoleImageGen || (inst.Conf.Role == config.RoleSpeech && !ws.speechOnLlama(inst.Conf.Name)) {
			return nil, apiErrf(http.StatusBadRequest, "model_not_supported", "%s can't hear audio; use a llama-server model with an audio projector", inst.Conf.Name)
		}
		if !ws.Mgr.Sched.Usable(inst) {
			return nil, readyErr(inst)
		}
		// A model that isn't loaded yet (load on request) is asked once it is
		// (transcribe).
		if inst.State() == supervisor.StateRunning && !ws.hearsAudio(ctx, inst) {
			return nil, notHearing(inst)
		}
		return inst, nil
	}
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
	for _, inst := range cands {
		if inst.Conf.Role != config.RoleImageGen && inst.State() == supervisor.StateRunning && keyAllows(ctx, inst.Conf.Name) && ws.hearsAudio(ctx, inst) {
			return inst, nil
		}
	}
	if keyRestricted(ctx) {
		return nil, apiErrf(http.StatusNotFound, "model_not_found", "none of the models this API key may use is running and can hear audio")
	}
	return nil, apiErrf(http.StatusNotFound, "model_not_found", "no running model can hear audio. Run a llama-server model with an audio projector (mmproj), such as Voxtral Mini 3B or Qwen2.5-Omni, to use /v1/audio/transcriptions, /v1/audio/translations and /v1/realtime")
}

func (ws *V1API) handleV1Transcriptions(w http.ResponseWriter, r *http.Request) {
	ws.transcribe(w, r, false)
}

func (ws *V1API) handleV1Translations(w http.ResponseWriter, r *http.Request) {
	ws.transcribe(w, r, true)
}

// transcribe is OpenAI's speech to text (and translation into English) on a
// llama-server model that hears audio: the audio goes in a chat message with
// an instruction. Timestamps (srt, vtt, verbose_json) are spread over the
// sentences by length, as the model gives none.
func (ws *V1API) transcribe(w http.ResponseWriter, r *http.Request, translate bool) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, MaxAudioUpload+1<<20)
	if err := r.ParseMultipartForm(8 << 20); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			WriteAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "file", fmt.Sprintf("the audio is over %d MB; split it", MaxAudioUpload>>20))
			return
		}
		WriteAPIError(w, http.StatusBadRequest, "", "", "send the audio as multipart/form-data in file, like OpenAI's audio.transcriptions: "+err.Error())
		return
	}
	defer r.MultipartForm.RemoveAll()
	fhs := r.MultipartForm.File["file"]
	if len(fhs) == 0 {
		WriteAPIError(w, http.StatusBadRequest, "", "file", "file is required: the audio to transcribe")
		return
	}
	f, err := fhs[0].Open()
	if err != nil {
		WriteAPIError(w, http.StatusBadRequest, "", "file", "reading file: "+err.Error())
		return
	}
	audio, err := io.ReadAll(io.LimitReader(f, MaxAudioUpload+1))
	f.Close()
	if err != nil {
		WriteAPIError(w, http.StatusBadRequest, "", "file", "reading file: "+err.Error())
		return
	}
	if len(audio) > MaxAudioUpload {
		WriteAPIError(w, http.StatusRequestEntityTooLarge, "request_too_large", "file", fmt.Sprintf("the audio is over %d MB; split it", MaxAudioUpload>>20))
		return
	}
	format := r.FormValue("response_format")
	switch format {
	case "":
		format = "json"
	case "json", "text", "srt", "verbose_json", "vtt", "diarized_json":
	default:
		WriteAPIError(w, http.StatusBadRequest, "", "response_format", "response_format must be json, text, srt, verbose_json or vtt")
		return
	}
	temp := 0.0
	if t := r.FormValue("temperature"); t != "" {
		if temp, err = strconv.ParseFloat(t, 64); err != nil || temp < 0 || temp > 1 {
			WriteAPIError(w, http.StatusBadRequest, "", "temperature", "temperature must be between 0 and 1")
			return
		}
	}
	lang := ""
	if !translate {
		lang = r.FormValue("language")
		if langs := formList(r, "languages"); lang == "" && len(langs) > 0 {
			lang = langs[0]
		}
	}
	keywords := formList(r, "keywords")
	inst, aerr := ws.audioInstance(r.Context(), r.FormValue("model"))
	if aerr != nil {
		aerr.write(w)
		return
	}
	noteModel(r.Context(), inst.Conf.Name)
	release, aerr := ws.holdModel(w, r, inst, "")
	if aerr != nil {
		aerr.write(w)
		return
	}
	defer release()
	if !ws.hearsAudio(r.Context(), inst) {
		notHearing(inst).write(w)
		return
	}
	data, kind, dur, aerr := prepareAudio(r.Context(), audio)
	if aerr != nil {
		aerr.write(w)
		return
	}
	stream := r.FormValue("stream") == "true" && (format == "json" || format == "text")
	task, spoken := "transcribe", lang
	if translate {
		task, spoken = "translate", "en"
	}
	// Without context to pass on, llama-server's own route does it best.
	if !translate && !stream && r.FormValue("prompt") == "" && len(keywords) == 0 {
		text, usage, ok, aerr := nativeTranscribe(r.Context(), inst, data, kind, lang, temp)
		if aerr != nil {
			if r.Context().Err() == nil {
				aerr.write(w)
			}
			return
		}
		if ok {
			if spoken == "" {
				spoken = speechtext.DetectLang(text)
			}
			writeTranscript(w, format, task, whisperLang(spoken), dur, temp, text, usage)
			return
		}
	}
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "user", "content": []map[string]any{
			{"type": "input_audio", "input_audio": map[string]string{"data": base64.StdEncoding.EncodeToString(data), "format": kind}},
			{"type": "text", "text": transcribeInstruction(translate, lang, r.FormValue("prompt"), keywords)},
		}}},
		"temperature":          temp,
		"stream":               stream,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
	})
	up, err := http.NewRequestWithContext(r.Context(), http.MethodPost, inst.BaseURL()+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		WriteAPIError(w, http.StatusInternalServerError, "", "", err.Error())
		return
	}
	up.Header.Set("Content-Type", "application/json")
	resp, err := llm.ClientWithTimeout(inst.UpstreamTimeout()).Do(up)
	if err != nil {
		if r.Context().Err() == nil {
			WriteAPIError(w, http.StatusBadGateway, "", "", fmt.Sprintf("couldn't reach %s: %v", inst.Conf.Name, err))
		}
		return
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		status := resp.StatusCode
		if status >= 500 {
			status = http.StatusBadGateway
		}
		WriteAPIError(w, status, "", "", fmt.Sprintf("%s couldn't transcribe the audio: %s", inst.Conf.Name, llm.UpstreamError(resp)))
		return
	}
	if stream {
		relayTranscript(w, resp.Body)
		return
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage tokenUsage `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<20)).Decode(&out); err != nil || len(out.Choices) == 0 {
		WriteAPIError(w, http.StatusBadGateway, "", "", inst.Conf.Name+" sent an answer AI Hub can't read")
		return
	}
	text := cleanTranscript(out.Choices[0].Message.Content)
	if spoken == "" {
		spoken = speechtext.DetectLang(text)
	}
	writeTranscript(w, format, task, whisperLang(spoken), dur, temp, text, out.Usage)
}

func (ws *V1API) AudioTranscript(id string) string {
	if v, ok := ws.audioReplies.Load(id); ok {
		if r := v.(audioReply); time.Now().Before(r.expires) {
			return r.transcript
		}
		ws.audioReplies.Delete(id)
	}
	return ""
}

// v1Voice is the voice model a /v1/audio/speech request names: an instance
// or preset the key may use; OpenAI's names (tts-1) or none pick the first
// of those.
func (ws *V1API) v1Voice(ctx context.Context, model string) (string, *apiError) {
	e, ok := ws.Speech.Pick(model)
	if model == "" || (!ok && (strings.HasPrefix(model, "tts-") || strings.HasSuffix(model, "-tts"))) {
		first, found := ws.firstVoice(ctx)
		if !found {
			if model == "" {
				model = "tts-1"
			}
			return "", noAccess(model)
		}
		return first.Name, nil
	}
	if (ok && !keyAllows(ctx, e.Name)) || (!ok && keyRestricted(ctx)) {
		return "", noAccess(model)
	}
	return model, nil
}

// firstVoice is the first voice model the request's key may use.
func (ws *V1API) firstVoice(ctx context.Context) (config.SpeechEntry, bool) {
	if ws.Speech == nil {
		return config.SpeechEntry{}, false
	}
	for _, e := range ws.Speech.Models {
		if keyAllows(ctx, e.Name) {
			return e, true
		}
	}
	return config.SpeechEntry{}, false
}

// speakReply reads text aloud with the first voice model the key may use
// (OpenAI's voice names get its first voice) in the chat audio format.
func (ws *V1API) speakReply(ctx context.Context, text string, ao *audioOut) ([]byte, *apiError) {
	if ws.Speech == nil {
		return nil, apiErrf(http.StatusBadRequest, "", "spoken replies need a voice model: an admin turns one on in Settings, Add-ons, Read aloud")
	}
	e, ok := ws.firstVoice(ctx)
	if !ok {
		return nil, apiErrf(http.StatusBadRequest, "", "spoken replies need a voice model, and this API key may use none")
	}
	voice := ao.voice
	if _, has := e.Voice(voice); !has {
		voice = ""
	}
	rs, err := ws.Speech.Prepare(e.Name, voice, "", speechtext.SpeechText(text))
	if err != nil {
		var se *config.SpeechError
		if errors.As(err, &se) && se.Status == http.StatusUnprocessableEntity {
			return nil, nil // nothing to say: no audio
		}
		return nil, apiErrf(http.StatusBadGateway, "", "%v", err)
	}
	wavs := make([][]byte, 0, len(rs.Parts))
	for _, p := range rs.Parts {
		wav, err := ws.Speech.Speak(ctx, rs.Entry, rs.Voice, rs.Lang, p)
		if err != nil {
			return nil, apiErrf(http.StatusBadGateway, "", "%v", err)
		}
		wavs = append(wavs, wav)
	}
	wav, err := speechtext.JoinWAVs(wavs)
	if err != nil {
		return nil, apiErrf(http.StatusBadGateway, "", "%s sent audio AI Hub can't join: %v", rs.Entry.Name, err)
	}
	format := chatAudioFormats[ao.format]
	audio, mime := encodeSpeech(ctx, wav, format, 1)
	if mime != speechMIME[format] {
		return nil, apiErrf(http.StatusBadGateway, "", "ffmpeg couldn't make %s audio; ask for wav or pcm16", ao.format)
	}
	return audio, nil
}

// addChatAudio turns each choice's reply into speech: message.audio holds
// it with its transcript, and content is null, as OpenAI answers.
func (ws *V1API) addChatAudio(ctx context.Context, c map[string]any, ao *audioOut) *apiError {
	choices, _ := c["choices"].([]any)
	for _, ch := range choices {
		choice, _ := ch.(map[string]any)
		msg, _ := choice["message"].(map[string]any)
		text, _ := msg["content"].(string)
		if msg == nil || strings.TrimSpace(text) == "" {
			continue
		}
		audio, aerr := ws.speakReply(ctx, text, ao)
		if aerr != nil {
			return aerr
		}
		if audio == nil {
			continue
		}
		id := "audio_" + randHex(12)
		now := time.Now()
		ws.audioReplies.Range(func(k, v any) bool {
			if now.After(v.(audioReply).expires) {
				ws.audioReplies.Delete(k)
			}
			return true
		})
		expires := now.Add(time.Hour)
		ws.audioReplies.Store(id, audioReply{transcript: text, expires: expires})
		msg["audio"] = map[string]any{"id": id, "data": base64.StdEncoding.EncodeToString(audio), "expires_at": expires.Unix(), "transcript": text}
		msg["content"] = nil
	}
	return nil
}
