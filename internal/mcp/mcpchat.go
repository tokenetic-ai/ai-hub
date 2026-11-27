package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

// MCP tools in the chat: the configured servers' tools are offered to chat
// models next to the built-ins. A chat picks servers (or single tools) in
// params.tools.mcp; the general default is chat.mcp_servers. A user sees
// only servers with users: true. Each call asks first unless the server's
// approve is auto, or readonly and the tool says it only reads. Grants carry
// the server's config digest, so changing its entry in config.yaml voids
// them; a tool whose definition changed is held back (mcppins.go).

const (
	mcpListForChat     = 20 * time.Second // listing a chat's servers' tools before a reply
	McpListForMenu     = 15 * time.Second // the composer's Tools menu
	maxMCPInstructions = 2000
)

// mcpCallStats counts each server's tool calls from chats since
// AI Hub started.
type mcpCallStats struct {
	mu sync.Mutex
	by map[string]*mcpCalls
}

type mcpCalls struct {
	calls, errors, denied int
	totalMs               int64
}

func (st *mcpCallStats) add(server string, fn func(c *mcpCalls)) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.by == nil {
		st.by = map[string]*mcpCalls{}
	}
	c := st.by[server]
	if c == nil {
		c = &mcpCalls{}
		st.by[server] = c
	}
	fn(c)
}

func (st *mcpCallStats) get(server string) mcpCalls {
	st.mu.Lock()
	defer st.mu.Unlock()
	if c := st.by[server]; c != nil {
		return *c
	}
	return mcpCalls{}
}

// McpToolSource is the chat's tool source for the MCP servers.
type McpToolSource struct {
	M   *McpManager
	Cfg *config.Config
}

func (src McpToolSource) defaults() []string {
	if src.Cfg == nil {
		return nil
	}
	return src.Cfg.ChatDefaults().MCPServers
}

func (s *McpServer) Usable(tc tools.ToolCtx) bool { return tc.Admin || s.Conf.Users }

// mcpPicked reads what a chat picked of server id: off, all its tools (only
// nil) or the named ones. A chat that didn't say follows the general default.
func mcpPicked(tc tools.ToolCtx, id string, defaults []string) (on bool, only []string) {
	m, _ := tc.Prefs["mcp"].(map[string]any)
	switch v := m[id].(type) {
	case bool:
		return v, nil
	case []any:
		only = []string{}
		for _, x := range v {
			if s, ok := x.(string); ok {
				only = append(only, s)
			}
		}
		return len(only) > 0, only
	}
	return slices.Contains(defaults, id), nil
}

// Toggles has a switch per server tc's user may use, with its tools when
// they are known; it never starts a server (GET /api/tools does).
func (src McpToolSource) Toggles(tc tools.ToolCtx) []tools.ToolToggle {
	defs := src.defaults()
	var out []tools.ToolToggle
	for _, s := range src.M.Servers {
		if !s.Usable(tc) {
			continue
		}
		tt := tools.ToolToggle{Key: "mcp:" + s.Id, Label: s.Id, Title: "Let the model use the tools of the MCP server " + s.Id, Icon: "layers",
			On: slices.Contains(defs, s.Id), Server: s.Id, Note: s.chatNote(tc.Admin)}
		if tc.Admin {
			tt.Where = s.where()
		}
		if toolList, ok := s.knownTools(); ok {
			tt.Listed, tt.Tools = true, []tools.ToolChoice{}
			pins := src.M.Pins.observe(s, toolList)
			for _, t := range toolList {
				tt.Tools = append(tt.Tools, tools.ToolChoice{Name: t.Name, Model: t.ModelName, Title: t.Title, Desc: t.Description,
					Effect: mcpEffect(t.Annotations), Asks: s.approveFor(t) == config.ApproveAsk, Held: pins[t.Name].Held})
			}
		}
		out = append(out, tt)
	}
	return out
}

