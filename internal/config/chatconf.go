package config

import (
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"
)

// ChatConf is the general chat settings (Settings, Chat): what every chat in
// the UI uses unless its own Chat settings set something else. A sampling
// value left unset isn't sent, so the instance's own applies (llama-server's
// default, or its --temp/--top-p... flags). Only the UI's chats use these,
// never /v1.
type ChatConf struct {
	// SystemPrompt goes first in every chat, before the chat's own prompt; a
	// chat can leave it out ("sys_general": false in its params).
	SystemPrompt  string   `yaml:"system_prompt,omitempty" json:"system_prompt"`
	Temperature   *float64 `yaml:"temperature,omitempty" json:"temperature"`
	TopP          *float64 `yaml:"top_p,omitempty" json:"top_p"`
	MinP          *float64 `yaml:"min_p,omitempty" json:"min_p"`
	TopK          *int     `yaml:"top_k,omitempty" json:"top_k"`
	RepeatPenalty *float64 `yaml:"repeat_penalty,omitempty" json:"repeat_penalty"`
	// MaxTokens caps each reply; 0 means no cap.
	MaxTokens int `yaml:"max_tokens,omitempty" json:"max_tokens"`
	// Voice ("instance|voice id") and VoiceLang are the read-aloud defaults.
	// The browser sends them with each speech request; the server keeps them
	// so every browser shares them.
	Voice     string `yaml:"voice,omitempty" json:"voice"`
	VoiceLang string `yaml:"voice_lang,omitempty" json:"voice_lang"`
	// MCPServers are the MCP servers whose tools are on in chats that didn't
	// pick themselves (params.tools.mcp).
	MCPServers []string `yaml:"mcp_servers,omitempty" json:"mcp_servers"`
	// WebSearch is whether the composer's Web switch is on in chats that
	// didn't flip it themselves.
	WebSearch bool `yaml:"web_search,omitempty" json:"web_search"`
	// ReadPages is whether the composer's Read pages switch is on in chats
	// that didn't flip it themselves (default true).
	ReadPages *bool `yaml:"read_pages,omitempty" json:"read_pages,omitempty"`
	// NewChatModel is the instance new chats start with, for everyone who
	// hasn't picked another one; "" (or one that isn't running) leaves it to
	// the first running model.
	NewChatModel string `yaml:"new_chat_model,omitempty" json:"new_chat_model"`
	// MaxFilesMB caps the files each person's chats keep (attachments and
	// pictures made in them), in MB; 0 is DefaultMaxFilesMB.
	MaxFilesMB int `yaml:"max_files_mb,omitempty" json:"max_files_mb"`
}

const MaxSystemPrompt = 32 << 10

// DefaultMaxFilesMB is chat.max_files_mb when it isn't set: 2 GB a person.
// MaxFilesLimitMB is the most it may be (1 TB).
const (
	DefaultMaxFilesMB = 2048
	MaxFilesLimitMB   = 1 << 20
)

// ReadPagesOn is whether the Read pages switch starts on in a new chat.
func (c ChatConf) ReadPagesOn() bool { return c.ReadPages == nil || *c.ReadPages }

// FilesQuota is the bytes of files each person's chats may keep.
func (c ChatConf) FilesQuota() int64 {
	if c.MaxFilesMB <= 0 {
		return DefaultMaxFilesMB << 20
	}
	return int64(c.MaxFilesMB) << 20
}

var voiceLangRe = regexp.MustCompile(`^[a-z]{2,3}$`)

// clean trims the text fields and checks every value is in range.
func (c ChatConf) clean() (ChatConf, error) {
	c.SystemPrompt = strings.TrimSpace(c.SystemPrompt)
	c.Voice = strings.TrimSpace(c.Voice)
	c.VoiceLang = strings.ToLower(strings.TrimSpace(c.VoiceLang))
	c.NewChatModel = strings.TrimSpace(c.NewChatModel)
	if c.NewChatModel != "" && validateInstanceName(c.NewChatModel) != nil {
		return c, fmt.Errorf("chat.new_chat_model %q is not an instance name", c.NewChatModel)
	}
	if c.VoiceLang == "auto" {
		c.VoiceLang = ""
	}
	if len(c.SystemPrompt) > MaxSystemPrompt {
		return c, fmt.Errorf("chat.system_prompt is longer than %d KB", MaxSystemPrompt>>10)
	}
	if !utf8.ValidString(c.SystemPrompt) {
		return c, fmt.Errorf("chat.system_prompt is not valid UTF-8")
	}
	for _, f := range []struct {
		name   string
		v      *float64
		lo, hi float64
	}{{"temperature", c.Temperature, 0, 5}, {"top_p", c.TopP, 0, 1}, {"min_p", c.MinP, 0, 1}, {"repeat_penalty", c.RepeatPenalty, 0, 5}} {
		if f.v != nil && (math.IsNaN(*f.v) || *f.v < f.lo || *f.v > f.hi) {
			return c, fmt.Errorf("chat.%s must be from %g to %g", f.name, f.lo, f.hi)
		}
	}
	if c.TopK != nil && (*c.TopK < 0 || *c.TopK > 10000) {
		return c, fmt.Errorf("chat.top_k must be from 0 to 10000")
	}
	if c.MaxTokens < 0 || c.MaxTokens > 1<<20 {
		return c, fmt.Errorf("chat.max_tokens must be from 0 (no limit) to %d", 1<<20)
	}
	if c.MaxFilesMB < 0 || c.MaxFilesMB > MaxFilesLimitMB {
		return c, fmt.Errorf("chat.max_files_mb must be from 1 to %d (0 means %d)", MaxFilesLimitMB, DefaultMaxFilesMB)
	}
	if len(c.Voice) > 200 || strings.ContainsFunc(c.Voice, func(r rune) bool { return r < ' ' }) {
		return c, fmt.Errorf("chat.voice must be instance|voice")
	}
	if c.VoiceLang != "" && !voiceLangRe.MatchString(c.VoiceLang) {
		return c, fmt.Errorf("chat.voice_lang must be a language code such as en, or auto")
	}
	var ids []string
	for _, id := range c.MCPServers {
		if !mcpServerIDRe.MatchString(id) {
			return c, fmt.Errorf("chat.mcp_servers: %q isn't an MCP server id", id)
		}
		if !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) > 64 {
		return c, fmt.Errorf("chat.mcp_servers lists more than 64 servers")
	}
	c.MCPServers = ids
	return c, nil
}
