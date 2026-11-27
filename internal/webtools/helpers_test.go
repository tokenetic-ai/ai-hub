package webtools

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

func htmlPage(title, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, "<!doctype html><html><head><title>%s</title></head><body><article><h1>%s</h1>%s</article></body></html>", title, title, body)
	}
}

const articleBody = "<p>The MI50 is a data-centre GPU with 32 GB of HBM2 memory and no matrix cores, launched in 2018 for compute work.</p>" +
	"<p>It runs llama.cpp through ROCm, where q8_0 and Q4 quantizations work well and bf16 does not, because the card lacks the instructions for it.</p>" +
	"<p>Five of them in one server hold several chat models at once, with one card left for the image and voice models of the service.</p>"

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
