package mcp

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/mcpfake"
)

var fakeToolOrder = []string{"echo", "image", "structured", "fail", "slow", "mixed", "dotted.name", "scalar", "ask", "env", "big", "crash"}

func TestMCPListToolsKeepsOrderAndCleansSchemas(t *testing.T) {
	shortMCPTimings(t)
	for _, mode := range []string{"legacy", "modern", "legacy,paged", "modern,paged"} {
		s := newTestMCPServer(t, "fs", fakeStdioConf(mode))
		toolList := mustTools(t, s)
		if got := toolNames(toolList); !slices.Equal(got, fakeToolOrder) {
			t.Fatalf("%s: tools %v", mode, got)
		}
		byName := map[string]McpTool{}
		for _, tl := range toolList {
			byName[tl.Name] = tl
			if tl.Server != "fs" || len(tl.Digest) != 64 {
				t.Errorf("%s: %+v", mode, tl)
			}
		}
		echo := byName["echo"]
		if echo.ModelName != "fs_echo" || strings.Contains(string(echo.InputSchema), "$schema") || !strings.Contains(string(echo.InputSchema), `"required":["text"]`) {
			t.Errorf("%s: echo %s %s", mode, echo.ModelName, echo.InputSchema)
		}
		if !echo.Annotations.ReadOnly() || echo.Annotations.Destructive() || !byName["fail"].Annotations.Destructive() {
			t.Errorf("%s: annotations %+v", mode, echo.Annotations)
		}
		if d := byName["dotted.name"]; d.ModelName != "fs_dotted_name" {
			t.Errorf("%s: dotted model name %q", mode, d.ModelName)
		}
		if sc := byName["scalar"]; !sc.wrapped || string(sc.InputSchema) != `{"properties":{"input":{"type":"string"}},"required":["input"],"type":"object"}` {
			t.Errorf("%s: scalar %s", mode, sc.InputSchema)
		}
	}
}

func TestMCPToolListCacheTTLAndChanges(t *testing.T) {
	shortMCPTimings(t)
	lists := func(s *McpServer) int { return strings.Count(strings.Join(s.Logs.Lines(), "\n"), "got tools/list") }

	// Modern: kept for the server's ttlMs.
	m := newTestMCPServer(t, "m", fakeStdioConf("modern,rug,ttl=300"))
	first := mustTools(t, m)
	mustTools(t, m)
	if lists(m) != 1 {
		t.Errorf("listed %d times within the TTL", lists(m))
	}
	time.Sleep(350 * time.Millisecond)
	second := mustTools(t, m)
	if lists(m) != 2 {
		t.Errorf("listed %d times after the TTL", lists(m))
	}
	if first[0].Digest == second[0].Digest || first[0].Description == second[0].Description || first[1].Digest != second[1].Digest {
		t.Errorf("rug pull: echo %q -> %q; image digest changed: %v", first[0].Description, second[0].Description, first[1].Digest != second[1].Digest)
	}

	// Legacy: 5 minutes, unless the server says the list changed.
	l := newTestMCPServer(t, "l", fakeStdioConf("legacy,notify"))
	mustTools(t, l)
	mustTools(t, l)
	if lists(l) != 1 {
		t.Errorf("legacy listed %d times", lists(l))
	}
	callFake(t, l, "echo", `{"text":"x"}`) // the fake sends list_changed before answering
	mustTools(t, l)
	if lists(l) != 2 {
		t.Errorf("list_changed didn't make it list again (%d lists)", lists(l))
	}
}

func TestMCPToolAllowlist(t *testing.T) {
	shortMCPTimings(t)
	conf := fakeStdioConf("legacy")
	conf.Tools = []string{"fail", "echo"}
	s := newTestMCPServer(t, "fs", conf)
	if got := toolNames(mustTools(t, s)); !slices.Equal(got, []string{"echo", "fail"}) {
		t.Errorf("allowed tools %v (in the server's order)", got)
	}
	if r := callFake(t, s, "image", `{}`); !strings.Contains(r.Err, "isn't one of the tools allowed on fs") {
		t.Errorf("a tool outside the allowlist: %+v", r)
	}
}

