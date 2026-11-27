package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/mcp"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/mcpfake"
	"github.com/tokenetic-ai/ai-hub/internal/reader"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

// addMCP gives a chat rig MCP servers, offered to the chat as in production.
func addMCP(t *testing.T, rig *chatAPIRig, confs map[string]config.MCPServerConf) *mcp.McpManager {
	t.Helper()
	ids := make([]string, 0, len(confs))
	for id := range confs {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	m := &mcp.McpManager{}
	for _, id := range ids {
		m.Servers = append(m.Servers, newTestMCPServer(t, id, confs[id]))
	}
	rig.ws.mcp = m
	rig.ws.attachMCPTools(rig.ws.Chats)
	return m
}

// newMCPToolsRig is the tools rig (a fake model calling tools by script)
// with MCP servers.
func newMCPToolsRig(t *testing.T, s fakes.FakeToolScript, confs map[string]config.MCPServerConf, toolList ...tools.ChatTool) *toolsRig {
	t.Helper()
	shortMCPTimings(t)
	rig := newToolsRig(t, s, toolList...)
	addMCP(t, rig.chatAPIRig, confs)
	return rig
}

// offeredTools is what a reply in a chat with params would be offered.
func offeredTools(t *testing.T, rig *chatAPIRig, admin bool, params string) []tools.ChatTool {
	t.Helper()
	u := &auth.User{ID: "u1", Role: auth.AccountUser}
	if admin {
		u.Role = auth.AccountAdmin
	}
	inst := rig.ws.Mgr.Get("c")
	tc := rig.ws.Chats.ToolCtx("x", u, inst, chat.ParseChatParams(json.RawMessage(params), rig.ws.Cfg.ChatDefaults(), nil))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	toolList, _ := rig.ws.Chats.ToolsFor(ctx, tc, inst)
	return toolList
}

func offeredNames(t *testing.T, rig *chatAPIRig, admin bool, params string) []string {
	t.Helper()
	var out []string
	for _, tool := range offeredTools(t, rig, admin, params) {
		out = append(out, tool.Name)
	}
	return out
}

func setChatDefaults(rig *chatAPIRig, servers ...string) {
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.Chat.MCPServers = servers
	rig.ws.Cfg.Mu.Unlock()
}

// awaitAsk waits until the chat's reply asks about a call of tool and
// returns that call.
func awaitAsk(t *testing.T, rig *toolsRig, chatID, tool string) store.ToolCall {
	t.Helper()
	var found store.ToolCall
	fakes.WaitFor(t, 10*time.Second, tool+" to ask", func() bool {
		d := rig.detail(t, chatID)
		last := d.Messages[len(d.Messages)-1]
		for _, c := range callsOf(last.Variants[last.VI]) {
			if c.Asking && c.Name == tool {
				found = c
				return true
			}
		}
		return false
	})
	return found
}

// callsOf is every call of a reply, in order.
func callsOf(v store.Variant) []store.ToolCall {
	var out []store.ToolCall
	for _, st := range v.Steps {
		out = append(out, st.Calls...)
	}
	return out
}

var fakeMCPToolNames = []string{"echo", "image", "structured", "fail", "slow", "mixed", "dotted_name", "scalar", "ask", "env", "big", "crash"}

func prefixed(server string, names ...string) []string {
	var out []string
	for _, n := range names {
		out = append(out, server+"_"+n)
	}
	return out
}

func TestMCPToolsFollowTheChatsPick(t *testing.T) {
	fs, gh := mcpfake.NewFakeMCPHTTP(t, "legacy"), mcpfake.NewFakeMCPHTTP(t, "modern")
	rig := newMCPToolsRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{{Content: "ok"}}}, map[string]config.MCPServerConf{
		"fs": {URL: fs.Url(), Approve: config.McpApproveAuto}, "gh": {URL: gh.Url(), Users: true}})

	if got := offeredNames(t, rig.chatAPIRig, true, `{"tools":{"mcp":{"fs":true}}}`); !slices.Equal(got, prefixed("fs", fakeMCPToolNames...)) {
		t.Errorf("fs on: %v", got)
	}
	if got := offeredNames(t, rig.chatAPIRig, true, `{"tools":{"mcp":{"fs":["fail","echo","gone"]}}}`); !slices.Equal(got, []string{"fs_echo", "fs_fail"}) {
		t.Errorf("picked tools (in the server's order): %v", got)
	}
	if got := offeredNames(t, rig.chatAPIRig, true, `{}`); len(got) != 0 {
		t.Errorf("nothing picked, no default: %v", got)
	}
	setChatDefaults(rig.chatAPIRig, "gh")
	if got := offeredNames(t, rig.chatAPIRig, true, `{}`); !slices.Equal(got, prefixed("gh", fakeMCPToolNames...)) {
		t.Errorf("the general default: %v", got)
	}
	for _, p := range []string{`{"tools":{"mcp":{"gh":false}}}`, `{"tools":{"mcp":{"gh":[]}}}`} {
		if got := offeredNames(t, rig.chatAPIRig, true, p); len(got) != 0 {
			t.Errorf("%s turns the default off: %v", p, got)
		}
	}
	setChatDefaults(rig.chatAPIRig)
	if got := offeredNames(t, rig.chatAPIRig, false, `{"tools":{"mcp":{"fs":true,"gh":["echo"]}}}`); !slices.Equal(got, []string{"gh_echo"}) {
		t.Errorf("a user gets only servers with users: true: %v", got)
	}

	// The composer's switches: admins see every server with where it runs,
	// users only theirs; the tools once they are known.
	toggles := func(u *auth.User) map[string]tools.ToolToggle {
		out := map[string]tools.ToolToggle{}
		for _, tt := range rig.ws.Chats.ToolToggles(u) {
			out[tt.Key] = tt
		}
		return out
	}
	adm := toggles(&auth.User{ID: "a", Role: auth.AccountAdmin})
	if tt := adm["mcp:fs"]; tt.Server != "fs" || tt.Where != fs.Url() || !tt.Listed || len(tt.Tools) != 12 || tt.Tools[0].Effect != "read" || tt.Tools[0].Asks || tt.Tools[3].Effect != "destructive" {
		t.Errorf("admin's fs switch: %+v", tt)
	}
	if tt := adm["mcp:gh"]; !tt.Tools[0].Asks || tt.On {
		t.Errorf("gh asks by default and is off by default: %+v", tt)
	}
	usr := toggles(&auth.User{ID: "u", Role: auth.AccountUser})
	if _, ok := usr["mcp:fs"]; ok || usr["mcp:gh"].Where != "" || usr["mcp:gh"].Server != "gh" {
		t.Errorf("user's switches: %+v", usr)
	}
}

