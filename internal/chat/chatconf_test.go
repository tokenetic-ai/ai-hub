package chat

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestChatParamsFollowTheGeneralSettings(t *testing.T) {
	gen := config.ChatConf{SystemPrompt: "Answer in Russian.", Temperature: fp(0.4), TopK: ip(20), MaxTokens: 512}

	p := ParseChatParams(json.RawMessage(`{"sys":"  Be brief.  ","think":true}`), gen, nil)
	if p.System != "Answer in Russian.\n\nBe brief." {
		t.Errorf("general prompt first, then the chat's: %q", p.System)
	}
	if !reflect.DeepEqual(p.opts, map[string]any{"temperature": 0.4, "top_k": 20, "max_tokens": 512}) {
		t.Errorf("unset values come from the general settings, the rest isn't sent: %v", p.opts)
	}

	p = ParseChatParams(json.RawMessage(`{"sys_general":false,"temp":0.9,"top_k":"5","max":0,"top_p":0.8}`), gen, nil)
	if p.System != "" {
		t.Errorf("a chat can leave the general prompt out: %q", p.System)
	}
	if !reflect.DeepEqual(p.opts, map[string]any{"temperature": 0.9, "top_k": 5, "top_p": 0.8}) {
		t.Errorf("the chat's own values win; its max 0 means no limit: %v", p.opts)
	}

	p = ParseChatParams(json.RawMessage(`{"sys":"Only mine."}`), config.ChatConf{}, nil)
	if p.System != "Only mine." || len(p.opts) != 0 {
		t.Errorf("no general settings: %q %v", p.System, p.opts)
	}
	if p := ParseChatParams(nil, gen, nil); p.System != "Answer in Russian." || !p.Think {
		t.Errorf("a chat with no params: %+v", p)
	}
}
