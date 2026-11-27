package app

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/reader"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// Documents (PDF, Word, Excel...) attached in the chat are stored as the
// original file plus its text; only the text goes to the model. Tika reads
// them when config.yaml has a tika section, the browser otherwise or when
// Tika is down. Either way the browser sends the text with the message.
const (
	maxAttachBytes = 64 << 20 // every attachment of one message, originals and text
)

type docStatus struct {
	Tika *tikaStatus `json:"tika"` // nil: not set up, the browser reads documents
	// Images is the image reader; nil when image_recognition is off.
	Images        *reader.ReaderStatus `json:"images"`
	MaxDocBytes   int                  `json:"max_doc_bytes"`
	MaxTextBytes  int                  `json:"max_text_bytes"`
	MaxImageBytes int                  `json:"max_image_bytes"`
	MaxFiles      int                  `json:"max_files"`
	MaxTotalBytes int                  `json:"max_total_bytes"`
}

type tikaStatus struct {
	URL     string `json:"url"`
	Checked bool   `json:"checked"`
	OK      bool   `json:"ok"`
	Version string `json:"version,omitempty"`
	Error   string `json:"error,omitempty"`
}

func (ws *WebServer) docStatus() docStatus {
	d := docStatus{MaxDocBytes: docs.MaxDocBytes, MaxTextBytes: tika.MaxDocTextBytes, MaxImageBytes: maxImageBytes, MaxFiles: maxAttachments, MaxTotalBytes: maxAttachBytes}
	if ws.Tika != nil {
		st := ws.Tika.Status()
		d.Tika = &tikaStatus{URL: ws.Tika.Shown, Checked: !st.At.IsZero(), OK: st.OK, Version: st.Version, Error: st.Err}
	}
	if ws.reader != nil {
		st := ws.reader.Status()
		d.Images = &st
	}
	return d
}

func writeExtractErr(w http.ResponseWriter, status int, reason, msg string) {
	httpx.WriteJSON(w, status, map[string]string{"error": msg, "reason": reason})
}

// handleExtract reads one document with Tika: POST the file as the body,
// its type as Content-Type and its URL-escaped name in X-File-Name.
func (ws *WebServer) handleExtract(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	name, err := url.PathUnescape(r.Header.Get("X-File-Name"))
	if err != nil || strings.TrimSpace(name) == "" {
		name = "the document"
	}
	name = textx.TruncateRunes(strings.TrimSpace(name), 120)
	if ws.Tika == nil {
		writeExtractErr(w, http.StatusServiceUnavailable, "off", "Tika isn't set up on this server; the browser reads documents itself.")
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, docs.MaxDocBytes)
	data, err := io.ReadAll(r.Body)
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		writeExtractErr(w, http.StatusRequestEntityTooLarge, "too_large", fmt.Sprintf("%s is over %d MB. Attach a smaller document.", name, docs.MaxDocBytes>>20))
		return
	case err != nil:
		writeExtractErr(w, http.StatusBadRequest, "unreadable", "reading the upload: "+err.Error())
		return
	case len(data) == 0:
		writeExtractErr(w, http.StatusBadRequest, "unreadable", name+" is empty.")
		return
	}
	res, err := ws.Tika.Extract(r.Context(), data, name, r.Header.Get("Content-Type"))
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