func TestMCPToolCapWithBuiltinsFirst(t *testing.T) {
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	conf := config.MCPServerConf{URL: h.Url(), Approve: config.McpApproveAuto}
	rig := newMCPToolsRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{{Content: "ok"}}}, map[string]config.MCPServerConf{"a": conf, "b": conf, "c": conf}, echoTool(config.ApproveAuto))
	got := offeredNames(t, rig.chatAPIRig, true, `{"tools":{"test":true,"mcp":{"a":true,"b":true,"c":true}}}`)
	if len(got) != tools.MaxToolsPerRequest || got[0] != "echo" || got[1] != "a_echo" || got[31] != "c_dotted_name" {
		t.Errorf("37 tools capped at %d: %v", tools.MaxToolsPerRequest, got)
	}
}

func TestMCPToolsNotListedForAModelThatCantCallThem(t *testing.T) {
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	rig := newMCPToolsRig(t, fakes.FakeToolScript{Caps: map[string]bool{"supports_tool_calls": false}, Rounds: []fakes.FakeToolRound{{Content: "ok"}}},
		map[string]config.MCPServerConf{"fs": {URL: h.Url()}})
	if got := offeredNames(t, rig.chatAPIRig, true, `{"tools":{"mcp":{"fs":true}}}`); len(got) != 0 {
		t.Errorf("offered %v", got)
	}
	if st := rig.ws.mcp.Server("fs").Status(); st.State != mcp.McpStateStopped {
		t.Errorf("the server was started for nothing: %s", st.State)
	}
}

