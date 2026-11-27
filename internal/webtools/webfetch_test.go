package webtools

import (
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"golang.org/x/text/encoding/charmap"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

func TestFetchRoutesContent(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	srv, _ := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		set := func(ct string) { w.Header().Set("Content-Type", ct) }
		switch req.URL.Path {
		case "/article":
			htmlPage("GPU notes", articleBody+`<p>See <a href="/specs">the <b>specs</b></a> and <strong>bold claims</strong>.</p><ul><li>one item</li><li>two items</li></ul>`)(w, req)
		case "/plain":
			set("text/plain; charset=utf-8")
			fmt.Fprint(w, "line one\r\nline two\x00\n\n\n\nline three")
		case "/data.json":
			set("application/json")
			fmt.Fprint(w, `{"name":"mi50","memory":{"gb":32}}`)
		case "/feed":
			set("application/rss+xml")
			fmt.Fprint(w, `<rss><channel><title>Feed</title></channel></rss>`)
		case "/image.png":
			set("image/png")
			w.Write([]byte("\x89PNG\r\n\x1a\nxxxx"))
		case "/paper":
			set("application/pdf")
			fmt.Fprint(w, "%PDF-1.7 fake")
		case "/untyped":
			w.Header()["Content-Type"] = nil
			fmt.Fprint(w, "%PDF-1.4 no type")
		case "/missing":
			http.NotFound(w, req)
		case "/cf":
			set("text/html")
			w.WriteHeader(http.StatusForbidden)
			fmt.Fprint(w, `<html><head><title>Just a moment...</title></head><body>Checking your browser</body></html>`)
		case "/cf200":
			set("text/html")
			fmt.Fprint(w, `<html><head><title>Loading</title><script src="https://challenges.cloudflare.com/turnstile/v0/api.js"></script></head><body></body></html>`)
		case "/shell":
			set("text/html")
			fmt.Fprint(w, `<html><head><title>127.0.0.1</title></head><body><div id="root"></div><script>render()</script></body></html>`)
		case "/blank":
			set("text/html")
			fmt.Fprint(w, `<html><head><title>Blank page</title></head><body><div></div></body></html>`)
		}
	})
	read := func(path string) (*fetchedPage, error) {
		p, _, _, err := r.f.read(context.Background(), srv.URL+path, "")
		return p, err
	}
	p, err := read("/article")
	if err != nil || p.Via != "html" || p.Title != "GPU notes" || p.Type != "text/html" || p.Status != 200 {
		t.Fatalf("article: %+v %v", p, err)
	}
	for _, want := range []string{"32 GB of HBM2", "**bold claims**", "[the **specs**](" + srv.URL + "/specs)", "- one item"} {
		if !strings.Contains(p.text, want) {
			t.Errorf("article markdown lacks %q:\n%s", want, p.text)
		}
	}
	if p, err := read("/plain"); err != nil || p.Via != "text" || p.text != "line one\nline two\n\nline three" {
		t.Errorf("plain: %+v %v", p, err)
	}
	if p, err := read("/data.json"); err != nil || p.Via != "json" || !strings.Contains(p.text, "\n  \"memory\": {\n    \"gb\": 32") {
		t.Errorf("json: %+v %v", p, err)
	}
	if p, err := read("/feed"); err != nil || p.Via != "text" || !strings.Contains(p.text, "<title>Feed</title>") {
		t.Errorf("feed: %+v %v", p, err)
	}
	for path, want := range map[string]string{
		"/image.png": "not a page (image/png)",
		"/paper":     "document (application/pdf), no reader configured",
		"/untyped":   "document (application/pdf), no reader configured",
		"/missing":   "HTTP 404",
		"/cf":        "blocked by bot protection (cloudflare)",
		"/cf200":     "blocked by bot protection (cloudflare)",
		"/shell":     "the page shows no text without JavaScript (or it blocks bots)",
		"/blank":     "the page has no readable text (it may need JavaScript)",
	} {
		if _, err := read(path); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", path, err, want)
		}
	}
	if _, _, _, err := r.f.read(context.Background(), "http://nowhere.test/", ""); err == nil || err.Error() != "no such host: nowhere.test" {
		t.Errorf("unknown host: %v", err)
	}
	slow, _ := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) { time.Sleep(2 * time.Second) })
	r.f.conf.Timeout = config.Duration{Duration: 300 * time.Millisecond}
	if _, _, _, err := r.f.read(context.Background(), slow.URL+"/", ""); err == nil || err.Error() != "timed out" {
		t.Errorf("slow: %v", err)
	}
}

