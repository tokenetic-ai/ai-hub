package app

import (
	"net/http"
	"strings"
	"testing"
)

// TestImageLinksAreRefused: a model server would fetch an image named by a
// link from this machine, so /v1 (and the instance test chat) take images
// only inline, as data: URLs.
func TestImageLinksAreRefused(t *testing.T) {
	vr := newV1Rig(t, nil)
	for name, c := range map[string]struct{ path, body string }{
		"chat image_url":      {"/v1/chat/completions", `{"model":"c","messages":[{"role":"user","content":[{"type":"text","text":"what's this?"},{"type":"image_url","image_url":{"url":"http://192.168.1.1/admin.png"}}]}]}`},
		"chat image_url text": {"/v1/chat/completions", `{"model":"c","messages":[{"role":"user","content":[{"type":"image_url","image_url":"https://example.com/a.png"}]}]}`},
		"responses image":     {"/v1/responses", `{"model":"c","input":[{"role":"user","content":[{"type":"input_image","image_url":"https://example.com/a.png"}]}]}`},
		"anthropic image":     {"/v1/messages", `{"model":"c","max_tokens":10,"messages":[{"role":"user","content":[{"type":"image","source":{"type":"url","url":"http://10.0.0.1/x.png"}}]}]}`},
		"instance test chat":  {"/api/instances/c/chat", `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://169.254.169.254/latest"}}]}]}`},
	} {
		n := vr.nCalls()
		resp, b := vr.req(t, "POST", c.path, c.body, nil)
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), "data: URL") {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
		if vr.nCalls() != n {
			t.Errorf("%s: reached the model server", name)
		}
	}
	// Inline images, and schemas that only mention image_url, go through.
	for name, body := range map[string]string{
		"data url": `{"model":"c","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`,
		"a schema": `{"model":"c","messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object","properties":{"image_url":{"type":"string","description":"https://example.com"}}}}}]}`,
	} {
		if resp, b := vr.req(t, "POST", "/v1/chat/completions", body, nil); resp.StatusCode != http.StatusOK {
			t.Errorf("%s: %d %s", name, resp.StatusCode, b)
		}
	}
}