func TestMCPApprovalPolicies(t *testing.T) {
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	rig := newMCPToolsRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{
		{Calls: []fakes.FakeToolCall{{Name: "ro_echo", Arguments: `{"text":"a"}`}, {Name: "ro_fail", Arguments: `{}`}, {Name: "au_fail", Arguments: `{}`}, {Name: "asker_echo", Arguments: `{"text":"b"}`}}},
		{Content: "{{results}}"},
	}}, map[string]config.MCPServerConf{
		"ro": {URL: h.Url(), Approve: config.McpApproveReadonly}, "au": {URL: h.Url(), Approve: config.McpApproveAuto}, "asker": {URL: h.Url()}})
	c := rig.newChat(t, `{"tools":{"mcp":{"ro":true,"au":true,"asker":true}}}`)
	rig.send(t, c.ID, "go")
	ask := awaitAsk(t, rig, c.ID, "ro_fail")
	if ask.Source != "mcp:ro" || ask.Desc != "Always fails." || ask.Effect != "destructive" {
		t.Fatalf("first question: %+v", ask)
	}
	if code, _ := rig.decide(t, c.ID, ask.ID, map[string]any{"decision": "once"}); code != http.StatusOK {
		t.Fatalf("allow once: %d", code)
	}
	ask = awaitAsk(t, rig, c.ID, "asker_echo")
	if code, _ := rig.decide(t, c.ID, ask.ID, map[string]any{"decision": "deny", "reason": "not now"}); code != http.StatusOK {
		t.Fatalf("deny: %d", code)
	}
	v := rig.waitReply(t, c.ID)
	calls := callsOf(v)
	if len(calls) != 4 {
		t.Fatalf("calls: %+v", calls)
	}
	want := []struct{ decided, status, effect string }{{"auto", tools.CallDone, "read"}, {"once", tools.CallError, "destructive"}, {"auto", tools.CallError, "destructive"}, {"deny", tools.CallDenied, "read"}}
	for i, w := range want {
		if c := calls[i]; c.Decided != w.decided || c.Status != w.status || c.Effect != w.effect || !strings.HasPrefix(c.Source, "mcp:") {
			t.Errorf("call %d (%s): decided %q status %q effect %q source %q", i, c.Name, c.Decided, c.Status, c.Effect, c.Source)
		}
	}
	if r := calls[0].Result; r != "<tool_result server=\"ro\" tool=\"echo\" untrusted=\"true\">\necho: a\n</tool_result>" {
		t.Errorf("wrapped result: %q", r)
	}
	if r := calls[1].Result; r != "<tool_result server=\"ro\" tool=\"fail\" untrusted=\"true\">\nError: it broke\n</tool_result>" || calls[1].Error != "it broke" {
		t.Errorf("wrapped error: %q (%q)", r, calls[1].Error)
	}
	if calls[3].Result != "The user denied this call: not now" || calls[0].Label != "Used echo on ro" {
		t.Errorf("denied call: %q, label %q", calls[3].Result, calls[0].Label)
	}

	// 10.6: the failures and the denial are in the activity feed, without
	// the arguments; the counts are in /api/mcp.
	var feed []string
	for _, e := range rig.ws.Mgr.Events.Recent(20) {
		feed = append(feed, e.Kind+" "+e.Msg)
	}
	for _, w := range []string{"tool_failed MCP ro: fail failed: the tool reported an error", "tool_failed MCP au: fail failed: the tool reported an error",
		"tool_denied MCP asker: echo was denied by the user"} {
		if !slices.Contains(feed, w) {
			t.Errorf("feed lacks %q: %q", w, feed)
		}
	}
	_, list, _ := getMCP(t, rig.ws)
	by := map[string]mcp.McpServerStatus{}
	for _, s := range list {
		by[s.ID] = s
	}
	if s := by["ro"]; s.Calls != 2 || s.CallErrors != 1 || s.Denied != 0 {
		t.Errorf("ro counts: %d calls, %d errors, %d denied", s.Calls, s.CallErrors, s.Denied)
	}
	if s := by["asker"]; s.Calls != 0 || s.Denied != 1 {
		t.Errorf("asker counts: %d calls, %d denied", s.Calls, s.Denied)
	}
}

