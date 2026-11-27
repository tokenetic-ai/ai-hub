package tika

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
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
