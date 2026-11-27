package tools

import (
	"context"
	"encoding/json"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// testTools are the tools of the tests and the tools rig: switch "test".
type testTools struct{ tools []ChatTool }

func (s testTools) Toggles(tc ToolCtx) []ToolToggle {
	return []ToolToggle{{Key: "test", Label: "Tools", Title: "Let the model call the test tools", Icon: "term"}}
}

func (s testTools) Tools(tc ToolCtx) []ChatTool {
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

func echoTool(approve string) ChatTool {
	name := "echo"
	if approve == config.ApproveAsk {
		name = "ask_echo"
	}
	return ChatTool{Name: name, Description: "Repeat the text back.", Schema: echoSchema, Approve: approve,
		Doing: func(a json.RawMessage) string { return "Echoing " + argText(a, "text") },
		Done:  func(a json.RawMessage) string { return "Echoed: " + argText(a, "text") },
		Run: func(ctx context.Context, a json.RawMessage) ToolResult {
			return ToolResult{Text: "echo: " + argText(a, "text"), Summary: "1 line"}
		}}
}
