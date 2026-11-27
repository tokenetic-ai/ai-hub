package app

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// fakeTika answers like Tika 4: /version and /rmeta/markdown.
type fakeTika struct {
	*httptest.Server
	mu      sync.Mutex
	headers http.Header
	body    []byte
	reply   func(w http.ResponseWriter, r *http.Request)
}

func newFakeTika(t *testing.T) *fakeTika {
	t.Helper()
	f := &fakeTika{}
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/version" {
			fmt.Fprint(w, "Apache Tika 4.2.0")
			return
		}
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.headers, f.body = r.Header.Clone(), b
		reply := f.reply
		f.mu.Unlock()
		if r.Method != http.MethodPut || r.URL.Path != "/rmeta/markdown" {
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if reply != nil {
			reply(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `[{"Content-Type":"application/vnd.openxmlformats-officedocument.wordprocessingml.document","tk:content":"# Report\n\nGot %d bytes"}]`, len(b))
	}))
	t.Cleanup(f.Close)
	return f
}

func (f *fakeTika) setReply(fn func(w http.ResponseWriter, r *http.Request)) {
	f.mu.Lock()
	f.reply = fn
	f.mu.Unlock()
}

func extractReq(ws *WebServer, body []byte, name string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/api/extract", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/pdf")
	req.Header.Set("X-File-Name", strings.ReplaceAll(name, " ", "%20"))
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, req)
	return rr
}

