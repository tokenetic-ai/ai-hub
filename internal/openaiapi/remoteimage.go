package openaiapi

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// A model server would fetch an image named by a link itself, from this
// machine: for whoever can call /v1, a way into the home network or out to
// anywhere. So no body that names one reaches it: images go inline, as a
// base64 data: URL, as the chat page and most apps send them (file_url is
// refused the same way). This is checked at the doors to llama-server
// (postLlama, ForwardLlama), so a route added later is covered too, on the
// body as decoded, escapes and all. The
// Realtime API is a WebSocket relay; there llama-server's own refusal of
// private addresses applies, which extra_args can't turn off.

// remoteImageProblem says why body can't go to a model server: it names an
// image by a link instead of inline (an image_url, as Chat Completions'
// {"url": ...} or the Responses API's string, or an Anthropic image source of
// type url), or it might and can't be read to tell. "" when it can go.
func remoteImageProblem(body []byte) string {
	// Only a body with "url" in it can name a link. JSON may spell a key with
	// \u escapes ("\u0075rl"), which llama-server reads as the plain key, so
	// a body with any \u escape is read too.
	if !bytes.Contains(body, []byte("url")) && !bytes.Contains(body, []byte(`\u`)) {
		return ""
	}
	var v any
	if err := json.Unmarshal(body, &v); err != nil {
		// What can't be checked doesn't go (every route reads its body
		// first, so this is a body only llama-server might read).
		return "AI Hub couldn't read the request's JSON to check its images: " + err.Error()
	}
	if u := findRemoteImage(v); u != "" {
		return remoteImageMsg(u)
	}
	return ""
}

func findRemoteImage(v any) string {
	switch t := v.(type) {
	case map[string]any:
		if u := imageLink(t); u != "" {
			return u
		}
		for _, c := range t {
			if u := findRemoteImage(c); u != "" {
				return u
			}
		}
	case []any:
		for _, c := range t {
			if u := findRemoteImage(c); u != "" {
				return u
			}
		}
	}
	return ""
}

// imageLink is the address of the image part m when it isn't inline.
func imageLink(m map[string]any) string {
	var u string
	switch iu := m["image_url"].(type) {
	case string:
		u = iu
	case map[string]any:
		u, _ = iu["url"].(string)
	}
	if src, ok := m["source"].(map[string]any); ok && m["type"] == "image" && src["type"] == "url" {
		u, _ = src["url"].(string)
	}
	if u = strings.TrimSpace(u); u == "" || strings.HasPrefix(strings.ToLower(u), "data:") {
		return ""
	}
	return u
}

func remoteImageMsg(u string) string {
	return "AI Hub doesn't fetch images from links (" + textx.TruncateRunes(u, 80) + "); send each image inline as a base64 data: URL"
}

func remoteImageErr(problem string) *apiError {
	return apiErrf(http.StatusBadRequest, "", "%s", problem)
}