// A UTF-8 text whose first KB is ASCII was read as windows-1252 (x/net's
// charset sniffs only 1,024 bytes): every later dash and quote garbled. Seen
// with real papers uploaded to Docs.
func TestDecodeTextUTF8AfterASCII(t *testing.T) {
	ascii := strings.Repeat("plain words in ascii. ", 60)
	tail := "noun case—and “quoted” café"
	latin, _ := charmap.Windows1252.NewEncoder().String(ascii + "café")
	for _, c := range []struct{ body, ctype, want string }{
		{ascii + tail, "", ascii + tail},
		{ascii + tail, "text/markdown", ascii + tail},
		{ascii + tail, "text/html", ascii + tail},
		{"\uFEFF" + ascii + tail, "text/plain", ascii + tail},
		{ascii + tail + "\xe2\x80", "text/plain", ascii + tail + "\uFFFD"}, // cut inside a rune
		{latin, "text/plain", ascii + "café"},
		{ascii + "caf\xc3\xa9", "text/plain; charset=windows-1252", ascii + "cafÃ©"}, // a declared charset wins
	} {
		if got := DecodeText([]byte(c.body), c.ctype); got != c.want {
			t.Errorf("%q: got ...%q, want ...%q", c.ctype, got[max(0, len(got)-40):], c.want[max(0, len(c.want)-40):])
		}
	}
}

func TestFetchDecodesCharsets(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{})
	ru := "Графический процессор с памятью тридцать два гигабайта, без матричных ядер, выпущен в две тысячи восемнадцатом году."
	cp1251, _ := charmap.Windows1251.NewEncoder().String(ru)
	koi8, _ := charmap.KOI8R.NewEncoder().String(ru)
	latin, _ := charmap.ISO8859_1.NewEncoder().String("Grafikprozessor für Rechenaufgaben, größer und schöner als üblich.")
	page := func(head, body string) string {
		return "<html><head>" + head + "<title>t</title></head><body><article><h1>Title</h1><p>" + body + "</p><p>" + body + "</p></article></body></html>"
	}
	srv, _ := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/header":
			w.Header().Set("Content-Type", "text/html; charset=windows-1251")
			fmt.Fprint(w, page("", cp1251))
		case "/meta":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, page(`<meta charset="koi8-r">`, koi8))
		case "/http-equiv":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, page(`<meta http-equiv="Content-Type" content="text/html; charset=iso-8859-1">`, latin))
		case "/utf8":
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, page("", ru))
		case "/text":
			w.Header().Set("Content-Type", "text/plain; charset=windows-1251")
			fmt.Fprint(w, cp1251)
		}
	})
	for path, want := range map[string]string{"/header": "тридцать два гигабайта", "/meta": "тридцать два гигабайта", "/utf8": "тридцать два гигабайта",
		"/http-equiv": "größer und schöner", "/text": "тридцать два гигабайта"} {
		p, _, _, err := r.f.read(context.Background(), srv.URL+path, "")
		if err != nil || !strings.Contains(p.text, want) {
			t.Errorf("%s: %v\n%+v", path, err, p)
		}
	}
}

func TestFetchSizeCap(t *testing.T) {
	r := newFetchRig(t, config.WebFetchConf{MaxBytes: 64 << 10})
	big := strings.Repeat("<p>Paragraph about HBM2 memory on the MI50 card and the ROCm stack behind it.</p>", 3000)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	zw.Write(bytes.Repeat([]byte("A"), 20<<20))
	zw.Close()
	srv, _ := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/big":
			htmlPage("Big", big)(w, req)
		case "/bomb":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("Content-Encoding", "gzip")
			w.Write(gz.Bytes())
		}
	})
	p, _, _, err := r.f.read(context.Background(), srv.URL+"/big", "")
	if err != nil || !p.Cut || p.Bytes != 64<<10 || !strings.Contains(p.text, "HBM2 memory") {
		t.Fatalf("big page: %v %+v", err, p)
	}
	res := r.f.run(context.Background(), []byte(`{"url":"`+srv.URL+`/big"}`), MaxToolResultBytes)
	if !strings.Contains(res.Text, "Note: the page was larger than 64KB; only its start was read") {
		t.Errorf("no cut note:\n%.400s", res.Text)
	}
	p, _, _, err = r.f.read(context.Background(), srv.URL+"/bomb", "")
	if err != nil || !p.Cut || len(p.text) > 64<<10 {
		t.Fatalf("a compressed answer is capped after decompression: %v %d", err, len(p.text))
	}
}