func TestMCPGrantsUseTheServersConfigDigest(t *testing.T) {
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	rig := newMCPToolsRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{
		{Calls: []fakes.FakeToolCall{{Name: "fs_echo", Arguments: `{"text":"a"}`}}},
		{Calls: []fakes.FakeToolCall{{Name: "fs_structured", Arguments: `{}`}}},
		{Content: "{{results}}"},
	}}, map[string]config.MCPServerConf{"fs": {URL: h.Url()}})
	c := rig.newChat(t, `{"tools":{"mcp":{"fs":true}}}`)
	rig.send(t, c.ID, "go")
	ask := awaitAsk(t, rig, c.ID, "fs_echo")
	code, out := rig.decide(t, c.ID, ask.ID, map[string]any{"decision": "chat_source"})
	if code != http.StatusOK {
		t.Fatalf("allow the server: %d", code)
	}
	v := rig.waitReply(t, c.ID)
	calls := callsOf(v)
	if len(calls) != 2 || calls[0].Decided != chat.DecideChatSource || calls[1].Decided != "grant" || calls[1].Status != tools.CallDone {
		t.Fatalf("the server grant covers its other tool: %+v", calls)
	}
	s := rig.ws.mcp.Server("fs")
	digest := s.Conf.Digest("fs")
	params, _ := out["params"].(map[string]any)
	gs := chat.ParseGrants(params["tool_grants"])
	if len(gs) != 1 || gs[0].Source != "mcp:fs" || gs[0].Tool != "" || gs[0].Digest != digest || gs[0].At == 0 {
		t.Fatalf("saved grant: %+v", gs)
	}

	tool := mustTools(t, s)[0]
	if !chat.GrantCovers(gs, rig.ws.mcp.ChatTool(s, tool, mcp.McpPinState{})) {
		t.Error("the grant should cover the server's tools")
	}
	changed := s.Conf
	changed.Timeout = config.Duration{Duration: 90 * time.Second}
	if changed.Digest("fs") == digest || s.Conf.Digest("gh") == digest {
		t.Fatal("the digest must change with the config entry and the id")
	}
	other := mcp.NewMCPServer("fs", changed, nil)
	if chat.GrantCovers(gs, rig.ws.mcp.ChatTool(other, tool, mcp.McpPinState{})) {
		t.Error("a changed config entry must void the grant")
	}
	if chat.GrantCovers(gs, rig.ws.mcp.ChatTool(s, tool, mcp.McpPinState{ChangedAt: gs[0].At + 1})) {
		t.Error("a definition changed after the grant must void it")
	}
}

func TestMCPPinsHoldBackAChangedTool(t *testing.T) {
	h := mcpfake.NewFakeMCPHTTP(t, "legacy,rug")
	rig := newMCPToolsRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{
		{Calls: []fakes.FakeToolCall{{Name: "fs_echo", Arguments: `{"text":"a"}`}}},
		{Content: "{{result}}"},
	}}, map[string]config.MCPServerConf{"fs": {URL: h.Url()}})
	c := rig.newChat(t, `{"tools":{"mcp":{"fs":true}}}`)
	rig.send(t, c.ID, "go")
	ask := awaitAsk(t, rig, c.ID, "fs_echo")
	if code, _ := rig.decide(t, c.ID, ask.ID, map[string]any{"decision": "chat_tool"}); code != http.StatusOK {
		t.Fatal("allow in this chat")
	}
	if v := rig.waitReply(t, c.ID); callsOf(v)[0].Status != tools.CallDone {
		t.Fatalf("first reply: %+v", v)
	}

	// The server changes echo's description: echo is held back, the rest
	// stays, Settings shows the diff, the feed says so.
	s := rig.ws.mcp.Server("fs")
	s.InvalidateTools()
	params := `{"tools":{"mcp":{"fs":true}}}`
	if got := offeredNames(t, rig.chatAPIRig, true, params); slices.Contains(got, "fs_echo") || !slices.Contains(got, "fs_image") {
		t.Fatalf("after the change: %v", got)
	}
	_, list, _ := getMCP(t, rig.ws)
	if len(list) != 1 || len(list[0].Pins) != 1 {
		t.Fatalf("pins: %+v", list)
	}
	pin := list[0].Pins[0]
	var oldDef, newDef map[string]any
	json.Unmarshal(pin.Old, &oldDef)
	json.Unmarshal(pin.New, &newDef)
	if pin.Tool != "echo" || pin.State != "changed" || oldDef["description"] != "Echo the text back. (v1)" || newDef["description"] != "Echo the text back. (v2)" || pin.Hash == "" {
		t.Fatalf("changed pin: %+v", pin)
	}
	for _, tt := range rig.ws.Chats.ToolToggles(auth.OpenAdmin) {
		if tt.Server == "fs" && !tt.Tools[0].Held {
			t.Errorf("the menu should show echo held: %+v", tt.Tools[0])
		}
	}
	found := false
	for _, e := range rig.ws.Mgr.Events.Recent(10) {
		found = found || (e.Kind == supervisor.EvToolChanged && strings.Contains(e.Msg, "fs: echo changed"))
	}
	if !found {
		t.Error("no tool_changed event")
	}
	// Even a call the model makes anyway (from an earlier list) is refused.
	if res := rig.ws.mcp.Run(context.Background(), s, "echo", json.RawMessage(`{"text":"x"}`)); !strings.Contains(res.Err, "changed its definition") {
		t.Errorf("held tool ran: %+v", res)
	}

	// Accepting needs the hash of the definition shown, and an admin.
	accept := func(hash string) int {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/api/mcp/fs/tools/echo/accept", strings.NewReader(`{"hash":"`+hash+`"}`))
		rig.ws.ServeHTTP(rr, req)
		return rr.Code
	}
	if code := accept("nope"); code != http.StatusConflict {
		t.Errorf("wrong hash: %d", code)
	}
	if code := accept(pin.Hash); code != http.StatusOK {
		t.Fatalf("accept: %d", code)
	}
	if code := accept(pin.Hash); code != http.StatusConflict {
		t.Errorf("nothing left to accept: %d", code)
	}
	if got := offeredNames(t, rig.chatAPIRig, true, params); !slices.Contains(got, "fs_echo") {
		t.Fatalf("accepted echo isn't offered: %v", got)
	}
	// The grant made before the change no longer covers echo.
	rig.send(t, c.ID, "again")
	ask = awaitAsk(t, rig, c.ID, "fs_echo")
	if code, _ := rig.decide(t, c.ID, ask.ID, map[string]any{"decision": "once"}); code != http.StatusOK {
		t.Fatal("allow once")
	}
	rig.waitReply(t, c.ID)
}

