package app

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/enhancer"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// handleEnhance expands a short image prompt: POST {"prompt", "model" (the
// image model it is for), "size", "images": [{"mime", "data" (base64)}]}.
// Images make it an edit, and only go along when the model edits.
func (ws *WebServer) handleEnhance(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ws.enhancer == nil {
		writeExtractErr(w, http.StatusServiceUnavailable, "off", "The prompt enhancer is off; an admin turns it on in Settings, Add-ons.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxChatSendBody)
	var in struct {
		Prompt string `json:"prompt"`
		Model  string `json:"model"`
		Size   string `json:"size"`
		Images []struct {
			Mime string `json:"mime"`
			Data []byte `json:"data"`
		} `json:"images"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeExtractErr(w, http.StatusRequestEntityTooLarge, "too_large", "The attached images are too large to send.")
			return
		}
		writeExtractErr(w, http.StatusBadRequest, "unreadable", "invalid json: "+err.Error())
		return
	}
	prompt := strings.TrimSpace(in.Prompt)
	switch {
	case prompt == "":
		writeExtractErr(w, http.StatusBadRequest, "empty", "Write a short prompt first; Enhance adds the details.")
		return
	case len(prompt) > enhancer.MaxEnhanceInput || !utf8.ValidString(prompt):
		writeExtractErr(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("Enhance takes a prompt of up to %d KB of UTF-8 text.", enhancer.MaxEnhanceInput>>10))
		return
	case len(in.Images) > maxAttachments:
		writeExtractErr(w, http.StatusBadRequest, "too_many", fmt.Sprintf("Enhance takes at most %d images.", maxAttachments))
		return
	}
	req := enhancer.EnhanceReq{Prompt: prompt}
	edits := true
	if ws.ImageGen != nil {
		if e, ok := ws.ImageGen.Model(in.Model); ok && e.Preset.Edit == config.EditNone {
			edits = false
		}
	}
	for _, img := range in.Images {
		if !edits {
			break
		}
		if !imageMimes[img.Mime] || len(img.Data) == 0 || len(img.Data) > maxImageBytes {
			writeExtractErr(w, http.StatusBadRequest, "unreadable", fmt.Sprintf("Images must be PNG, JPEG, GIF or WebP, up to %d MB.", maxImageBytes>>20))
			return
		}
		req.Images = append(req.Images, enhancer.EnhanceImage{Mime: img.Mime, Data: img.Data})
	}
	if len(req.Images) == 0 {
		req.Canvas = enhancer.CanvasRatio(in.Size)
	}
	res, err := ws.enhancer.Enhance(r.Context(), req)
	var ee *tika.ExtractError
	switch {
	case errors.As(err, &ee):
		writeExtractErr(w, ee.Status, ee.Reason, ee.Msg)
	case err != nil:
		writeExtractErr(w, http.StatusBadGateway, "unreachable", err.Error())
	default:
		httpx.WriteJSON(w, http.StatusOK, res)
	}
}