func TestExtractAPI(t *testing.T) {
	ws, _ := newTestServer(t)
	rr := extractReq(ws, []byte("%PDF"), "a.pdf")
	var e map[string]string
	json.Unmarshal(rr.Body.Bytes(), &e)
	if rr.Code != http.StatusServiceUnavailable || e["reason"] != "off" {
		t.Errorf("without Tika: %d %s", rr.Code, rr.Body)
	}

	f := newFakeTika(t)
	ws.Tika = tika.NewTikaClient(config.TikaConf{Enabled: true, URL: f.URL})
	rr = extractReq(ws, []byte("%PDF-1.7 hello"), "my report.pdf")
	var res tika.Extracted
	if err := json.Unmarshal(rr.Body.Bytes(), &res); err != nil || rr.Code != http.StatusOK || res.Text != "# Report\n\nGot 14 bytes" || res.Via != "tika" {
		t.Errorf("extract: %d %s", rr.Code, rr.Body)
	}

	rr = extractReq(ws, make([]byte, docs.MaxDocBytes+1), "huge.pdf")
	json.Unmarshal(rr.Body.Bytes(), &e)
	if rr.Code != http.StatusRequestEntityTooLarge || !strings.Contains(e["error"], "huge.pdf") {
		t.Errorf("too large: %d %s", rr.Code, rr.Body)
	}
	if rr := extractReq(ws, nil, "empty.pdf"); rr.Code != http.StatusBadRequest {
		t.Errorf("empty upload: %d", rr.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/extract", strings.NewReader("x"))
	req.Header.Set("Origin", "http://evil.example")
	rr = httptest.NewRecorder()
	ws.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Errorf("another site's page must not be able to post documents: %d", rr.Code)
	}
}

func TestStatusReportsDocuments(t *testing.T) {
	ws, _ := newTestServer(t)
	get := func() docStatus {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/status", nil))
		var s ServerStatus
		if err := json.Unmarshal(rr.Body.Bytes(), &s); err != nil {
			t.Fatal(err)
		}
		return s.Documents
	}
	if d := get(); d.Tika != nil || d.MaxDocBytes != docs.MaxDocBytes || d.MaxFiles != maxAttachments || d.MaxTotalBytes != maxAttachBytes {
		t.Errorf("without Tika: %+v", d)
	}
	f := newFakeTika(t)
	ws.Tika = tika.NewTikaClient(config.TikaConf{Enabled: true, URL: f.URL})
	if d := get(); d.Tika == nil || d.Tika.Checked {
		t.Errorf("the first status must not wait for Tika: %+v", d.Tika)
	}
	fakes.WaitFor(t, 3*time.Second, "background Tika check", func() bool { d := get(); return d.Tika.Checked && d.Tika.OK })
}

// TestTikaChangesOnlyThroughItsSection: the general settings call can't
// change where documents are sent; Settings' tika section and an import can.
func TestTikaChangesOnlyThroughItsSection(t *testing.T) {
	ws, cfg := newTestServer(t)
	req := httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"ngl":5,"tika":{"enabled":true,"url":"http://evil.example:9998"}}`))
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, req)
	if cfg.Tika != (config.TikaConf{}) {
		t.Errorf("settings API changed tika: %+v", cfg.Tika)
	}

	rr = postImport(t, ws, "server_bin: /bin/true\nallowed_hosts: [example.com]\ntika:\n  enabled: true\n  url: http://127.0.0.1:9998\n")
	if rr.Code != http.StatusOK || cfg.Tika != (config.TikaConf{Enabled: true, URL: "http://127.0.0.1:9998"}) {
		t.Errorf("an import sets the tika section: %d %s, tika %+v", rr.Code, rr.Body, cfg.Tika)
	}
	rr = postImport(t, ws, "server_bin: /bin/true\nallowed_hosts: [example.com]\n")
	if rr.Code != http.StatusOK || cfg.Tika != (config.TikaConf{}) {
		t.Errorf("an import without the tika section turns it off: %d %+v", rr.Code, cfg.Tika)
	}
}

func docAtt(name, mime, data, text, by string) map[string]any {
	return map[string]any{"kind": "file", "name": name, "mime": mime, "data": base64.StdEncoding.EncodeToString([]byte(data)), "text": text, "extract": by}
}

func TestChatSendsDocumentTextNotTheFile(t *testing.T) {
	rig := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		if body["stream"] != true {
			fakes.TitleReply(w, "Doc")
			return
		}
		sse(w, delta("content", "ok"), finalChunk, "[DONE]")
	})
	c := rig.newChat(t, `{}`)
	resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{
		"content": "What is the total?",
		"attachments": []map[string]any{
			docAtt("Счёт.pdf", "application/pdf", "%PDF-1.7 BINARY-ORIGINAL", "Total\u00a0due: 1,250.00 EUR\n```\nnot a fence\n```", "browser"),
			{"kind": "file", "name": "notes.txt", "data": base64.StdEncoding.EncodeToString([]byte("ctx=65536"))},
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	rig.waitReply(t, c.ID)
	rig.mu.Lock()
	sent := rig.bodies[0]
	rig.mu.Unlock()
	msgs := sent["messages"].([]any)
	text := msgs[len(msgs)-1].(map[string]any)["content"].(string)
	if strings.Contains(text, "BINARY-ORIGINAL") {
		t.Error("the original file must not reach the model")
	}
	if !strings.Contains(text, "Attached file Счёт.pdf (text extracted from the document):\n````\nTotal due: 1,250.00 EUR") {
		t.Errorf("document text not inlined in a long enough fence: %q", text)
	}
	if !strings.HasSuffix(text, "What is the total?") || strings.Index(text, "notes.txt") > strings.Index(text, "What is the total?") {
		t.Errorf("files should come before the question: %q", text)
	}

	d := rig.detail(t, c.ID)
	atts := d.Messages[0].Attachments
	if len(atts) != 2 || atts[0].Extract != "browser" || atts[0].TextSize == 0 || atts[0].Size != int64(len("%PDF-1.7 BINARY-ORIGINAL")) || atts[1].Extract != "" {
		t.Fatalf("attachment meta: %+v", atts)
	}
	get := func(q string) (*http.Response, string) {
		resp, b := rig.do(t, "GET", "/api/attachments/"+atts[0].ID+q, nil)
		return resp, string(b)
	}
	r, body := get("")
	if body != "%PDF-1.7 BINARY-ORIGINAL" || r.Header.Get("Content-Type") != "application/octet-stream" ||
		!strings.Contains(r.Header.Get("Content-Disposition"), "filename*=utf-8''%D0%A1%D1%87%D1%91%D1%82.pdf") || r.Header.Get("Content-Security-Policy") == "" {
		t.Errorf("original download: %v %q", r.Header, body)
	}
	r, body = get("?as=text")
	if !strings.HasPrefix(body, "Total due") || !strings.HasPrefix(r.Header.Get("Content-Type"), "text/plain") || !strings.HasPrefix(r.Header.Get("Content-Disposition"), "inline") {
		t.Errorf("text view: %v %q", r.Header, body)
	}
}

func TestDecodeAttachmentsRejectsBadDocuments(t *testing.T) {
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	text := func(s string) *string { return &s }
	for name, a := range map[string]sendAttachment{
		"unknown reader": {Kind: "file", Name: "a.pdf", Data: enc("x"), Text: text("t"), Extract: "magic"},
		"no text":        {Kind: "file", Name: "a.pdf", Data: enc("x"), Text: text(" \n\u00a0"), Extract: "tika"},
		"bad utf-8":      {Kind: "file", Name: "a.pdf", Data: enc("x"), Text: text("\xff\xfe"), Extract: "tika"},
		"too much text":  {Kind: "file", Name: "a.pdf", Data: enc("x"), Text: text(strings.Repeat("a", tika.MaxDocTextBytes+65<<10)), Extract: "tika"},
		"binary as text": {Kind: "file", Name: "a.bin", Data: enc("\xff\xd8\xff")},
	} {
		if _, err := decodeAttachments([]sendAttachment{a}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	big := enc(strings.Repeat("x", 23<<20))
	var three []sendAttachment
	for i := 0; i < 3; i++ {
		three = append(three, sendAttachment{Kind: "file", Name: "a.pdf", Data: big, Text: text("t"), Extract: "browser"})
	}
	if _, err := decodeAttachments(three); err == nil || !strings.Contains(err.Error(), "add up") {
		t.Errorf("three 23 MB documents should go over the per-message total: %v", err)
	}
}