func TestMCPToolNamesAndCollisions(t *testing.T) {
	s := NewMCPServer("web", config.MCPServerConf{Command: "/bin/x"}, nil)
	sess := &mcpSession{era: McpEraLegacy}
	long := strings.Repeat("a", 80)
	raws := []mcpRawTool{
		{Name: "search"}, // web_search is the built-in
		{Name: "a.b"}, {Name: "a_b"}, {Name: "a-b"},
		{Name: "naïve tool"},
		{Name: long}, {Name: long + "b"},
		{Name: ""},
		{Name: "bad", InputSchema: json.RawMessage(`{"type":`)},
	}
	toolList, dropped := s.convertTools(raws, sess)
	var names []string
	for _, tl := range toolList {
		names = append(names, tl.ModelName)
		if len(tl.ModelName) > 64 {
			t.Errorf("model name over 64: %s", tl.ModelName)
		}
	}
	want := []string{"web_a_b", "web_a-b", "web_na_ve_tool", "web_" + strings.Repeat("a", 60)}
	if !slices.Equal(names, want) {
		t.Errorf("model names %v, want %v", names, want)
	}
	if len(dropped) != 5 {
		t.Errorf("dropped %v", dropped)
	}
	for _, sub := range []string{"search: web_search is a built-in", "a_b: web_a_b is already", "without a name", "bad: its inputSchema"} {
		if !slices.ContainsFunc(dropped, func(d string) bool { return strings.Contains(d, sub) }) {
			t.Errorf("no drop note %q in %v", sub, dropped)
		}
	}
}

func TestMCPSchemaCleanup(t *testing.T) {
	for in, want := range map[string]string{
		``:     `{"type":"object"}`,
		`null`: `{"type":"object"}`,
		`true`: `{"type":"object"}`,
		`{"properties":{"a":{"type":"string","x-mcp-header":"A"}}}`:                                           `{"properties":{"a":{"type":"string"}},"type":"object"}`,
		`{"$schema":"x","type":["object","null"]}`:                                                            `{"type":"object"}`,
		`{"type":"array","items":{"type":"string"}}`:                                                          `{"properties":{"input":{"items":{"type":"string"},"type":"array"}},"required":["input"],"type":"object"}`,
		`{"type":"object","properties":{"x-mcp-header":{"type":"string"}},"default":{"x-mcp-header":"keep"}}`: `{"default":{"x-mcp-header":"keep"},"properties":{"x-mcp-header":{"type":"string"}},"type":"object"}`,
	} {
		got, _, _, err := cleanMCPSchema(json.RawMessage(in), false)
		if err != nil || string(got) != want {
			t.Errorf("%s: %s %v, want %s", in, got, err, want)
		}
	}
	for in, errHas := range map[string]string{
		`{"type":"object","properties":{"l":{"type":"array","items":{"type":"string","x-mcp-header":"I"}}}}`:                 "properties",
		`{"type":"object","properties":{"n":{"type":"number","x-mcp-header":"N"}}}`:                                          "only string",
		`{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"A"},"b":{"type":"string","x-mcp-header":"a"}}}`: "twice",
		`{"type":"object","properties":{"a":{"type":"string","x-mcp-header":"bad name"}}}`:                                   "valid header name",
		`{"type":"object","properties":{"a":{"type":"string","x-mcp-header":""}}}`:                                           "valid header name",
		`{"type":"object","x-mcp-header":"Root"}`:                                                                            "properties",
		`{"type":"object","properties":{"a":{"anyOf":[{"type":"string","x-mcp-header":"A"}]}}}`:                              "properties",
		`{"type":"string","x-mcp-header":"S"}`:                                                                               "properties",
	} {
		if _, _, _, err := cleanMCPSchema(json.RawMessage(in), true); err == nil || !strings.Contains(err.Error(), errHas) {
			t.Errorf("%s: err %v, want %q", in, err, errHas)
		}
	}
	_, _, params, err := cleanMCPSchema(json.RawMessage(`{"type":"object","properties":{"r":{"type":"string","x-mcp-header":"Region"},"o":{"type":"object","properties":{"n":{"type":"integer","x-mcp-header":"Count"}}}}}`), true)
	if err != nil || len(params) != 2 || params[0].name != "Count" || !slices.Equal(params[0].path, []string{"o", "n"}) || params[1].name != "Region" {
		t.Errorf("params %+v %v", params, err)
	}
	argv, _ := mcpArgs(json.RawMessage(`{"o":{"n":42},"r":"x","f":4.5}`))
	if v, ok := paramValue(argv, []string{"o", "n"}); !ok || v != "42" {
		t.Errorf("integer param %q %v", v, ok)
	}
	if _, ok := paramValue(argv, []string{"missing"}); ok {
		t.Error("a missing value made a header")
	}
}

