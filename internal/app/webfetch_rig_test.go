package app

import (
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
)

// fakePagesEnv serves test pages for fetch_url in the tools rig (see
// toolsRigEnv): AI_HUB_FAKE_PAGES=127.0.0.1:8119 serves them there
// and lets fetch_url treat that one address as a public site, so the UI can
// be checked without the internet. Every other local address stays refused.
const fakePagesEnv = "AI_HUB_FAKE_PAGES"

func init() {
	addr := os.Getenv(fakePagesEnv)
	if addr == "" || os.Getenv(toolsRigEnv) == "" || os.Getenv(fakes.FakeServerEnv) == "1" {
		return
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake pages:", err)
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake pages:", err)
		os.Exit(1)
	}
	webtools.FetchTestPublic = func(a netip.AddrPort) bool { return a == ap }
	go http.Serve(ln, fakePages())
	fmt.Fprintln(os.Stderr, "fake pages at http://"+addr)
}

func fakePages() http.Handler {
	mux := http.NewServeMux()
	page := func(title, body string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprintf(w, `<!doctype html><html><head><title>%s</title><meta property="og:site_name" content="MI50 Notes"><meta name="date" content="2026-10-30"></head>
<body><nav><a href="/">Home</a> <a href="/about">About</a></nav><main><article><h1>%s</h1>%s</article></main><footer>© MI50 Notes</footer></body></html>`, title, title, body)
		}
	}
	mux.HandleFunc("/article", page("Running llama.cpp on the AMD MI50", `
<p>The <strong>Radeon Instinct MI50</strong> is a 2018 data-centre card with <em>32 GB of HBM2</em> and about 1 TB/s of memory bandwidth. It has no matrix cores, so llama.cpp runs its kernels on the plain shader units.</p>
<h2>What works</h2>
<ul><li>q8_0 and Q4_K_M quantizations</li><li>f16 KV caches</li><li>Flash attention on ROCm 6.x</li></ul>
<h2>Numbers</h2>
<table><tr><th>Model</th><th>Quant</th><th>Tokens/s</th></tr><tr><td>Qwen3 8B</td><td>Q4_K_M</td><td>62</td></tr><tr><td>Qwen3 32B</td><td>Q4_K_M</td><td>19</td></tr></table>
<p>See the <a href="/long">long write-up</a> for the full benchmark, and <a href="https://github.com/ggml-org/llama.cpp">llama.cpp</a> itself.</p>`))
	var long strings.Builder
	for i := 1; i <= 120; i++ {
		fmt.Fprintf(&long, "<h3>Run %d</h3><p>Run %d measured prompt processing and generation on gfx906 with a %d-token prompt; the card stayed under 250 W and 85 °C, and the numbers matched the earlier runs within a few percent.</p>", i, i, 512*i)
	}
	mux.HandleFunc("/long", page("MI50 benchmark log", long.String()))
	mux.HandleFunc("/docs/report.pdf", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/pdf")
		fmt.Fprint(w, "%PDF-1.7 not a real pdf")
	})
	mux.HandleFunc("/home", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:8101/api/status", http.StatusFound)
	})
	return mux
}
