package config

import (
	"strings"
	"testing"
)

func TestChatConfRules(t *testing.T) {
	for _, c := range []ChatConf{
		{Temperature: fp(5.5)}, {TopP: fp(1.2)}, {MinP: fp(-0.1)}, {RepeatPenalty: fp(9)}, {TopK: ip(-1)},
		{MaxTokens: -1}, {SystemPrompt: strings.Repeat("x", MaxSystemPrompt+1)}, {Voice: "a\nb"}, {VoiceLang: "english"},
	} {
		if _, err := c.clean(); err == nil {
			t.Errorf("accepted %+v", c)
		}
	}
	c, err := ChatConf{SystemPrompt: "  hi \n", Temperature: fp(0), TopK: ip(0), VoiceLang: "AUTO", Voice: " tts|me "}.clean()
	if err != nil || c.SystemPrompt != "hi" || c.VoiceLang != "" || c.Voice != "tts|me" || *c.Temperature != 0 {
		t.Errorf("clean: %+v %v", c, err)
	}
}
