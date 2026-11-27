package app

import (
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// handleDescribe sends one image to the reader: POST the image as the body,
// its type as Content-Type.
func (ws *WebServer) handleDescribe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if ws.reader == nil {
		writeExtractErr(w, http.StatusServiceUnavailable, "off", "The image reader is off; an admin turns it on in Settings, Add-ons.")
		return
	}
	mime := tika.MediaType(r.Header.Get("Content-Type"))
	if !imageMimes[mime] {
		writeExtractErr(w, http.StatusUnsupportedMediaType, "unreadable", "Images must be PNG, JPEG, GIF or WebP.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxImageBytes)
	data, err := io.ReadAll(r.Body)
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeExtractErr(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("The image is over %d MB.", maxImageBytes>>20))
		return
	case err != nil:
		writeExtractErr(w, http.StatusBadRequest, "unreadable", "reading the upload: "+err.Error())
		return
	case len(data) == 0:
		writeExtractErr(w, http.StatusBadRequest, "unreadable", "The image is empty.")
		return
	}
	res, err := ws.reader.Describe(r.Context(), data, mime)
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
