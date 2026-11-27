package llm

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

func TestHistoryExpandsToolSteps(t *testing.T) {
	s, err := store.OpenChatStore(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, _ := s.CreateChat("", "", "m", nil, "")
	tn, _ := s.AppendTurn(c.ID, "what's new?", "m", nil)
	steps := []store.ToolStep{
		{Round: 1, Reasoning: "think  \n", Content: "", Calls: []store.ToolCall{{ID: "x1", Name: "fake_search", Args: `{"query": "news"}`, Status: tools.CallDone, Result: "[1] A — https://a.example\n  snippet ünïcode"}}},
		{Round: 2, Content: "More.", Calls: []store.ToolCall{{ID: "x2", Name: "fake_search", Args: `{"query":"more"}`, Status: tools.CallDenied, Result: "The user denied this call."},
			{ID: "x3", Name: "broken", Args: `not json`, Status: tools.CallError, Result: "Error: down"}}},
	}
	if err := s.SaveVariant(store.Variant{ID: tn.VariantID, Status: store.VariantDone, Content: "Here is the news [1].", Steps: steps}); err != nil {
		t.Fatal(err)
	}
	h1, err := s.History(c.ID, 2)
	if err != nil {
		t.Fatal(err)
	}
	h2, _ := s.History(c.ID, 2)
	b1, _ := json.Marshal(PromptMessages(h1, "sys", true))
	b2, _ := json.Marshal(PromptMessages(h2, "sys", true))
	if string(b1) != string(b2) {
		t.Fatal("history must be byte-identical every time")
	}
	m := PromptMessages(h1, "", true)
	if len(m) != 7 {
		t.Fatalf("%d messages: %s", len(m), b1)
	}
	roles := []string{}
	for _, x := range m {
		roles = append(roles, x["role"].(string))
	}
	if strings.Join(roles, ",") != "user,assistant,tool,assistant,tool,tool,assistant" {
		t.Errorf("roles: %v", roles)
	}
	if _, has := m[1]["reasoning_content"]; has {
		t.Error("earlier turns leave reasoning out")
	}
	if m[2]["content"] != steps[0].Calls[0].Result || m[2]["tool_call_id"] != "x1" || m[6]["content"] != "Here is the news [1]." {
		t.Errorf("messages: %s", b1)
	}
	calls := m[3]["tool_calls"].([]map[string]any)
	if calls[0]["function"].(map[string]any)["arguments"] != `{"query":"more"}` || calls[1]["function"].(map[string]any)["arguments"] != "{}" {
		t.Errorf("arguments: %v", calls)
	}
	// Within the reply the same messages go with the raw reasoning.
	in := PromptMessages(store.StepTurns(steps[0], true), "", true)
	if in[0]["reasoning_content"] != "think  \n" {
		t.Errorf("in-reply reasoning: %v", in[0])
	}
	delete(in[0], "reasoning_content")
	if !reflect.DeepEqual(in, m[1:3]) {
		t.Errorf("in-reply messages differ from history:\n%v\n%v", in, m[1:3])
	}
	// A failed reply is left out with its steps.
	s.SaveVariant(store.Variant{ID: tn.VariantID, Status: store.VariantError, Steps: steps})
	if h, _ := s.History(c.ID, 2); len(h) != 1 {
		t.Errorf("failed reply in history: %+v", h)
	}
}