func TestMCPCallToolConvertsEveryContentType(t *testing.T) {
	shortMCPTimings(t)
	h := mcpfake.NewFakeMCPHTTP(t, "modern")
	for name, conf := range map[string]config.MCPServerConf{
		"stdio legacy": fakeStdioConf("legacy"),
		"stdio modern": fakeStdioConf("modern"),
		"http modern":  {URL: h.Url()},
	} {
		s := newTestMCPServer(t, "fs", conf)
		check := func(tool, args string, want mcpResult) {
			t.Helper()
			r := callFake(t, s, tool, args)
			if r.Text != want.Text || r.Err != want.Err || len(r.Images) != len(want.Images) {
				t.Errorf("%s %s: got %+v, want %+v", name, tool, r, want)
			}
		}
		check("echo", `{"text":"hi"}`, mcpResult{Text: "echo: hi"})
		check("structured", ``, mcpResult{Text: `{"temp":21.5,"unit":"C"}`})
		check("fail", `{}`, mcpResult{Err: "it broke"})
		check("mixed", `null`, mcpResult{Text: "link: a.txt <file:///srv/a.txt>\ninside b\n[binary resource application/zip, 5 bytes]\n[hologram content was left out]"})
		check("scalar", `{"input":"hi"}`, mcpResult{Text: `scalar got "hi"`})
		check("ask", `{}`, mcpResult{Err: errMCPInputRequired.Error()})
		check("echo", `[1,2]`, mcpResult{Err: "the arguments must be a JSON object"})
		check("nope", `{}`, mcpResult{Err: "fs has no tool nope (any more)"})
		r := callFake(t, s, "image", `{}`)
		if len(r.Images) != 1 || r.Images[0].Mime != "image/png" || !strings.HasPrefix(string(r.Images[0].Data), "\x89PNG") ||
			r.Text != "[an image (image/png) was left out: not a PNG or JPEG]\n[audio (audio/wav, 12 bytes) was left out: tool audio isn't passed on]" {
			t.Errorf("%s image: %+v", name, r)
		}
	}
}

func TestMCPManagerToolsAcrossServers(t *testing.T) {
	m := &McpManager{}
	for _, id := range []string{"a", "a_b"} {
		s := NewMCPServer(id, config.MCPServerConf{Command: "/bin/x"}, nil)
		s.sess = &mcpSession{}
		s.toolsFor, s.toolsAt, s.toolsTTL = s.sess, time.Now(), time.Hour
		m.Servers = append(m.Servers, s)
	}
	m.Servers[0].tools = []McpTool{{Server: "a", Name: "b_c", ModelName: "a_b_c"}, {Server: "a", Name: "x", ModelName: "a_x"}}
	m.Servers[1].tools = []McpTool{{Server: "a_b", Name: "c", ModelName: "a_b_c"}, {Server: "a_b", Name: "y", ModelName: "a_b_y"}}
	toolList, errs := m.Tools(context.Background())
	var got []string
	for _, tl := range toolList {
		got = append(got, tl.Server+"/"+tl.Name)
	}
	if !slices.Equal(got, []string{"a/b_c", "a/x", "a_b/y"}) || len(errs) != 0 {
		t.Errorf("tools %v errs %v", got, errs)
	}
	if !logHas(m.Servers[1], "already a's") {
		t.Errorf("the collision wasn't logged: %v", m.Servers[1].Logs.Lines())
	}
	if only, _ := m.Tools(context.Background(), "a_b"); len(only) != 2 {
		t.Errorf("one server's tools: %+v", only)
	}
	if r := m.CallTool(context.Background(), "nope", nil); r.Err != "there is no MCP tool nope" {
		t.Errorf("unknown tool: %+v", r)
	}
	var nilMgr *McpManager
	if toolList, _ := nilMgr.Tools(context.Background()); toolList != nil || nilMgr.Server("a") != nil {
		t.Error("a nil manager has tools")
	}
}

func TestMCPManagerCallsByModelName(t *testing.T) {
	shortMCPTimings(t)
	m := NewMCPManager(config.MCPConf{Servers: map[string]config.MCPServerConf{"fs": fakeStdioConf("legacy")}})
	defer m.Close()
	if r := m.CallTool(context.Background(), "fs_dotted_name", nil); r.Text != "dotted ok" {
		t.Errorf("by model name: %+v", r)
	}
}
