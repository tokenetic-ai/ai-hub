package tika

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestCleanDocText(t *testing.T) {
	in := "Title\r\n\r\n\r\n\r\nline\u00a0one \t\nUNIQUE\u00adMARKER\x00\x07 end\u200b\fnext page\n\n\n"
	got, cut := CleanDocText(in, true)
	want := "Title\n\nline one\nUNIQUE-MARKER end\nnext page"
	if got != want || cut {
		t.Errorf("pdf: got %q (cut %v), want %q", got, cut, want)
	}
	if got, _ := CleanDocText("co\u00adop", false); got != "coop" {
		t.Errorf("outside PDFs a soft hyphen is invisible and dropped, got %q", got)
	}

	long := strings.Repeat("ж", MaxDocTextBytes) // 2 bytes per rune: twice the limit
	got, cut = CleanDocText(long, false)
	if !cut || len(got) > MaxDocTextBytes || !utf8.ValidString(got) || !strings.HasSuffix(got, DocCutNote) {
		t.Errorf("long text: cut %v, %d bytes, valid %v", cut, len(got), utf8.ValidString(got))
	}
}

// The 3.x and 4.x lines of Tika name their metadata differently.
func TestParseRmetaBothKeyStyles(t *testing.T) {
	v3 := `[{"Content-Type":"application/pdf","xmpTPg:NPages":"3","X-TIKA:content":"Page one\u00a0text\n\n\n\nPage two"},
	        {"Content-Type":"image/jpeg","resourceName":"/docProps/thumbnail.jpeg","X-TIKA:content":"/docProps/thumbnail.jpeg  ","X-TIKA:embedded_resource_path":"/thumbnail.jpeg"},
	        {"Content-Type":"text/plain","X-TIKA:content":"inside the zip","X-TIKA:embedded_resource_path":"/readme.txt"}]`
	v4 := `[{"Content-Type":"application/pdf","xmpTPg:NPages":"3","tk:content":"Page one\u00a0text\n\n\n\nPage two"},
	        {"Content-Type":"image/jpeg","tk:resource-name":"/docProps/thumbnail.jpeg","tk:content":"/docProps/thumbnail.jpeg  \n","tk:embedded-resource-path":"/thumbnail.jpeg"},
	        {"Content-Type":"text/plain","tk:content":"inside the zip","tk:embedded-resource-path":"/readme.txt"}]`
	for name, body := range map[string]string{"3.x": v3, "4.x": v4} {
		res, err := parseRmeta([]byte(body), "a.pdf")
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		want := "Page one text\n\nPage two\n\n[Embedded file readme.txt]\ninside the zip"
		if res.Text != want || res.Pages != 3 || res.Type != "application/pdf" || res.Via != "tika" || res.Truncated {
			t.Errorf("%s: %+v", name, res)
		}
	}

	for _, tc := range []struct{ body, reason string }{
		{`[{"Content-Type":"application/pdf","pdf:encrypted":"true","tk:exception:container-exception":"org.apache.tika.exception.EncryptedDocumentException: Unable to process: document is encrypted\n\tat x"}]`, "encrypted"},
		{`[{"Content-Type":"application/pdf","X-TIKA:encrypted":"true"}]`, "encrypted"},
		{`[{"Content-Type":"application/msword","X-TIKA:EXCEPTION:container_exception":"org.apache.poi.openxml4j.exceptions.NotOfficeXmlFileException: No valid entries or contents found\n\tat y"}]`, "unreadable"},
		{`not json`, "unreadable"},
		{`[]`, "unreadable"},
	} {
		_, err := parseRmeta([]byte(tc.body), "x.doc")
		var ee *ExtractError
		if !errors.As(err, &ee) || ee.Reason != tc.reason {
			t.Errorf("%s: got %v, want reason %s", tc.body, err, tc.reason)
		}
		if ee != nil && ee.Reason == "unreadable" && strings.Contains(ee.Msg, "org.apache") {
			t.Errorf("Java class names should not reach the user: %q", ee.Msg)
		}
	}

	res, err := parseRmeta([]byte(`[{"Content-Type":"application/pdf","xmpTPg:NPages":"1"}]`), "scan.pdf")
	if err != nil || res.Text != "" || res.Pages != 1 {
		t.Errorf("a scan has no text and no error, so the browser can offer page images: %+v %v", res, err)
	}
	res, _ = parseRmeta([]byte(`[{"Content-Type":"text/plain","X-TIKA:content":"abc","X-TIKA:EXCEPTION:write_limit_reached":"true"}]`), "x.txt")
	if !res.Truncated {
		t.Error("Tika's write limit means the text was cut")
	}
}

