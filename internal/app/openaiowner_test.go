package app

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// TestV1StoredDataIsPerKey: what /v1 keeps (responses, conversations and
// their items, stored chat completions) belongs to the key that made it.
// Another key gets the same not-found as for an id that doesn't exist, for
// reading, listing, changing, deleting, adding to and continuing it.
func TestV1StoredDataIsPerKey(t *testing.T) {
	f := &respFake{}
	vr := newStateRig(t, f)
	vr.ws.Cfg.Mu.Lock()
	vr.ws.Cfg.APIKeys = []config.APIKey{{Name: "alice", Key: "sk-alice-0123456789"}, {Name: "bob", Key: "sk-bob-0123456789"}}
	vr.ws.Cfg.Mu.Unlock()
	alice := map[string]string{"Authorization": "Bearer sk-alice-0123456789"}
	bob := map[string]string{"Authorization": "Bearer sk-bob-0123456789"}

	// Alice's things.
	resp, b := vr.req(t, "POST", "/v1/responses", `{"model":"c","input":"my name is Zorbal"}`, alice)
	respID, _ := decode(t, b)["id"].(string)
	if resp.StatusCode != http.StatusOK || respID == "" {
		t.Fatalf("alice's response: %d %s", resp.StatusCode, b)
	}
	_, b = vr.req(t, "POST", "/v1/responses", `{"model":"c","input":"later","background":true}`, alice)
	bgID, _ := decode(t, b)["id"].(string)
	fakes.WaitFor(t, 3*time.Second, "background done", func() bool {
		_, b := vr.req(t, "GET", "/v1/responses/"+bgID, "", alice)
		return decode(t, b)["status"] == "completed"
	})
	_, b = vr.req(t, "POST", "/v1/conversations", `{"items":[{"type":"message","role":"user","content":"my colour is teal"}]}`, alice)
	convID, _ := decode(t, b)["id"].(string)
	_, b = vr.req(t, "GET", "/v1/conversations/"+convID+"/items", "", alice)
	itemID, _ := decode(t, b)["data"].([]any)[0].(map[string]any)["id"].(string)
	resp, b = vr.req(t, "POST", "/v1/chat/completions", `{"model":"c","store":true,"messages":[{"role":"user","content":"hey"}]}`, alice)
	chatID, _ := decode(t, b)["id"].(string)
	if convID == "" || itemID == "" || chatID == "" || resp.StatusCode != http.StatusOK {
		t.Fatalf("alice's conversation %q, item %q, completion %q: %s", convID, itemID, chatID, b)
	}

	// Bob sees none of it, and can't change it: he gets what an id that
	// doesn't exist gets.
	for _, c := range []struct{ method, path, body string }{
		{"GET", "/v1/responses/" + respID, ""},
		{"GET", "/v1/responses/" + respID + "/input_items", ""},
		{"GET", "/v1/responses/" + bgID, ""},
		{"POST", "/v1/responses/" + bgID + "/cancel", ""},
		{"DELETE", "/v1/responses/" + respID, ""},
		{"POST", "/v1/responses", `{"model":"c","previous_response_id":"` + respID + `","input":"what's my name?"}`},
		{"GET", "/v1/conversations/" + convID, ""},
		{"POST", "/v1/conversations/" + convID, `{"metadata":{"a":"b"}}`},
		{"GET", "/v1/conversations/" + convID + "/items", ""},
		{"GET", "/v1/conversations/" + convID + "/items/" + itemID, ""},
		{"POST", "/v1/conversations/" + convID + "/items", `{"items":[{"role":"user","content":"x"}]}`},
		{"DELETE", "/v1/conversations/" + convID + "/items/" + itemID, ""},
		{"DELETE", "/v1/conversations/" + convID, ""},
		{"POST", "/v1/responses", `{"model":"c","conversation":"` + convID + `","input":"what colour?"}`},
		{"POST", "/v1/responses", `{"model":"c","input":[{"type":"item_reference","id":"` + itemID + `"}]}`},
		{"GET", "/v1/chat/completions/" + chatID, ""},
		{"GET", "/v1/chat/completions/" + chatID + "/messages", ""},
		{"POST", "/v1/chat/completions/" + chatID, `{"metadata":{"a":"b"}}`},
		{"DELETE", "/v1/chat/completions/" + chatID, ""},
	} {
		// The same request for ids nobody has is the answer to match.
		none := strings.NewReplacer(respID, "resp_none", bgID, "resp_none2", convID, "conv_none", itemID, "msg_none", chatID, "chatcmpl-none")
		want, wb := vr.req(t, c.method, none.Replace(c.path), none.Replace(c.body), bob)
		resp, b := vr.req(t, c.method, c.path, c.body, bob)
		if resp.StatusCode != want.StatusCode || want.StatusCode < 400 {
			t.Errorf("bob %s %s %s: %d %s, want %d like an unknown id (%s)", c.method, c.path, c.body, resp.StatusCode, b, want.StatusCode, wb)
		}
		if strings.Contains(string(b), "teal") || strings.Contains(string(b), "Zorbal") {
			t.Errorf("bob %s %s: alice's text leaked: %s", c.method, c.path, b)
		}
	}
	if _, b := vr.req(t, "GET", "/v1/chat/completions", "", bob); len(decode(t, b)["data"].([]any)) != 0 {
		t.Errorf("bob lists alice's completions: %s", b)
	}

	// Alice still has all of it.
	for _, p := range []string{"/v1/responses/" + respID, "/v1/responses/" + bgID, "/v1/conversations/" + convID, "/v1/conversations/" + convID + "/items/" + itemID, "/v1/chat/completions/" + chatID} {
		if resp, b := vr.req(t, "GET", p, "", alice); resp.StatusCode != http.StatusOK {
			t.Errorf("alice GET %s: %d %s", p, resp.StatusCode, b)
		}
	}
	if _, b := vr.req(t, "GET", "/v1/chat/completions", "", alice); len(decode(t, b)["data"].([]any)) != 1 {
		t.Errorf("alice's list: %s", b)
	}
	if resp, b := vr.req(t, "POST", "/v1/responses", `{"model":"c","input":[{"type":"item_reference","id":"`+itemID+`"}]}`, alice); resp.StatusCode != http.StatusOK {
		t.Errorf("alice refers to her item: %d %s", resp.StatusCode, b)
	}
	if resp, b := vr.req(t, "POST", "/v1/responses", `{"model":"c","previous_response_id":"`+respID+`","input":"what's my name?"}`, alice); resp.StatusCode != http.StatusOK {
		t.Errorf("alice continues her response: %d %s", resp.StatusCode, b)
	}
	if resp, b := vr.req(t, "DELETE", "/v1/conversations/"+convID, "", alice); resp.StatusCode != http.StatusOK {
		t.Errorf("alice deletes her conversation: %d %s", resp.StatusCode, b)
	}
}
