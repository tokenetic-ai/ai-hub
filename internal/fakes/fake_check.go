package fakes

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// FakeCheck answers AI Hub's capability check (internal/modelcheck, whose
// requests carry X-AI-Hub-Check) the way a model with these abilities
// would. The fake binary takes it as --fake-check '<json>'.
type FakeCheck struct {
	// Tools is "ok" (the default), "none" (answers in words instead) or
	// "broken" (calls the tool with arguments that aren't JSON).
	Tools string `json:"tools"`
	// Sees says "Red." for the red square; otherwise "Blue.".
	Sees bool `json:"sees"`
	// Thinks thinks even when told not to.
	Thinks bool `json:"thinks"`
	// TokS is the speed in timings (default 40).
	TokS float64 `json:"tok_s"`
	// Status refuses every check request with this status.
	Status int `json:"status"`
}

// IsCheck reports whether r is one of the capability check's requests.
func IsCheck(r *http.Request) bool { return r.Header.Get("X-AI-Hub-Check") != "" }

// Answer answers a check request; false when r isn't one.
func (c FakeCheck) Answer(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
	if !IsCheck(r) {
		return false
	}
	if c.Status != 0 {
		httpx.WriteJSON(w, c.Status, map[string]any{"error": map[string]any{"code": c.Status, "message": "refused by the fake", "type": "server_error"}})
		return true
	}
	tokS := c.TokS
	if tokS == 0 {
		tokS = 40
	}
	timings := map[string]any{"predicted_per_second": tokS, "predicted_n": 30}
	reasoning := ""
	if c.Thinks {
		reasoning = "Let me think."
	}
	stream := body["stream"] == true
	if tools, _ := body["tools"].([]any); len(tools) > 0 {
		args := `{"city": "Paris"}`
		switch c.Tools {
		case "none":
			c.text(w, stream, "It's sunny in Paris, I think.", reasoning, timings)
			return true
		case "broken":
			args = `{"city": Paris`
		}
		if !stream {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"choices": []any{map[string]any{"finish_reason": "tool_calls",
				"message": map[string]any{"role": "assistant", "content": "", "reasoning_content": reasoning,
					"tool_calls": []any{map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "get_weather", "arguments": args}}}}}},
				"timings": timings})
			return true
		}
		w.Header().Set("Content-Type", "text/event-stream")
		chunk := func(v any) { b, _ := json.Marshal(v); fmt.Fprintf(w, "data: %s\n\n", b) }
		delta := func(d map[string]any) {
			chunk(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": d}}})
		}
		delta(map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"index": 0, "id": "call_1", "type": "function", "function": map[string]any{"name": "get_weather", "arguments": ""}}}})
		half := len(args) / 2
		for _, part := range []string{args[:half], args[half:]} {
			delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "function": map[string]any{"arguments": part}}}})
		}
		chunk(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}, "timings": timings})
		fmt.Fprint(w, "data: [DONE]\n\n")
		return true
	}
	answer := "1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16, 17, 18, 19, 20, 21, 22, 23, 24, 25, 26, 27, 28, 29, 30"
	if hasImage(body) {
		answer = "Blue."
		if c.Sees {
			answer = "Red."
		}
	} else if strings.Contains(fmt.Sprint(body["messages"]), "hello") {
		answer = "Hello!"
	}
	c.text(w, stream, answer, reasoning, timings)
	return true
}

func (c FakeCheck) text(w http.ResponseWriter, stream bool, content, reasoning string, timings map[string]any) {
	if !stream {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"choices": []any{map[string]any{"finish_reason": "stop",
			"message": map[string]any{"role": "assistant", "content": content, "reasoning_content": reasoning}}}, "timings": timings})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	b, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": content, "reasoning_content": reasoning}, "finish_reason": "stop"}}, "timings": timings})
	fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", b)
}

func hasImage(body map[string]any) bool {
	msgs, _ := body["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		parts, _ := mm["content"].([]any)
		for _, p := range parts {
			if pp, _ := p.(map[string]any); pp["type"] == "image_url" {
				return true
			}
		}
	}
	return false
}