func TestTikaClientExtract(t *testing.T) {
	f := newFakeTika(t)
	tc := NewTikaClient(config.TikaConf{Enabled: true, URL: f.URL + "/"})
	if tc.http.Transport.(*http.Transport).Proxy != nil {
		t.Error("documents must not go through a proxy taken from the environment")
	}
	res, err := tc.Extract(context.Background(), []byte("PK fake docx"), "Отчёт за год.DOCX", "application/vnd.openxmlformats-officedocument.wordprocessingml.document; charset=x")
	if err != nil || res.Text != "# Report\n\nGot 12 bytes" {
		t.Fatalf("extract: %+v %v", res, err)
	}
	f.mu.Lock()
	h := f.headers
	f.mu.Unlock()
	if h.Get("Content-Disposition") != `attachment; filename="document.docx"` {
		t.Errorf("Tika should get only the extension, not the user's file name: %q", h.Get("Content-Disposition"))
	}
	if h.Get("Content-Type") != "application/vnd.openxmlformats-officedocument.wordprocessingml.document" || h.Get("writeLimit") == "" {
		t.Errorf("headers: %v", h)
	}
	if st := tc.Status(); !st.OK {
		t.Errorf("a successful read means Tika is up: %+v", st)
	}

	f.setReply(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "java.lang.OutOfMemoryError: heap\n\tat ...", http.StatusInternalServerError)
	})
	_, err = tc.Extract(context.Background(), []byte("x"), "a.pdf", "")
	var ee *ExtractError
	if !errors.As(err, &ee) || ee.Status != http.StatusBadGateway || strings.Contains(ee.Msg, "\tat") {
		t.Errorf("a Tika error should be a short 502: %v", err)
	}

	// Never follow a redirect: the document would be sent somewhere else.
	var elsewhere atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { elsewhere.Add(1) }))
	defer other.Close()
	f.setReply(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, other.URL+"/rmeta/markdown", http.StatusTemporaryRedirect)
	})
	if _, err := tc.Extract(context.Background(), []byte("x"), "a.pdf", ""); err == nil || elsewhere.Load() != 0 {
		t.Errorf("a redirect is not an answer and must not be followed: %v, %d hits", err, elsewhere.Load())
	}

	slow := NewTikaClient(config.TikaConf{Enabled: true, URL: f.URL, Timeout: config.Duration{Duration: 50 * time.Millisecond}})
	f.setReply(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(2 * time.Second):
		}
	})
	_, err = slow.Extract(context.Background(), []byte("x"), "big.pdf", "")
	if !errors.As(err, &ee) || ee.Reason != "timeout" || !strings.Contains(ee.Msg, "big.pdf") {
		t.Errorf("timeout: %v", err)
	}

	// The user removed the file: no error to show, just stop.
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(30 * time.Millisecond); cancel() }()
	if _, err := tc.Extract(ctx, []byte("x"), "a.pdf", ""); !errors.Is(err, context.Canceled) {
		t.Errorf("cancel: %v", err)
	}

	f.Close()
	_, err = tc.Extract(context.Background(), []byte("x"), "a.pdf", "")
	if !errors.As(err, &ee) || ee.Reason != "unreachable" {
		t.Errorf("Tika down: %v", err)
	}
	if st := tc.Status(); st.OK || st.Err == "" {
		t.Errorf("a failed request should mark Tika down: %+v", st)
	}
}