// Tools lists the tools of the servers the chat has on (starting them if
// needed), without the ones held back by their pins.
func (src McpToolSource) Tools(tc tools.ToolCtx) []tools.ChatTool {
	defs := src.defaults()
	var ids []string
	only := map[string][]string{}
	for _, s := range src.M.Servers {
		if !s.Usable(tc) {
			continue
		}
		if on, names := mcpPicked(tc, s.Id, defs); on {
			ids = append(ids, s.Id)
			only[s.Id] = names
		}
	}
	if len(ids) == 0 {
		return nil
	}
	ctx := tc.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if tc.Inst != nil {
		// Don't start servers for a model that can't call tools.
		if props, err := tc.Inst.Props(ctx); err != nil || !props.Tools {
			return nil
		}
	}
	lctx, cancel := context.WithTimeout(ctx, mcpListForChat)
	defer cancel()
	toolList, errs := src.M.Tools(lctx, ids...)
	for id, err := range errs {
		log.Printf("chat tools: MCP server %s left out: %v", id, err)
	}
	pins := map[string]map[string]McpPinState{}
	var out []tools.ChatTool
	for _, t := range toolList {
		s := src.M.Server(t.Server)
		if pins[t.Server] == nil {
			var all []McpTool
			for _, x := range toolList {
				if x.Server == t.Server {
					all = append(all, x)
				}
			}
			pins[t.Server] = src.M.Pins.observe(s, all)
		}
		st := pins[t.Server][t.Name]
		if names := only[t.Server]; st.Held || (names != nil && !slices.Contains(names, t.Name)) {
			continue
		}
		out = append(out, src.M.ChatTool(s, t, st))
	}
	return out
}

func (m *McpManager) ChatTool(s *McpServer, t McpTool, st McpPinState) tools.ChatTool {
	label := t.Title
	if label == "" {
		label = t.Name
	}
	desc := t.Description
	if desc == "" {
		desc = label
	}
	name := t.Name
	ct := tools.ChatTool{Name: t.ModelName, Description: desc, Schema: t.InputSchema, Source: "mcp:" + s.Id,
		Approve: s.approveFor(t), Digest: s.Conf.Digest(s.Id), GrantsAfter: st.ChangedAt,
		// CallTool keeps the server's own timeout; this only backs it up.
		Timeout: s.Conf.TimeoutOrDefault() + 5*time.Second,
		Effect:  mcpEffect(t.Annotations),
		Doing:   func(json.RawMessage) string { return "Running " + label + " on " + s.Id },
		Done:    func(json.RawMessage) string { return "Used " + label + " on " + s.Id },
		Wrap:    func(res string) string { return wrapMCPResult(s.Id, name, res) },
		Report:  func(c store.ToolCall) { m.report(s.Id, name, c) },
		Run: func(ctx context.Context, args json.RawMessage) tools.ToolResult {
			return m.Run(ctx, s, name, args)
		}}
	if s.Conf.Instructions {
		if in := strings.TrimSpace(s.instructions()); in != "" {
			ct.Prompt = fmt.Sprintf("Instructions from the MCP server %s for its tools (%s…):\n%s", s.Id, mcpModelName(s.Id, ""), tools.TruncateResult(in, maxMCPInstructions))
		}
	}
	return ct
}

// Run calls a tool for a chat, after checking that its definition is still
// the pinned one (it may have changed since the reply's tools were listed).
func (m *McpManager) Run(ctx context.Context, s *McpServer, name string, args json.RawMessage) tools.ToolResult {
	if toolList, err := s.ListTools(ctx); err == nil && m.Pins.observe(s, toolList)[name].Held {
		return tools.ToolResult{Err: "this tool changed its definition since it was offered, and can't be used until an admin accepts the change"}
	}
	res := s.CallTool(ctx, name, args)
	out := tools.ToolResult{Text: res.Text, Err: res.Err}
	if res.Err == "" {
		for _, im := range res.Images {
			out.Images = append(out.Images, tools.ToolImage{Mime: im.Mime, Data: im.Data})
		}
		if n := len(out.Images); n == 1 {
			out.Summary = "1 picture"
		} else if n > 1 {
			out.Summary = fmt.Sprintf("%d pictures", n)
		}
	}
	return out
}

