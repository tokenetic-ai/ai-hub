package chat

import (
	"encoding/json"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestThinkSplitter(t *testing.T) {
	var s thinkSplitter
	var content, reasoning string
	for _, chunk := range []string{"\n<th", "ink>plan the ", "answer</thi", "nk>\n\nHello", " world"} {
		c, r := s.feed(chunk)
		content += c
		reasoning += r
	}
	c, r := s.flush()
	content, reasoning = content+c, reasoning+r
	if reasoning != "plan the answer" || content != "Hello world" {
		t.Errorf("reasoning %q, content %q", reasoning, content)
	}

	var plain thinkSplitter
	c1, _ := plain.feed("No tags <think> here")
	if c1 != "No tags <think> here" {
		t.Errorf("text that doesn't open with <think> is plain content, got %q", c1)
	}
}

func TestParseChatParams(t *testing.T) {
	p := ParseChatParams(json.RawMessage(`{"temp":0.2,"top_p":"0.9","top_k":40,"max":"","seed":"","think":false,"sys":"  Be brief.  ","rep":1.1}`), config.ChatConf{}, nil)
	if p.System != "Be brief." || p.Think {
		t.Errorf("system/think: %+v", p)
	}
	if p.opts["temperature"] != 0.2 || p.opts["top_p"] != 0.9 || p.opts["top_k"] != 40 || p.opts["repeat_penalty"] != 1.1 {
		t.Errorf("sampling options: %+v", p.opts)
	}
	if _, ok := p.opts["max_tokens"]; ok {
		t.Error("an empty max tokens field means no limit")
	}
	if _, ok := p.opts["seed"]; ok {
		t.Error("an empty seed means random")
	}
	if !ParseChatParams(nil, config.ChatConf{}, nil).Think {
		t.Error("thinking defaults to on")
	}
}

func TestCleanTitle(t *testing.T) {
	for in, want := range map[string]string{
		`"KV Cache Sizing on MI50"`:              "KV Cache Sizing on MI50",
		"<think>hmm</think>\nTitle: Go Backoff.": "Go Backoff",
		"**Sourdough Hydration**":                "Sourdough Hydration",
		"f16_q8_0_cache_table_go_code":           "f16 q8 0 cache table go code",
		"28GB":                                   "",
		"":                                       "",
		"one two three four five six seven eight nine ten eleven twelve": "",
	} {
		if got := cleanTitle(in); got != want {
			t.Errorf("cleanTitle(%q) = %q, want %q", in, got, want)
		}
	}
}