func TestMCPAcceptIsForAdmins(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	rig := newUsersRig(t)
	addMCP(t, rig, map[string]config.MCPServerConf{"fs": {URL: h.Url(), Users: true}})
	_, bob, _ := withAdminAndUser(t, rig)
	if code, _ := bob.do("POST", "/api/mcp/fs/tools/echo/accept", map[string]string{"hash": "x"}); code != http.StatusForbidden {
		t.Errorf("a user accepting: %d", code)
	}
}

func TestMCPToolImages(t *testing.T) {
	script := func(vision bool) fakes.FakeToolScript {
		return fakes.FakeToolScript{Vision: vision, Rounds: []fakes.FakeToolRound{
			{Calls: []fakes.FakeToolCall{{Name: "fs_image", Arguments: `{}`}}},
			{Content: "seen"},
		}}
	}
	run := func(t *testing.T, rig *toolsRig) (store.Chat, store.ToolCall) {
		t.Helper()
		c := rig.newChat(t, `{"tools":{"mcp":{"fs":true}}}`)
		rig.send(t, c.ID, "show me")
		v := rig.waitReply(t, c.ID)
		calls := callsOf(v)
		if v.Status != store.VariantDone || len(calls) != 1 || calls[0].Status != tools.CallDone || len(calls[0].Images) != 1 || len(v.Images) != 0 {
			t.Fatalf("reply: %+v", v)
		}
		return c, calls[0]
	}
	toolMsg := func(body map[string]any) map[string]any {
		for _, m := range msgsOf(body) {
			if m["role"] == "tool" {
				return m
			}
		}
		return nil
	}
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	conf := map[string]config.MCPServerConf{"fs": {URL: h.Url(), Approve: config.McpApproveAuto}}

	t.Run("vision", func(t *testing.T) {
		rig := newMCPToolsRig(t, script(true), conf)
		c, call := run(t, rig)
		if call.ImagesTo != store.ImagesToModel || call.Summary != "1 picture" || call.Images[0].Mime != "image/png" {
			t.Fatalf("call: %+v", call)
		}
		resp, b := rig.do(t, "GET", "/api/attachments/"+call.Images[0].ID, nil)
		if resp.StatusCode != http.StatusOK || string(b) != string(mcpfake.FakePNG()) {
			t.Fatalf("attachment: %d", resp.StatusCode)
		}
		reqs := rig.chatRequests()
		tm := toolMsg(reqs[1])
		parts, _ := tm["content"].([]any)
		if len(parts) != 2 || parts[1].(map[string]any)["type"] != "image_url" ||
			!strings.Contains(parts[0].(map[string]any)["text"].(string), "[an image (image/png) was left out: not a PNG or JPEG]") {
			t.Fatalf("tool message: %v", tm)
		}
		// The next turn sends the same tool message back.
		rig.send(t, c.ID, "and now?")
		rig.waitReply(t, c.ID)
		reqs = rig.chatRequests()
		again := toolMsg(reqs[len(reqs)-1])
		a, _ := json.Marshal(again)
		b2, _ := json.Marshal(tm)
		if string(a) != string(b2) {
			t.Errorf("history differs:\n%s\n%s", a, b2)
		}
	})
	t.Run("no vision, no reader", func(t *testing.T) {
		rig := newMCPToolsRig(t, script(false), conf)
		_, call := run(t, rig)
		if call.ImagesTo != "" || !strings.HasSuffix(call.Result, "[image from the tool, not shown]\n</tool_result>") {
			t.Fatalf("call: %+v", call)
		}
		if tm := toolMsg(rig.chatRequests()[1]); tm["content"] != call.Result {
			t.Errorf("tool message: %v", tm)
		}
	})
	t.Run("the reader describes it", func(t *testing.T) {
		rig := newMCPToolsRig(t, script(false), conf)
		up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			readerReply(w, "A tiny black square.", "stop")
		}))
		t.Cleanup(up.Close)
		rc := config.ImageRecConf{Enabled: true, Port: portOf(t, up.URL)}
		if err := rig.ws.Mgr.AddInstance(rc.InstanceConf()); err != nil {
			t.Fatal(err)
		}
		setState(rig.ws.Mgr.Get(config.ReaderName), supervisor.StateRunning)
		rig.ws.reader = reader.NewImageReader(rc, rig.ws.Mgr)
		rig.ws.Chats.Reader = rig.ws.reader
		_, call := run(t, rig)
		if call.ImagesTo != "" || !strings.Contains(call.Result, "Image 1 from the tool, described by an image-reading model") || !strings.Contains(call.Result, "A tiny black square.") {
			t.Fatalf("call: %+v", call)
		}
	})
}