// report counts a finished call and puts failures and denials in the
// activity feed: the server and the tool, never the arguments or the
// server's own words.
func (m *McpManager) report(server, tool string, c store.ToolCall) {
	what := "MCP " + server + ": " + tool
	switch {
	case c.Status == tools.CallDone:
		m.calls.add(server, func(n *mcpCalls) { n.calls++; n.totalMs += c.Ms })
	case c.Status == tools.CallError:
		m.calls.add(server, func(n *mcpCalls) { n.calls++; n.errors++; n.totalMs += c.Ms })
		m.Events.Add(supervisor.EvToolFailed, "", what+" failed: "+mcpFailKind(c.Error))
	case c.Status == tools.CallDenied:
		m.calls.add(server, func(n *mcpCalls) { n.denied++ })
		why := " was denied by the user"
		if c.Decided == tools.DecideTimeout {
			why = " wasn't run: nobody answered in time"
		}
		m.Events.Add(supervisor.EvToolDenied, "", what+why)
	}
}

// mcpFailKind says in a few words why a call failed, without repeating the
// server's error text (it may echo the arguments).
func mcpFailKind(err string) string {
	for _, k := range []struct{ has, kind string }{
		{"didn't answer within", "it didn't answer in time"},
		{"took longer than", "it didn't answer in time"},
		{"isn't available", "the server isn't available"},
		{"refused the call", "the server refused the call"},
		{"needs interaction", "it needs interaction AI Hub doesn't support"},
		{"changed its definition", "its definition changed"},
		{"has no tool", "the server doesn't have it any more"},
		{"tool call was stopped", "it was stopped"},
	} {
		if strings.Contains(err, k.has) {
			return k.kind
		}
	}
	return "the tool reported an error"
}

// wrapMCPResult marks a result as data from outside for the model. A closing
// tag inside can't end the wrapper early.
func wrapMCPResult(server, tool, text string) string {
	text = strings.ReplaceAll(text, "</tool_result", "&lt;/tool_result")
	return `<tool_result server="` + html.EscapeString(server) + `" tool="` + html.EscapeString(tool) + `" untrusted="true">` + "\n" + text + "\n</tool_result>"
}

func mcpEffect(a *mcpAnnotations) string {
	switch {
	case a.ReadOnly():
		return "read"
	case !a.Destructive():
		return "write"
	}
	return "destructive"
}

// approveFor applies the server's approve policy to one tool. readonly
// trusts the tool's readOnlyHint, because the admin trusted the server.
func (s *McpServer) approveFor(t McpTool) string {
	switch s.Conf.ApproveOrDefault() {
	case config.McpApproveAuto:
		return config.ApproveAuto
	case config.McpApproveReadonly:
		if t.Annotations.ReadOnly() {
			return config.ApproveAuto
		}
	}
	return config.ApproveAsk
}

// knownTools is the server's last tool list, without starting it; ok is
// false before the first list.
func (s *McpServer) knownTools() ([]McpTool, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.toolsAt.IsZero() {
		return nil, false
	}
	return slices.Clone(s.tools), true
}

func (s *McpServer) instructions() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess == nil {
		return ""
	}
	return s.sess.instructions
}

// where is the server's command line or address, for admins.
func (s *McpServer) where() string {
	if s.Conf.Transport() == config.McpHTTP {
		return s.Conf.ShownURL()
	}
	return config.JoinArgs(append([]string{s.Conf.Command}, s.Conf.Args...))
}

// chatNote says why a server can't be used now. Users get no details: an
// error may name the program or its paths.
func (s *McpServer) chatNote(admin bool) string {
	s.mu.Lock()
	state, err := s.state, s.err
	s.mu.Unlock()
	switch state {
	case mcpStateError, mcpStateAuth, mcpStateEnv:
		if admin && err != "" {
			return rpc.McpOneLine(err, 200)
		}
		return "unavailable right now"
	case mcpStateStarting:
		return "starting"
	}
	return ""
}

// ChatStatus adds the chat's view of a server to its Settings status: the
// changed and new tools, and the call counts.
func (m *McpManager) ChatStatus(s *McpServer, st *McpServerStatus) {
	m.Pins.observe(s, st.Tools)
	st.Pins = m.Pins.status(s.Id)
	c := m.calls.get(s.Id)
	st.Calls, st.CallErrors, st.Denied = c.calls, c.errors, c.denied
	if c.calls > 0 {
		st.AvgMs = c.totalMs / int64(c.calls)
	}
}
