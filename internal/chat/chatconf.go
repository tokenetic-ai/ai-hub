package chat

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// ChatParams is the subset of a chat's saved settings sent to llama-server,
// with the general chat settings filled in where the chat sets nothing. The
// UI stores them loosely (a number may be a string), so each is optional.
type ChatParams struct {
	System string
	Think  bool
	Size   string // WxH, for image-gen
	// LoRAs are the image models' picked LoRAs, by instance name.
	LoRAs map[string][]config.LoraPick
	// ToolPrefs is params.tools (which tool switches the chat turned on or
	// off); Grants are params.tool_grants (tools it may call without asking).
	ToolPrefs map[string]any
	Grants    []store.ToolGrant
	// Project is the Docs project the chat is in; nil for none.
	Project *store.Project
	// User is who asked for the reply (set by the chat API, not params).
	User *auth.User
	opts map[string]any
}

// ParseChatParams merges a chat's params over the general chat settings. The
// system prompt is the general one, then the project's instructions, then the
// chat's own.
func ParseChatParams(raw json.RawMessage, gen config.ChatConf, project *store.Project) ChatParams {
	p := ChatParams{Think: true, opts: map[string]any{}, Project: project}
	var m map[string]any
	if json.Unmarshal(raw, &m) != nil {
		m = nil
	}
	num := func(k string) (float64, bool) {
		switch v := m[k].(type) {
		case float64:
			return v, true
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
			return f, err == nil
		}
		return 0, false
	}
	var parts []string
	if b, ok := m["sys_general"].(bool); (!ok || b) && gen.SystemPrompt != "" {
		parts = append(parts, gen.SystemPrompt)
	}
	if project != nil && strings.TrimSpace(project.Instructions) != "" {
		parts = append(parts, strings.TrimSpace(project.Instructions))
	}
	if s, ok := m["sys"].(string); ok && strings.TrimSpace(s) != "" {
		parts = append(parts, strings.TrimSpace(s))
	}
	p.System = strings.Join(parts, "\n\n")
	if b, ok := m["think"].(bool); ok {
		p.Think = b
	}
	if s, ok := m["size"].(string); ok {
		p.Size = s
	}
	if t, ok := m["tools"].(map[string]any); ok {
		p.ToolPrefs = t
	}
	p.Grants = ParseGrants(m["tool_grants"])
	if byInst, ok := m["loras"].(map[string]any); ok {
		p.LoRAs = map[string][]config.LoraPick{}
		for inst, v := range byInst {
			items, _ := v.([]any)
			for _, it := range items {
				o, _ := it.(map[string]any)
				id, _ := o["id"].(string)
				w, ok := o["w"].(float64)
				if !ok {
					w = 1
				}
				if id != "" {
					p.LoRAs[inst] = append(p.LoRAs[inst], config.LoraPick{ID: id, W: w})
				}
			}
		}
	}
	for _, o := range []struct {
		key, opt string
		gen      *float64
	}{{"temp", "temperature", gen.Temperature}, {"top_p", "top_p", gen.TopP}, {"min_p", "min_p", gen.MinP}, {"rep", "repeat_penalty", gen.RepeatPenalty}} {
		if v, ok := num(o.key); ok && v >= 0 {
			p.opts[o.opt] = v
		} else if o.gen != nil {
			p.opts[o.opt] = *o.gen
		}
	}
	if v, ok := num("top_k"); ok && v >= 0 {
		p.opts["top_k"] = int(v)
	} else if gen.TopK != nil {
		p.opts["top_k"] = *gen.TopK
	}
	// A chat's 0 means no limit even when the general settings have one.
	if v, ok := num("max"); ok && v >= 0 {
		if v > 0 {
			p.opts["max_tokens"] = int(v)
		}
	} else if gen.MaxTokens > 0 {
		p.opts["max_tokens"] = gen.MaxTokens
	}
	if v, ok := num("seed"); ok {
		p.opts["seed"] = int64(v)
	}
	return p
}
