package fakes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// FakeCloudKey is the one key the fake cloud accepts.
const FakeCloudKey = "ai-0123456789abcdef0123456789abcdef"

// FakeCloud answers like the Tokenetic AI Cloud (OpenRouter's API): the
// model list with each model's capabilities, streamed and plain chat
// completions with reasoning, reasoning_details and usage, and its error
// bodies. What the last user message says picks an error:
// "cloud-402", "cloud-429", "cloud-500", "cloud-overflow", "cloud-cut" (a
// stream that ends without [DONE]), "cloud-error" (an error frame in the
// stream), "cloud-slow" (a second before the first token).
type FakeCloud struct {
	mu sync.Mutex
	// Models is the list's data; nil means FakeCloudModels.
	Models []map[string]any
	// Reply, when set, answers a chat request itself (true: handled).
	Reply func(w http.ResponseWriter, body map[string]any) bool
	// Usage is what an answer reports; zero means 20 in, 8 out.
	In, Out int

	bodies []map[string]any
	paths  []string
	auths  []string
}

// FakeCloudModels: a vision model with tools, a text model without tools,
// and one that lists nothing about itself.
func FakeCloudModels() []map[string]any {
	return []map[string]any{
		{"id": "glm-5", "object": "model", "created": 1770768000, "owned_by": "Tokenetic AI", "name": "GLM-5", "context_length": 204800, "max_completion_tokens": 131072,
			"architecture":         map[string]any{"input_modalities": []string{"text", "image"}, "output_modalities": []string{"text"}},
			"supported_parameters": []string{"tools", "tool_choice", "reasoning", "structured_outputs", "response_format"},
			"pricing":              map[string]any{"prompt": "0.0000011", "completion": "0.00000352"}},
		{"id": "gpt-oss-120b", "object": "model", "created": 1770768000, "owned_by": "Tokenetic AI", "name": "gpt-oss 120B", "context_length": 131072, "max_completion_tokens": 32768,
			"architecture":         map[string]any{"input_modalities": []string{"text"}, "output_modalities": []string{"text"}},
			"supported_parameters": []string{"reasoning", "response_format"}},
		{"id": "plain-1", "object": "model", "created": 1770768000, "owned_by": "Tokenetic AI"},
	}
}

func (f *FakeCloud) Bodies() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.bodies...)
}

// Paths are the paths of every request received.
func (f *FakeCloud) Paths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// Auths are the Authorization headers received.
func (f *FakeCloud) Auths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.auths...)
}

func cloudErr(w http.ResponseWriter, status int, reason, msg string) {
	e := map[string]any{"message": msg, "code": status}
	if reason != "" {
		e["metadata"] = map[string]any{"reason": reason}
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"error": e})
}

func lastUserText(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	for i := len(msgs) - 1; i >= 0; i-- {
		m, _ := msgs[i].(map[string]any)
		if m["role"] != "user" {
			continue
		}
		switch c := m["content"].(type) {
		case string:
			return c
		case []any:
			var b strings.Builder
			for _, p := range c {
				if pm, ok := p.(map[string]any); ok {
					if s, ok := pm["text"].(string); ok {
						b.WriteString(s)
					}
				}
			}
			return b.String()
		}
		return ""
	}
	return ""
}

func (f *FakeCloud) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	f.auths = append(f.auths, r.Header.Get("Authorization"))
	models, reply, in, out := f.Models, f.Reply, f.In, f.Out
	f.mu.Unlock()
	if models == nil {
		models = FakeCloudModels()
	}
	if in == 0 && out == 0 {
		in, out = 20, 8
	}
	if r.Header.Get("Authorization") != "Bearer "+FakeCloudKey {
		cloudErr(w, http.StatusUnauthorized, "invalid_api_key", "Invalid API key.")
		return
	}
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v1/models":
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": models})
		return
	case r.Method == http.MethodPost && r.URL.Path == "/v1/chat/completions":
	default:
		cloudErr(w, http.StatusNotFound, "", "Not Found")
		return
	}
	var body map[string]any
	if json.NewDecoder(r.Body).Decode(&body) != nil {
		cloudErr(w, http.StatusBadRequest, "", "The body is not JSON.")
		return
	}
	f.mu.Lock()
	f.bodies = append(f.bodies, body)
	f.mu.Unlock()
	model, _ := body["model"].(string)
	known := false
	for _, m := range models {
		known = known || m["id"] == model
	}
	if !known {
		cloudErr(w, http.StatusBadRequest, "model_not_found", model+" is not a valid model ID")
		return
	}
	if reply != nil && reply(w, body) {
		return
	}
	said := lastUserText(body)
	switch {
	case strings.Contains(said, "cloud-402"):
		cloudErr(w, http.StatusPaymentRequired, "insufficient_credits", "The balance covers 0 output tokens.")
		return
	case strings.Contains(said, "cloud-429"):
		w.Header().Set("Retry-After", "1")
		cloudErr(w, http.StatusTooManyRequests, "rate_limit_exceeded", "Rate limit exceeded: rpm.")
		return
	case strings.Contains(said, "cloud-500"):
		cloudErr(w, http.StatusServiceUnavailable, "model_overloaded", "The model is overloaded.")
		return
	case strings.Contains(said, "cloud-overflow"):
		cloudErr(w, http.StatusBadRequest, "context_length_exceeded", "The input is longer than the model's context.")
		return
	}
	usage := map[string]any{"prompt_tokens": in, "completion_tokens": out, "total_tokens": in + out,
		"completion_tokens_details": map[string]any{"reasoning_tokens": 3}}
	text := "Hello from " + model + "."
	if body["stream"] != true {
		if strings.HasPrefix(said, "Name the topic of this request") {
			text = "A cloud title"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"id": "chatcmpl-fake", "object": "chat.completion", "model": model,
			"choices": []map[string]any{{"index": 0, "finish_reason": "stop", "message": map[string]any{"role": "assistant", "content": text, "reasoning": nil}}}, "usage": usage})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	fl, _ := w.(http.Flusher)
	send := func(v any) {
		b, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": "chatcmpl-fake", "object": "chat.completion.chunk", "model": model,
			"choices": []map[string]any{{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	fmt.Fprint(w, ": keep-alive\n\n")
	if strings.Contains(said, "cloud-slow") {
		time.Sleep(time.Second)
	}
	thinks := true
	if rs, ok := body["reasoning"].(map[string]any); ok && rs["enabled"] == false {
		thinks = false
	}
	if thinks {
		for _, p := range []string{"The user", " said hello."} {
			send(chunk(map[string]any{"role": "assistant", "reasoning": p,
				"reasoning_details": []map[string]any{{"type": "reasoning.text", "text": p, "format": "unknown", "index": 0}}}, nil))
		}
	}
	if strings.Contains(said, "cloud-error") {
		send(map[string]any{"error": map[string]any{"message": "upstream secret detail", "code": 503, "metadata": map[string]any{"reason": "model_interrupted"}}})
		return
	}
	words := strings.SplitAfter(text, " ")
	for i, p := range words {
		send(chunk(map[string]any{"content": p}, nil))
		if strings.Contains(said, "cloud-cut") && i == 0 {
			return
		}
		time.Sleep(15 * time.Millisecond)
	}
	send(chunk(map[string]any{}, "stop"))
	last := chunk(map[string]any{"content": ""}, "stop")
	last["usage"] = usage
	send(last)
	fmt.Fprint(w, "data: [DONE]\n\n")
}
