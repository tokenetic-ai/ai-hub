package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// ChatTool is one tool a chat model may call during a reply. Built-ins come
// from web_tools; MCP servers add theirs (phase 10) through a toolSource.
type ChatTool struct {
	Name        string          // as the model sees it: web_search, fetch_url, <server>_<tool>
	Description string          // for the model, and the approval card
	Schema      json.RawMessage // JSON Schema of the arguments (root type object)
	Source      string          // "builtin" or "mcp:<server>"
	Approve     string          // approveAuto or approveAsk
	// Digest is the source's configuration digest (phase 10); a grant made
	// under another digest no longer applies.
	Digest string
	// Timeout bounds one call; 0 means defaultToolTimeout.
	Timeout time.Duration
	// Prompt is a line for the system prompt while this tool is offered,
	// like how to cite its results.
	Prompt string
	// Doing and Done describe a call for the status line ("Searching the web
	// for …") and the card ("Searched the web: …"); nil means "Running x"
	// and "Used x".
	Doing, Done func(args json.RawMessage) string
	Run         func(ctx context.Context, args json.RawMessage) ToolResult
	// Effect is what an MCP tool says it does, for the approval card: "read"
	// (read-only), "write" (changes things, not destructively) or
	// "destructive"; "" for built-ins.
	Effect string
	// GrantsAfter (unix ms): grants made before it don't cover this tool,
	// because its definition changed then (MCP pins).
	GrantsAfter int64
	// Wrap marks a result (truncated already) for the model, like MCP's
	// <tool_result … untrusted="true">; nil sends it as it is.
	Wrap func(result string) string
	// Report hears how each call ended (done, error, denied), for counts and
	// the activity feed.
	Report func(c store.ToolCall)
}

// ToolResult is what one call produced.
type ToolResult struct {
	Text    string          // what the model gets (truncated by the loop)
	Display json.RawMessage // what the UI card shows (e.g. the result list); optional
	Summary string          // a few words for the card's line, like "6 results"
	Images  []ToolImage     // PNG/JPEG only (signature checked)
	Err     string          // a tool error, given to the model as the result
}

type ToolImage struct {
	Mime string
	Data []byte
}

const SourceBuiltin = "builtin"

const MaxToolsPerRequest = 32

var ToolNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

func (t ChatTool) DoingValue(args json.RawMessage) string {
	if t.Doing != nil {
		if s := t.Doing(args); s != "" {
			return s
		}
	}
	return "Running " + t.Name
}

func (t ChatTool) DoneValue(args json.RawMessage) string {
	if t.Done != nil {
		if s := t.Done(args); s != "" {
			return s
		}
	}
	return "Used " + t.Name
}

func (t ChatTool) WrapValue(result string) string {
	if t.Wrap == nil {
		return result
	}
	return t.Wrap(result)
}

func (t ChatTool) ReportValue(c store.ToolCall) {
	if t.Report != nil {
		t.Report(c)
	}
}

// ToolReplyKey carries the reply a call runs in, for tools whose result
// numbering goes on across the calls of one reply (web_search's [n]).
type ToolReplyKey struct{}

type ToolReplyState struct {
	mu      sync.Mutex
	Numbers int
}

// TakeResultNumbers reserves n result numbers for a call and returns the
// first; they go on across the calls of one reply (1 outside a reply).
func TakeResultNumbers(ctx context.Context, n int) int {
	st, _ := ctx.Value(ToolReplyKey{}).(*ToolReplyState)
	if st == nil {
		return 1
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	first := st.Numbers + 1
	st.Numbers += max(n, 0)
	return first
}

// ToolCtx says which chat and whose reply a tool source is asked about.
// ChatID and Inst are empty for the composer of a chat not created yet.
type ToolCtx struct {
	ChatID string
	UserID string
	Admin  bool
	Inst   *supervisor.Instance
	// Prefs is the chat's params.tools: the switches it turned on or off;
	// a key it doesn't hold follows the general default.
	Prefs map[string]any
	// Ctx is the reply's context while its tools are collected; nil
	// otherwise.
	Ctx context.Context
	// ProjectID is the Docs project the chat is in; "" for none.
	ProjectID string
}

// On reports whether the chat turned switch key on, def when it didn't say.
func (tc ToolCtx) On(key string, def bool) bool {
	if b, ok := tc.Prefs[key].(bool); ok {
		return b
	}
	return def
}

// ToolToggle is a switch a source adds to the composer, saved per chat as
// params.tools.<Key> (like Think).
type ToolToggle struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Title string `json:"title"`
	Icon  string `json:"icon,omitempty"`
	// On is the general default for chats that don't set it.
	On bool `json:"on"`
	// Server is set for an MCP server's switch, saved per chat as
	// params.tools.mcp.<Server>: true, false or the picked tools' names.
	// Tools is its tools when they are known (Listed), Where its command
	// line or URL (admins only), Note why it can't be used now.
	Server string       `json:"server,omitempty"`
	Listed bool         `json:"listed,omitempty"`
	Tools  []ToolChoice `json:"tools,omitempty"`
	Where  string       `json:"where,omitempty"`
	Note   string       `json:"note,omitempty"`
}

