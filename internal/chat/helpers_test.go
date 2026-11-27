package chat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

func fp(v float64) *float64 { return &v }

func ip(v int) *int { return &v }

func argText(args json.RawMessage, key string) string {
	var m map[string]any
	_ = json.Unmarshal(args, &m)
	s, _ := m[key].(string)
	return s
}

var echoSchema = json.RawMessage(`{"$schema":"http://json-schema.org/draft-07/schema#","type":"object","required":["text"],"properties":{"text":{"type":"string"}}}`)

func echoTool(approve string) tools.ChatTool {
	name := "echo"
	if approve == config.ApproveAsk {
		name = "ask_echo"
	}
	return tools.ChatTool{Name: name, Description: "Repeat the text back.", Schema: echoSchema, Approve: approve,
		Doing: func(a json.RawMessage) string { return "Echoing " + argText(a, "text") },
		Done:  func(a json.RawMessage) string { return "Echoed: " + argText(a, "text") },
		Run: func(ctx context.Context, a json.RawMessage) tools.ToolResult {
			return tools.ToolResult{Text: "echo: " + argText(a, "text"), Summary: "1 line"}
		}}
}

// fakeSearchTool answers like web_search will: numbered results and a
// display list for the cards and the sources row.
func fakeSearchTool() tools.ChatTool {
	return tools.ChatTool{Name: "fake_search", Description: "Search a fake web. Returns numbered results.", Source: tools.SourceBuiltin,
		Schema: json.RawMessage(`{"type":"object","required":["query"],"properties":{"query":{"type":"string"}}}`),
		Prompt: "When you use web results, cite them as [1], [2] matching the result numbers.",
		Doing:  func(a json.RawMessage) string { return "Searching the web for " + argText(a, "query") },
		Done:   func(a json.RawMessage) string { return "Searched the web: " + argText(a, "query") },
		Run: func(ctx context.Context, a json.RawMessage) tools.ToolResult {
			q := argText(a, "query")
			type res struct {
				N       int    `json:"n"`
				Title   string `json:"title"`
				URL     string `json:"url"`
				Snippet string `json:"snippet"`
			}
			list := []res{{1, "About " + q, "https://example.com/" + strings.ReplaceAll(q, " ", "-"), "Everything about " + q + "."},
				{2, q + " explained", "https://docs.example.org/" + strings.ReplaceAll(q, " ", "_"), "A plain explanation of " + q + "."}}
			var b strings.Builder
			for _, r := range list {
				fmt.Fprintf(&b, "[%d] %s — %s\n%s\n\n", r.N, r.Title, r.URL, r.Snippet)
			}
			d, _ := json.Marshal(map[string]any{"results": list})
			return tools.ToolResult{Text: strings.TrimSpace(b.String()), Display: d, Summary: fmt.Sprintf("%d results", len(list))}
		}}
}
