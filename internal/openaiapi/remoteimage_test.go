package openaiapi

import (
	"strings"
	"testing"
)

// esc turns each U+ in s into a JSON \u escape, so the bodies below hold
// real escapes however this file is written.
func esc(s string) string { return strings.ReplaceAll(s, "U+", "\x5cu") }

// TestRemoteImageSeesEscapedKeys: JSON may spell a key with \u escapes,
// which llama-server reads like the plain key, so the check must too; a
// body it can't read while it might name a link doesn't go through.
func TestRemoteImageSeesEscapedKeys(t *testing.T) {
	for name, body := range map[string]string{
		"plain":           `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://10.0.0.1/a.png"}}]}]}`,
		"escaped key":     esc(`{"messages":[{"role":"user","content":[{"type":"image_url","imageU+005furl":{"url":"http://10.0.0.1/a.png"}}]}]}`),
		"escaped url":     esc(`{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"U+0075rl":"http://10.0.0.1/a.png"}}]}]}`),
		"all escaped":     esc(`{"input":[{"role":"user","content":[{"type":"input_image","U+0069U+006dU+0061U+0067U+0065U+005fU+0075U+0072U+006c":"https://example.com/a.png"}]}]}`),
		"escaped source":  esc(`{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"U+0075rl","U+0075rl":"http://10.0.0.1/x.png"}}]}]}`),
		"broken with url": `{"messages":[{"image_url":{"url":"http://10.0.0.1/a.png"}}]} trailing`,
	} {
		if strings.HasPrefix(name, "escaped") || name == "all escaped" {
			if !strings.Contains(body, "\x5cu00") {
				t.Fatalf("%s holds no escape: %s", name, body)
			}
		}
		if p := remoteImageProblem([]byte(body)); p == "" {
			t.Errorf("%s: passed", name)
		}
	}
	for name, body := range map[string]string{
		"data url":       esc(`{"messages":[{"role":"user","content":[{"type":"image_url","imageU+005furl":{"url":"data:image/png;base64,iVBORw0KGgo="}}]}]}`),
		"no images":      esc(`{"messages":[{"role":"user","content":"cafU+00e9"}]}`),
		"broken, no url": `{"messages": [`,
	} {
		if p := remoteImageProblem([]byte(body)); p != "" {
			t.Errorf("%s: %s", name, p)
		}
	}
	if p := remoteImageProblem([]byte(`{"image_url":"https://example.com/a.png"}`)); !strings.Contains(p, "data: URL") {
		t.Errorf("message: %q", p)
	}
}
