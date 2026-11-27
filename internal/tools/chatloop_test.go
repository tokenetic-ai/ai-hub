package tools

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func TestToolRegistryChecksTools(t *testing.T) {
	tr := &ToolRegistry{}
	ok := echoTool(config.ApproveAuto)
	bad := ok
	bad.Name = "has space"
	norun := ok
	norun.Name, norun.Run = "norun", nil
	tr.Add(testTools{tools: []ChatTool{ok, ok, bad, norun}})
	got := tr.ForChat(ToolCtx{Prefs: map[string]any{"test": true}})
	if len(got) != 1 || got[0].Name != "echo" || got[0].Source != SourceBuiltin || got[0].Approve != config.ApproveAuto {
		t.Fatalf("tools: %+v", got)
	}
	if string(got[0].Schema) != `{"properties":{"text":{"type":"string"}},"required":["text"],"type":"object"}` {
		t.Errorf("schema: %s", got[0].Schema)
	}
	if tr.ForChat(ToolCtx{}) != nil {
		t.Error("tools offered to a chat with the switch off")
	}
	if tg := tr.Toggles(ToolCtx{}); len(tg) != 1 || tg[0].Key != "test" {
		t.Errorf("toggles: %+v", tg)
	}
	var many []ChatTool
	for i := 0; i < MaxToolsPerRequest+5; i++ {
		t := ok
		t.Name = "t" + string(rune('a'+i/26)) + string(rune('a'+i%26))
		many = append(many, t)
	}
	tr2 := &ToolRegistry{}
	tr2.Add(testTools{tools: many})
	if n := len(tr2.ForChat(ToolCtx{Prefs: map[string]any{"test": true}})); n != MaxToolsPerRequest {
		t.Errorf("%d tools, want the cap %d", n, MaxToolsPerRequest)
	}
	for in, want := range map[string]string{
		`{"type":"string"}`: `{"type":"object"}`,
		`not json`:          `{"type":"object"}`,
		`{"properties":{"a":{"x-mcp-header":"h","type":"string","$schema":"s"}}}`: `{"properties":{"a":{"type":"string"}},"type":"object"}`,
	} {
		if got := string(cleanToolSchema(json.RawMessage(in))); got != want {
			t.Errorf("cleanToolSchema(%s) = %s, want %s", in, got, want)
		}
	}
}

func TestToolStepsSurviveARestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	s, err := store.OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := s.CreateChat("", "", "m", nil, "")
	tn, _ := s.AppendTurn(c.ID, "hi", "m", nil)
	steps := []store.ToolStep{{Round: 1, Calls: []store.ToolCall{
		{ID: "a", Name: "echo", Args: `{}`, Status: CallDone, Result: "ok"},
		{ID: "b", Name: "ask_echo", Args: `{}`, Status: store.CallPending, Asking: true},
	}}}
	if err := s.SaveVariant(store.Variant{ID: tn.VariantID, Status: store.VariantStreaming, Steps: steps}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s, err = store.OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	msgs, _ := s.Messages(c.ID)
	v := msgs[1].Variants[0]
	if v.Status != store.VariantStopped || len(v.Steps) != 1 {
		t.Fatalf("after restart: %+v", v)
	}
	a, b := v.Steps[0].Calls[0], v.Steps[0].Calls[1]
	if a.Status != CallDone || b.Status != store.CallInterrupted || b.Asking || b.Result == "" {
		t.Errorf("calls after restart: %+v %+v", a, b)
	}
}