func TestFetchDocumentsViaTika(t *testing.T) {
	tikaClient := newFakeTika(t)
	r := newFetchRig(t, config.WebFetchConf{MaxBytes: 64 << 10})
	r.f.tika = tika.NewTikaClient(config.TikaConf{Enabled: true, URL: tikaClient.URL})
	pdf := []byte("%PDF-1.7 the paper's bytes")
	srv, _ := r.serve(t, true, func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/pdf/1706.03762":
			w.Header().Set("Content-Type", "application/pdf")
			w.Write(pdf)
		case "/files/Secret Plan.docx":
			w.Header().Set("Content-Type", "application/octet-stream")
			w.Write([]byte("PK fake docx"))
		case "/huge.pdf":
			w.Header().Set("Content-Type", "application/pdf")
			w.Write(bytes.Repeat([]byte("%"), 100<<10))
		}
	})
	p, text, _, err := r.f.read(context.Background(), srv.URL+"/pdf/1706.03762", "")
	if err != nil || p.Via != "tika" || p.Type != "application/pdf" || !strings.Contains(text, "# Report") {
		t.Fatalf("pdf: %v %+v", err, p)
	}
	tikaClient.mu.Lock()
	h, body := tikaClient.headers, tikaClient.body
	tikaClient.mu.Unlock()
	if h.Get("Content-Disposition") != `attachment; filename="document.pdf"` || !bytes.Equal(body, pdf) {
		t.Errorf("Tika got %q and %q", h.Get("Content-Disposition"), body)
	}
	if _, _, _, err := r.f.read(context.Background(), srv.URL+"/files/Secret%20Plan.docx", ""); err != nil {
		t.Fatalf("docx: %v", err)
	}
	tikaClient.mu.Lock()
	h = tikaClient.headers
	tikaClient.mu.Unlock()
	if h.Get("Content-Disposition") != `attachment; filename="document.docx"` || strings.Contains(fmt.Sprint(h), "Secret") {
		t.Errorf("Tika must get only the extension: %v", h)
	}
	if _, _, _, err := r.f.read(context.Background(), srv.URL+"/huge.pdf", ""); err == nil || err.Error() != "document (application/pdf) is larger than 64KB" {
		t.Errorf("huge pdf: %v", err)
	}
	tikaClient.setReply(func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "parse failure", http.StatusInternalServerError)
	})
	r.f.cache = newPageCache(fetchCacheEntries, fetchCacheBytes, fetchCacheTTL)
	if _, _, _, err := r.f.read(context.Background(), srv.URL+"/pdf/1706.03762", ""); err == nil || !strings.HasPrefix(err.Error(), "document (application/pdf): Tika answered 500") {
		t.Errorf("Tika failing: %v", err)
	}
}

func TestByteSizeAndFetchConfig(t *testing.T) {
	for in, want := range map[string]config.ByteSize{"5MB": 5 << 20, "512KB": 512 << 10, "1.5mb": 3 << 19, "32MiB": 32 << 20, "65536": 65536, " 2 m ": 2 << 20} {
		if got, err := config.ParseByteSize(in); err != nil || got != want {
			t.Errorf("%q: %v %v, want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "five", "5TB", "-1MB", "1e9"} {
		if _, err := config.ParseByteSize(bad); err == nil {
			t.Errorf("%q taken", bad)
		}
	}
	if config.ByteSize(5<<20).String() != "5MB" || config.ByteSize(64<<10).String() != "64KB" || config.ByteSize(1000).String() != "1000" {
		t.Error("byteSize strings")
	}
	yes := true
	for _, ok := range []config.WebFetchConf{{}, {Enabled: true, Approve: "ask", Users: &yes, MaxBytes: 64 << 10, Timeout: config.Duration{Duration: 2 * time.Second}, AllowHosts: []string{"wiki.lan", "10.0.0.0/8"}},
		{MaxBytes: 32 << 20, Timeout: config.Duration{Duration: 2 * time.Minute}}} {
		if err := (config.WebToolsConf{Fetch: ok}).Check(); err != nil {
			t.Errorf("%+v: %v", ok, err)
		}
	}
	for name, bad := range map[string]config.WebFetchConf{
		"approve": {Approve: "never"}, "small": {MaxBytes: 1000}, "large": {MaxBytes: 64 << 20},
		"fast": {Timeout: config.Duration{Duration: time.Second}}, "slow": {Timeout: config.Duration{Duration: time.Hour}}, "loopback": {AllowHosts: []string{"127.0.0.1"}},
	} {
		if err := (config.WebToolsConf{Fetch: bad}).Check(); err == nil {
			t.Errorf("%s: taken", name)
		}
	}
	c := config.WebFetchConf{}
	if c.MaxBytesOrDefault() != 5<<20 || c.TimeoutOrDefault() != 20*time.Second || !c.UsersMay() || NewWebFetcher(c, nil, nil) != nil {
		t.Errorf("defaults: %d %v %v", c.MaxBytesOrDefault(), c.TimeoutOrDefault(), c.UsersMay())
	}
}
