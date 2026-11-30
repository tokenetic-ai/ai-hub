package app

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime/multipart"
	"net/http"
	"regexp"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// maxDictation is the largest recording the chat's microphone sends: about
// five minutes of 16 kHz mono WAV, which the page makes (it stops at two).
const maxDictation = 10 << 20

var langParam = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})?$`)

// handleTranscribe is the chat's microphone: POST a WAV recording (the page
// converts whatever the browser recorded), get {"text"} back. It runs on a
// model on this machine that hears speech, never a cloud one, through the
// same code as /v1/audio/transcriptions. Every signed-in user may use it.
func (ws *WebServer) handleTranscribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDictation)
	audio, err := io.ReadAll(r.Body)
	if err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			http.Error(w, "The recording is too long. Keep it under two minutes.", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "reading the recording: "+err.Error(), http.StatusBadRequest)
		return
	}
	if len(audio) < 44 || string(audio[:4]) != "RIFF" || string(audio[8:12]) != "WAVE" {
		http.Error(w, "Send the recording as WAV.", http.StatusBadRequest)
		return
	}
	lang := r.URL.Query().Get("lang")
	if lang != "" && !langParam.MatchString(lang) {
		http.Error(w, "lang must be a language code such as en or de", http.StatusBadRequest)
		return
	}
	inst := ws.LocalHearing(r.Context(), true)
	if inst == nil {
		http.Error(w, "No model here can hear speech yet. An admin can add one that does (see the chat guide).", http.StatusConflict)
		return
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, _ := mw.CreateFormFile("file", "speech.wav")
	fw.Write(audio)
	mw.WriteField("model", inst.Conf.Name)
	mw.WriteField("response_format", "json")
	if lang != "" {
		mw.WriteField("language", strings.ToLower(lang))
	}
	mw.Close()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, "/v1/audio/transcriptions", &body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := &bufferedResponse{header: http.Header{}, code: http.StatusOK}
	ws.ServeTranscription(rec, req)
	if r.Context().Err() != nil {
		return
	}
	if rec.code != http.StatusOK {
		var e struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		msg := "The model couldn't turn the recording into text."
		if json.Unmarshal(rec.body.Bytes(), &e) == nil && e.Error.Message != "" {
			msg = e.Error.Message
		}
		code := rec.code
		if code >= 500 {
			code = http.StatusBadGateway
		}
		http.Error(w, msg, code)
		return
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(rec.body.Bytes(), &out); err != nil {
		http.Error(w, "The model sent an answer AI Hub can't read.", http.StatusBadGateway)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"text": strings.TrimSpace(out.Text), "model": inst.Conf.Name})
}

// bufferedResponse keeps a handler's answer to pass on in other words.
type bufferedResponse struct {
	header http.Header
	code   int
	body   bytes.Buffer
}

func (b *bufferedResponse) Header() http.Header         { return b.header }
func (b *bufferedResponse) Write(p []byte) (int, error) { return b.body.Write(p) }
func (b *bufferedResponse) WriteHeader(code int)        { b.code = code }