func TestMCPInstructionsOnlyWhenOptedIn(t *testing.T) {
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	rig := newMCPToolsRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{{Content: "ok"}}}, map[string]config.MCPServerConf{
		"a": {URL: h.Url(), Instructions: true}, "b": {URL: h.Url()}})
	c := rig.newChat(t, `{"tools":{"mcp":{"a":true,"b":true}}}`)
	rig.send(t, c.ID, "hi")
	rig.waitReply(t, c.ID)
	sys, _ := msgsOf(rig.chatRequests()[0])[0]["content"].(string)
	if !strings.Contains(sys, "Instructions from the MCP server a for its tools (a_…):\nFake legacy server.") || strings.Contains(sys, "MCP server b") {
		t.Errorf("system prompt:\n%s", sys)
	}
}

func TestMCPToolsForUsers(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "legacy")
	rig := newUsersRig(t)
	addMCP(t, rig, map[string]config.MCPServerConf{"open": {URL: h.Url(), Users: true}, "priv": fakeStdioConf("legacy")})
	admin, bob, _ := withAdminAndUser(t, rig)
	read := func(b *browser, path string) []tools.ToolToggle {
		t.Helper()
		code, out := b.do("GET", path, nil)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", path, code, out)
		}
		var r struct {
			Toggles   []tools.ToolToggle `json:"toggles"`
			ChatTools []tools.ToolToggle `json:"chat_tools"`
		}
		json.Unmarshal(out, &r)
		if r.Toggles != nil {
			return r.Toggles
		}
		return r.ChatTools
	}
	// Status never starts a server; /api/tools lists them.
	if ts := read(bob, "/api/status"); len(ts) != 1 || ts[0].Server != "open" || ts[0].Listed || ts[0].Where != "" {
		t.Fatalf("bob's status switches: %+v", ts)
	}
	ts := read(bob, "/api/tools")
	if len(ts) != 1 || !ts[0].Listed || len(ts[0].Tools) != 12 || ts[0].Where != "" {
		t.Fatalf("bob's tools: %+v", ts)
	}
	if st := rig.ws.mcp.Server("priv").Status(); st.State != mcp.McpStateStopped {
		t.Errorf("bob's menu started priv: %s", st.State)
	}
	if code, _ := bob.do("POST", "/api/tools", nil); code != http.StatusForbidden {
		t.Errorf("POST /api/tools by a user: %d", code)
	}
	ts = read(admin, "/api/tools")
	if len(ts) != 2 || ts[1].Server != "priv" || !ts[1].Listed || !strings.HasPrefix(ts[1].Where, os.Args[0]) {
		t.Fatalf("admin's tools: %+v", ts)
	}
	b, _ := json.Marshal(read(bob, "/api/status"))
	if strings.Contains(string(b), os.Args[0]) || strings.Contains(string(b), "priv") {
		t.Errorf("a user sees the stdio server: %s", b)
	}
}
