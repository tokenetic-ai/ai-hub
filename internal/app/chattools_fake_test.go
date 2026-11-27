package app

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

// testTools are the tools of the tests and the tools rig: switch "test".
type testTools struct{ tools []tools.ChatTool }

func (s testTools) Toggles(tc tools.ToolCtx) []tools.ToolToggle {
	return []tools.ToolToggle{{Key: "test", Label: "Tools", Title: "Let the model call the test tools", Icon: "term"}}
}

func (s testTools) Tools(tc tools.ToolCtx) []tools.ChatTool {
	if !tc.On("test", false) {
		return nil
	}
	return s.tools
}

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

func failTool() tools.ChatTool {
	return tools.ChatTool{Name: "broken", Description: "Always fails.", Schema: json.RawMessage(`{"type":"object"}`),
		Run: func(ctx context.Context, a json.RawMessage) tools.ToolResult {
			return tools.ToolResult{Err: "the service is down"}
		}}
}

// slowTool runs until its context ends.
func slowTool(started chan<- struct{}) tools.ChatTool {
	return tools.ChatTool{Name: "slow", Description: "Takes a while.", Schema: json.RawMessage(`{"type":"object"}`),
		Run: func(ctx context.Context, a json.RawMessage) tools.ToolResult {
			if started != nil {
				started <- struct{}{}
			}
			<-ctx.Done()
			return tools.ToolResult{Err: ctx.Err().Error()}
		}}
}

// toolsRigEnv runs the manager from the test binary with the test tools, to
// check the UI by hand: AI_HUB_TOOLS_RIG=1 <test binary> -config x.yaml.
// Instances whose server_bin is the test binary run the fake server; give
// them --fake-tools <script.json> in extra_args. With AI_HUB_FAKE_SEARXNG=1
// a fake SearXNG starts too; its address is printed, for Settings, Web tools.
const toolsRigEnv = "AI_HUB_TOOLS_RIG"

func runToolsRig() {
	// AI_HUB_TOOLS_RIG=mcp leaves the test tools out, so the composer
	// shows what production has (web_tools, MCP servers).
	if os.Getenv(toolsRigEnv) != "mcp" {
		chat.ExtraToolSources = []tools.ToolSource{testTools{tools: []tools.ChatTool{echoTool(config.ApproveAuto), echoTool(config.ApproveAsk), fakeSearchTool(), failTool(), slowTool(nil)}}}
	}
	startRigSearXNG()
	os.Setenv(fakes.FakeServerEnv, "1")
	Main()
}