func TestTikaProbeHidesPassword(t *testing.T) {
	f := newFakeTika(t)
	tc := NewTikaClient(config.TikaConf{Enabled: true, URL: strings.Replace(f.URL, "http://", "http://user:hunter2@", 1)})
	if strings.Contains(tc.Shown, "hunter2") {
		t.Errorf("the password must not be shown: %s", tc.Shown)
	}
	if st := tc.ProbeNow(); !st.OK || st.Version != "Apache Tika 4.2.0" {
		t.Errorf("probe: %+v", st)
	}
	if NewTikaClient(config.TikaConf{URL: f.URL}) != nil {
		t.Error("a tika section with enabled: false must not be used")
	}
}

// TestRealTika runs the client against a real Tika. Start one with
// docker run -p 127.0.0.1:9998:9998 apache/tika:4.2.0, then set LM_TIKA_URL.
func TestRealTika(t *testing.T) {
	base := os.Getenv("LM_TIKA_URL")
	if base == "" {
		t.Skip("set LM_TIKA_URL to test against a real Tika")
	}
	tc := NewTikaClient(config.TikaConf{Enabled: true, URL: base})
	if st := tc.ProbeNow(); !st.OK {
		t.Fatalf("Tika at %s: %+v", base, st)
	}
	var buf bytes.Buffer
	z := zip.NewWriter(&buf)
	for name, body := range map[string]string{
		"[Content_Types].xml": `<?xml version="1.0"?><Types xmlns="http://schemas.openxmlformats.org/package/2006/content-types"><Default Extension="rels" ContentType="application/vnd.openxmlformats-package.relationships+xml"/><Default Extension="xml" ContentType="application/xml"/><Override PartName="/word/document.xml" ContentType="application/vnd.openxmlformats-officedocument.wordprocessingml.document.main+xml"/></Types>`,
		"_rels/.rels":         `<?xml version="1.0"?><Relationships xmlns="http://schemas.openxmlformats.org/package/2006/relationships"><Relationship Id="r1" Type="http://schemas.openxmlformats.org/officeDocument/2006/relationships/officeDocument" Target="word/document.xml"/></Relationships>`,
		"word/document.xml":   `<?xml version="1.0"?><w:document xmlns:w="http://schemas.openxmlformats.org/wordprocessingml/2006/main"><w:body><w:p><w:r><w:t>REAL-TIKA-MARKER Привет</w:t></w:r></w:p></w:body></w:document>`,
	} {
		w, _ := z.Create(name)
		w.Write([]byte(body))
	}
	z.Close()
	res, err := tc.Extract(context.Background(), buf.Bytes(), "t.docx", "")
	if err != nil || !strings.Contains(res.Text, "REAL-TIKA-MARKER Привет") {
		t.Fatalf("docx: %+v %v", res, err)
	}
	_, err = tc.Extract(context.Background(), []byte("PK\x03\x04 not really a zip"), "broken.docx", "")
	var ee *ExtractError
	if !errors.As(err, &ee) || ee.Reason != "unreadable" {
		t.Errorf("broken docx: %v", err)
	}
	cp1251 := bytes.Repeat([]byte("\xcf\xf0\xe8\xe2\xe5\xf2 \xec\xe8\xf0, \xfd\xf2\xee \xf2\xe5\xea\xf1\xf2 \xe2 \xea\xee\xe4\xe8\xf0\xee\xe2\xea\xe5 windows-1251. "), 3)
	res, err = tc.Extract(context.Background(), cp1251, "old.txt", "text/plain")
	if err != nil || !strings.Contains(res.Text, "Привет мир") {
		t.Errorf("Windows-1251 text: %+v %v", res, err)
	}
}
