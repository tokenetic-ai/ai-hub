package docs

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// waitEmbedded waits until every chunk of ds's index has its vector of its
// current input.
func waitEmbedded(t *testing.T, ds *DocService) rag.RagStats {
	t.Helper()
	var st rag.RagStats
	fakes.WaitFor(t, 20*time.Second, "every chunk embedded", func() bool {
		st, _ = ds.Rag.Stats()
		return st.Queued == 0 && st.Chunks > 0 && st.Waiting == 0 && st.Renewing == 0 && st.Embedded+st.Skipped == st.Chunks
	})
	return st
}

// pdfTika is a Tika that reads PDFs as XHTML with a div per page.
func pdfTika(t *testing.T, pages []string, down *atomic.Bool) *tika.TikaClient {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if down != nil && down.Load() {
			hj, _ := w.(http.Hijacker)
			c, _, _ := hj.Hijack()
			c.Close()
			return
		}
		io.Copy(io.Discard, r.Body)
		switch r.URL.Path {
		case "/version":
			fmt.Fprint(w, "Apache Tika 3.3.0")
		case "/rmeta/xml":
			var b strings.Builder
			b.WriteString(`<html xmlns="http://www.w3.org/1999/xhtml"><head><title></title></head><body>`)
			for _, p := range pages {
				b.WriteString(`<div class="page">` + p + `</div>`)
			}
			b.WriteString(`</body></html>`)
			json.NewEncoder(w).Encode([]map[string]any{{"Content-Type": "application/pdf", "xmpTPg:NPages": fmt.Sprint(len(pages)), "X-TIKA:content": b.String()}})
		case "/rmeta/markdown":
			json.NewEncoder(w).Encode([]map[string]any{{"Content-Type": "application/vnd.openxmlformats-officedocument.wordprocessingml.document", "tk:content": "# Memo\n\nRead by Tika"}})
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return tika.NewTikaClient(config.TikaConf{Enabled: true, URL: srv.URL})
}

func fillSentences(n int, w string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "The %s number %d is here. ", w, i)
	}
	return strings.TrimSpace(b.String())
}