// ToolSource offers tools to chats: the built-ins of web_tools, MCP servers.
type ToolSource interface {
	// Toggles are the composer switches this source has for tc's user.
	Toggles(tc ToolCtx) []ToolToggle
	// Tools are the tools a reply in tc's chat may call now.
	Tools(tc ToolCtx) []ChatTool
}

type ToolRegistry struct {
	mu      sync.RWMutex
	sources []ToolSource
}

func (tr *ToolRegistry) Add(s ToolSource) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.sources = append(tr.sources, s)
}

func (tr *ToolRegistry) list() []ToolSource {
	tr.mu.RLock()
	defer tr.mu.RUnlock()
	return append([]ToolSource(nil), tr.sources...)
}

// Toggles lists every source's composer switches, each key once.
func (tr *ToolRegistry) Toggles(tc ToolCtx) []ToolToggle {
	out := []ToolToggle{}
	seen := map[string]bool{}
	for _, s := range tr.list() {
		for _, t := range s.Toggles(tc) {
			if t.Key == "" || seen[t.Key] {
				continue
			}
			seen[t.Key] = true
			out = append(out, t)
		}
	}
	return out
}

// ForChat collects the tools a reply may call: valid, unique names, schemas
// llama-server's grammar accepts, at most maxToolsPerRequest.
func (tr *ToolRegistry) ForChat(tc ToolCtx) []ChatTool {
	var out []ChatTool
	seen := map[string]bool{}
	for _, s := range tr.list() {
		for _, t := range s.Tools(tc) {
			switch {
			case !ToolNameRe.MatchString(t.Name) || t.Run == nil:
				log.Printf("chat tools: skipping %q from %s: needs a name of letters, digits, _ or - and a Run", t.Name, t.Source)
				continue
			case seen[t.Name]:
				log.Printf("chat tools: skipping a second tool named %s (from %s)", t.Name, t.Source)
				continue
			case len(out) == MaxToolsPerRequest:
				log.Printf("chat tools: more than %d tools for one reply; %s and the rest are left out", MaxToolsPerRequest, t.Name)
				return out
			}
			seen[t.Name] = true
			if t.Source == "" {
				t.Source = SourceBuiltin
			}
			if t.Approve != config.ApproveAsk {
				t.Approve = config.ApproveAuto
			}
			t.Schema = cleanToolSchema(t.Schema)
			out = append(out, t)
		}
	}
	return out
}

// cleanToolSchema makes a schema llama-server turns into a grammar: no
// $schema or x-mcp-header keys (#30321), an object at the root.
func cleanToolSchema(raw json.RawMessage) json.RawMessage {
	var v any
	if json.Unmarshal(raw, &v) != nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	root, ok := stripSchemaKeys(v).(map[string]any)
	if !ok {
		return json.RawMessage(`{"type":"object"}`)
	}
	root["type"] = "object"
	b, err := json.Marshal(root)
	if err != nil {
		return json.RawMessage(`{"type":"object"}`)
	}
	return b
}

func stripSchemaKeys(v any) any {
	switch x := v.(type) {
	case map[string]any:
		delete(x, "$schema")
		delete(x, "x-mcp-header")
		for k, e := range x {
			x[k] = stripSchemaKeys(e)
		}
	case []any:
		for i, e := range x {
			x[i] = stripSchemaKeys(e)
		}
	}
	return v
}

const DecideTimeout = "timeout" // nobody answered in time; counts as denied

// Tool call statuses.
const (
	CallDenied = "denied"
	CallDone   = "done"
	CallError  = "error"
)

func TruncateResult(s string, limit int) string {
	if len(s) <= limit {
		return s
	}
	cut := max(limit, 0)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n[truncated: %d more bytes]", len(s)-cut)
}

// ToolChoice is one tool of a server in the composer's Tools menu.
type ToolChoice struct {
	Name   string `json:"name"` // the server's name for it, saved in params.tools.mcp
	Model  string `json:"model_name"`
	Title  string `json:"title,omitempty"`
	Desc   string `json:"description,omitempty"`
	Effect string `json:"effect,omitempty"`
	Asks   bool   `json:"asks,omitempty"` // each call waits for the user
	// Held: it changed its definition and isn't offered until an admin
	// accepts the change.
	Held bool `json:"held,omitempty"`
}
