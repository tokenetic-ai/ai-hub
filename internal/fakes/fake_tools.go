package fakes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// FakeToolScript drives a fake llama-server that calls tools: the fake
// binary's --fake-tools <file> and the in-process tools rigs. Round n answers
// a request whose messages hold n-1 assistant tool calls after the last user
// message; past the last round, the last one repeats.
type FakeToolScript struct {
	// Caps is /props' chat_template_caps (default: tool calls supported).
	Caps   map[string]bool `json:"caps"`
	NCtx   int             `json:"n_ctx"`
	Vision bool            `json:"vision"` // the model sees images
	Delay  string          `json:"delay"`  // between streamed pieces, default 15ms
	Rounds []FakeToolRound `json:"rounds"`
	// NoTools answers a request that offers no tools (the last round after
	// the limit, or a chat with tools off).
	NoTools *FakeToolRound `json:"no_tools"`
	// Plan answers a query plan request (default: fakeQueryPlan's answer).
	Plan string `json:"plan"`
}

type FakeToolRound struct {
	Reasoning string `json:"reasoning"`
	// Content may hold {{result}} (the last tool message) and {{results}}
	// (every tool message of this turn, joined with " | ").
	Content string         `json:"content"`
	Calls   []FakeToolCall `json:"calls"`
	// Finish defaults to tool_calls with calls, else stop.
	Finish string `json:"finish"`
	// Status and Error refuse the request; FailOnce only the first time
	// this round is asked. Overflow refuses it as over the context, the way
	// llama-server does (fakeOverflow).
	Status   int    `json:"status"`
	Error    string `json:"error"`
	FailOnce bool   `json:"fail_once"`
	Overflow bool   `json:"overflow"`
	// NoThinking is answered instead when the request turns thinking off.
	NoThinking *FakeToolRound `json:"no_thinking"`
}

type FakeToolCall struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// FakeToolServer serves a script; its counters let the fake fail once.
type FakeToolServer struct {
	script FakeToolScript
	delay  time.Duration
	mu     sync.Mutex
	asked  map[int]int
}

func NewFakeToolServer(s FakeToolScript) *FakeToolServer {
	d, err := time.ParseDuration(s.Delay)
	if err != nil {
		d = 15 * time.Millisecond
	}
	return &FakeToolServer{script: s, delay: d, asked: map[int]int{}}
}

// fakeToolRepliesFromFile is the fake binary's --fake-tools mode.
func fakeToolRepliesFromFile(mux *http.ServeMux, file string) {
	b, err := os.ReadFile(file)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake tools:", err)
		os.Exit(1)
	}
	var s FakeToolScript
	if err := json.Unmarshal(b, &s); err != nil {
		fmt.Fprintln(os.Stderr, "fake tools:", err)
		os.Exit(1)
	}
	f := NewFakeToolServer(s)
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) { f.Props(w) })
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.Chat(w, r, body)
	})
}

func (f *FakeToolServer) Props(w http.ResponseWriter) {
	caps := map[string]bool{"supports_tool_calls": true, "supports_parallel_tool_calls": true}
	for k, v := range f.script.Caps {
		caps[k] = v
	}
	nctx := f.script.NCtx
	if nctx == 0 {
		nctx = 8192
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"default_generation_settings": map[string]any{"n_ctx": nctx, "params": map[string]any{"temperature": 0.8}},
		"total_slots": 1, "modalities": map[string]bool{"vision": f.script.Vision}, "chat_template": "{{ tools }} enable_thinking", "chat_template_caps": caps})
}

// turnState reads the request: which round it is and the tool results of
// this turn.
func turnState(body map[string]any) (round int, results []string) {
	msgs, _ := body["messages"].([]any)
	last := -1
	for i, m := range msgs {
		if mm, _ := m.(map[string]any); mm["role"] == "user" {
			last = i
		}
	}
	for _, m := range msgs[last+1:] {
		mm, _ := m.(map[string]any)
		if calls, _ := mm["tool_calls"].([]any); mm["role"] == "assistant" && len(calls) > 0 {
			round++
		}
		if mm["role"] == "tool" {
			s, _ := mm["content"].(string)
			results = append(results, s)
		}
	}
	return round, results
}

func (f *FakeToolServer) Chat(w http.ResponseWriter, r *http.Request, body map[string]any) {
	if IsPlanRequest(body) {
		FakePlanReply(w, body, f.script.Plan)
		return
	}
	if body["stream"] != true {
		TitleReply(w, "Tool chat")
		return
	}
	n, results := turnState(body)
	if len(f.script.Rounds) == 0 {
		http.Error(w, "the script has no rounds", http.StatusInternalServerError)
		return
	}
	idx := min(n, len(f.script.Rounds)-1)
	rd := f.script.Rounds[idx]
	if _, offered := body["tools"]; !offered && f.script.NoTools != nil {
		idx, rd = -1, *f.script.NoTools
	}
	if kw, _ := body["chat_template_kwargs"].(map[string]any); kw["enable_thinking"] == false && rd.NoThinking != nil {
		rd = *rd.NoThinking
	}
	f.mu.Lock()
	f.asked[idx]++
	tries := f.asked[idx]
	f.mu.Unlock()
	if rd.Overflow && (!rd.FailOnce || tries == 1) {
		FakeOverflow(w, 9120, 8192)
		return
	}
	if rd.Status != 0 && (!rd.FailOnce || tries == 1) {
		httpx.WriteJSON(w, rd.Status, map[string]any{"error": map[string]any{"code": rd.Status, "message": rd.Error, "type": "server_error"}})
		return
	}
	last := ""
	if len(results) > 0 {
		last = results[len(results)-1]
	}
	content := strings.NewReplacer("{{result}}", last, "{{results}}", strings.Join(results, " | ")).Replace(rd.Content)
	w.Header().Set("Content-Type", "text/event-stream")
	fl, _ := w.(http.Flusher)
	send := func(v any) bool {
		select {
		case <-r.Context().Done():
			return false
		case <-time.After(f.delay):
		}
		j, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", j)
		if fl != nil {
			fl.Flush()
		}
		return true
	}
	delta := func(d map[string]any) map[string]any {
		return map[string]any{"choices": []any{map[string]any{"index": 0, "delta": d}}}
	}
	pieces := 0
	for _, field := range []struct{ key, text string }{{"reasoning_content", rd.Reasoning}, {"content", content}} {
		rs := []rune(field.text)
		for i := 0; i < len(rs); i += 8 {
			if !send(delta(map[string]any{field.key: string(rs[i:min(i+8, len(rs))])})) {
				return
			}
			pieces++
		}
	}
	for i, c := range rd.Calls {
		id := c.ID
		if id == "" {
			id = fmt.Sprintf("call_%d_%d", n+1, i)
		}
		if !send(delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": id, "type": "function",
			"function": map[string]any{"name": c.Name, "arguments": ""}}}})) {
			return
		}
		args := []rune(c.Arguments)
		for j := 0; j < len(args); j += 5 {
			if !send(delta(map[string]any{"tool_calls": []any{map[string]any{"index": i,
				"function": map[string]any{"arguments": string(args[j:min(j+5, len(args))])}}}})) {
				return
			}
			pieces++
		}
	}
	finish := rd.Finish
	if finish == "" {
		finish = "stop"
		if len(rd.Calls) > 0 {
			finish = "tool_calls"
		}
	}
	send(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}},
		"timings": map[string]any{"prompt_n": 30 + 10*n, "prompt_per_second": 400.0, "predicted_n": pieces + 1, "predicted_per_second": 40.0}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}
