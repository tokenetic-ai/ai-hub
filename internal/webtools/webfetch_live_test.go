//go:build live

package webtools

// A manual check of fetch_url against real sites, never part of go test ./...:
//
//	go test -tags live -run TestLiveFetch -v ./internal/webtools
//
// LIVE_URLS (space-separated) replaces the default pages. It prints what
// each page gave: the final URL, title, size and the start of the text.

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestLiveFetch(t *testing.T) {
	urls := strings.Fields(os.Getenv("LIVE_URLS"))
	if len(urls) == 0 {
		urls = []string{
			"https://en.wikipedia.org/wiki/Large_language_model",
			"https://go.dev/blog/go1.22",
			"https://github.com/ggml-org/llama.cpp",
			"https://www.bbc.com/news/science_and_environment",
			"https://arxiv.org/pdf/1706.03762",
			"https://www.reddit.com/r/LocalLLaMA/",
			"http://localhost:8080/",
		}
	}
	f := NewWebFetcher(config.WebFetchConf{Enabled: true}, nil, nil)
	for _, u := range urls {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		start := time.Now()
		res := f.run(ctx, json.RawMessage(`{"url":"`+u+`","max_chars":1500}`), MaxToolResultBytes)
		cancel()
		if res.Err != "" {
			t.Logf("%s: error: %s (%v)", u, res.Err, time.Since(start).Round(time.Millisecond))
			continue
		}
		t.Logf("%s: %s in %v\n%s\n", u, res.Summary, time.Since(start).Round(time.Millisecond), res.Text)
	}
}
