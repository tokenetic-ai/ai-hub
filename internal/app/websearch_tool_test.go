package app

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
)

// fakeSearXNG is a SearXNG server for the tests: /search?format=json
// answers five numbered results for any query, and every request's query
// is kept. Any other format is refused, as SearXNG does.
type fakeSearXNG struct {
	srv     *httptest.Server
	mu      sync.Mutex
	queries []url.Values
}

func newFakeSearXNG() *fakeSearXNG {
	f := &fakeSearXNG{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/search" || q.Get("format") != "json" {
			http.Error(w, "403 Forbidden", http.StatusForbidden)
			return
		}
		f.mu.Lock()
		f.queries = append(f.queries, q)
		f.mu.Unlock()
		results := []map[string]any{}
		for i := 1; i <= 5; i++ {
			results = append(results, map[string]any{"title": fmt.Sprintf("%s, result %d", q.Get("q"), i),
				"url": fmt.Sprintf("https://example.org/%d?q=%s", i, url.QueryEscape(q.Get("q"))), "content": strings.Repeat("A long snippet. ", 40),
				"engine": "duckduckgo", "engines": []string{"duckduckgo", "brave"}, "publishedDate": nil})
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"query": q.Get("q"), "number_of_results": 0, "results": results,
			"answers": []any{}, "infoboxes": []any{}, "suggestions": []any{}, "unresponsive_engines": []any{}})
	}))
	return f
}

func newTestSearXNG(t *testing.T) *fakeSearXNG {
	t.Helper()
	f := newFakeSearXNG()
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSearXNG) seen() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.queries...)
}

// on is web search turned on, asking this fake.
func (f *fakeSearXNG) on() config.WebToolsConf {
	return config.WebToolsConf{Search: config.WebSearchConf{Enabled: true, URL: f.srv.URL}}
}

// fakeSearXNGEnv makes the tools rig start a fake SearXNG and print its
// address, so the UI can be checked without the internet: put that address
// in Settings, Web tools.
const fakeSearXNGEnv = "AI_HUB_FAKE_SEARXNG"

func startRigSearXNG() {
	if os.Getenv(fakeSearXNGEnv) == "" {
		return
	}
	f := newFakeSearXNG()
	fmt.Fprintln(os.Stderr, "fake SearXNG at", f.srv.URL)
}

// newWebSearchRig is the tools rig with web_tools set to conf.
func newWebSearchRig(t *testing.T, s fakes.FakeToolScript, conf config.WebToolsConf) *toolsRig {
	t.Helper()
	rig := newToolsRig(t, s)
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.WebTools = conf
	rig.ws.Cfg.Mu.Unlock()
	rig.ws.webTools = webtools.NewWebTools(conf, rig.ws.Cfg)
	rig.ws.attachWebTools(rig.ws.Chats)
	return rig
}

func displayHits(t *testing.T, c store.ToolCall) []webtools.WebSearchHit {
	t.Helper()
	var d struct {
		Results []webtools.WebSearchHit `json:"results"`
	}
	if err := json.Unmarshal(c.Display, &d); err != nil {
		t.Fatalf("display %s: %v", c.Display, err)
	}
	return d.Results
}

func TestWebSearchInAReply(t *testing.T) {
	fx := newTestSearXNG(t)
	rig := newWebSearchRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{
		{Content: "Searching.", Calls: []fakes.FakeToolCall{
			{Name: "web_search", Arguments: `{"query": "lithium recycling", "count": 3}`},
			{Name: "web_search", Arguments: `{"query":"lithium battery recycling","count":"2","time_range":"year","language":"en_us"}`}}},
		{Content: "Recycling works [1], [4]. {{results}}"},
	}}, fx.on())
	c := rig.newChat(t, `{"tools":{"web":true}}`)
	rig.send(t, c.ID, "how is lithium recycled?")
	v := rig.waitReply(t, c.ID)
	if v.Status != store.VariantDone || len(v.Steps) != 1 || len(v.Steps[0].Calls) != 2 {
		t.Fatalf("reply %+v", v)
	}
	a, b := v.Steps[0].Calls[0], v.Steps[0].Calls[1]
	if a.Status != tools.CallDone || a.Label != "Searched the web: lithium recycling" || a.Doing != "Searching the web for lithium recycling" || a.Summary != "3 results" {
		t.Errorf("first call %+v", a)
	}
	if !strings.HasPrefix(a.Result, "[1] ") || !strings.Contains(a.Result, "\n\n[3] ") || strings.Contains(a.Result, "[4]") {
		t.Errorf("first result text:\n%s", a.Result)
	}
	// The second call goes on from [4], so [n] is unique in the reply.
	if !strings.HasPrefix(b.Result, "[4] ") || !strings.Contains(b.Result, "\n\n[5] ") || b.Summary != "2 results" {
		t.Errorf("second result text:\n%s", b.Result)
	}
	ha, hb := displayHits(t, a), displayHits(t, b)
	if len(ha) != 3 || ha[0].N != 1 || ha[2].N != 3 || len(hb) != 2 || hb[0].N != 4 || hb[1].N != 5 {
		t.Fatalf("display numbers: %+v %+v", ha, hb)
	}
	for _, h := range append(ha, hb...) {
		if !strings.HasPrefix(h.URL, "http") || h.Title == "" || !strings.Contains(a.Result+b.Result, fmt.Sprintf("[%d] %s — %s", h.N, h.Title, h.URL)) {
			t.Errorf("hit %+v isn't in the text as [n] title — url", h)
		}
		if len([]rune(h.Snippet)) > webtools.WebSearchSnippetChars {
			t.Errorf("snippet of %d characters", len([]rune(h.Snippet)))
		}
	}
	// What SearXNG was asked: JSON, general results, moderate safe search;
	// the second search with its time range and language.
	qs := fx.seen()
	if len(qs) != 2 {
		t.Fatalf("SearXNG asked %d times: %v", len(qs), qs)
	}
	for _, q := range qs {
		if q.Get("format") != "json" || q.Get("safesearch") != "1" || q.Get("categories") != "general" {
			t.Errorf("request %v", q)
		}
	}
	if qs[0].Get("q") != "lithium recycling" || qs[0].Has("time_range") || qs[0].Has("language") ||
		qs[1].Get("q") != "lithium battery recycling" || qs[1].Get("time_range") != "year" || qs[1].Get("language") != "en-US" {
		t.Errorf("queries %v", qs)
	}
	if !strings.Contains(v.Content, "Recycling works [1], [4].") {
		t.Errorf("answer %q", v.Content)
	}

	reqs := rig.chatRequests()
	toolList, _ := reqs[0]["tools"].([]any)
	if len(toolList) != 1 {
		t.Fatalf("tools offered: %v", reqs[0]["tools"])
	}
	fn := toolList[0].(map[string]any)["function"].(map[string]any)
	props := fn["parameters"].(map[string]any)["properties"].(map[string]any)
	if fn["name"] != "web_search" || props["query"] == nil || props["count"] == nil || props["time_range"] == nil || props["language"] == nil {
		t.Errorf("tool definition %v", fn)
	}
	if sys := msgsOf(reqs[0])[0]["content"].(string); !strings.Contains(sys, webtools.WebSearchCitePrompt) {
		t.Errorf("system prompt without the cite line: %q", sys)
	}
}

// TestWebToolsChangeOnlyThroughTheirSection: the general settings call can't
// change web search; Settings' web tools section and an import can.
func TestWebToolsChangeOnlyThroughTheirSection(t *testing.T) {
	ws, cfg := newTestServer(t)
	cfg.Mu.Lock()
	cfg.WebTools = config.WebToolsConf{Search: config.WebSearchConf{Enabled: true, URL: "http://127.0.0.1:8888"}}
	cfg.Mu.Unlock()
	const head = "server_bin: /bin/true\nallowed_hosts: [example.com]\n"
	for name, y := range map[string]string{
		"turn off":   head + "web_tools:\n  search:\n    enabled: false\n    url: http://127.0.0.1:8888\n",
		"other port": head + "web_tools:\n  search:\n    enabled: true\n    url: http://127.0.0.1:8890\n",
		"strict":     head + "web_tools:\n  search:\n    enabled: true\n    url: http://127.0.0.1:8888\n    safe_search: strict\n",
		"users":      head + "web_tools:\n  search:\n    enabled: true\n    url: http://127.0.0.1:8888\n    users: true\n",
		"max rounds": head + "web_tools:\n  max_rounds: 3\n  search:\n    enabled: true\n    url: http://127.0.0.1:8888\n",
		"drop":       head,
	} {
		if rr := postImport(t, ws, y); rr.Code != http.StatusOK {
			t.Errorf("an import sets the section (%s): %d %s", name, rr.Code, rr.Body)
		}
	}
	if rr := postImport(t, ws, head+"web_tools:\n  search:\n    enabled: true\n    url: http://127.0.0.1:8888\napi_keys: [sk-x]\n"); rr.Code != http.StatusOK {
		t.Errorf("import with the same section: %d %s", rr.Code, rr.Body)
	}
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"ngl":5,"web_tools":{"search":{"enabled":false,"url":"http://evil.example"}}}`)))
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	if !cfg.WebTools.Search.Enabled || cfg.WebTools.Search.URL != "http://127.0.0.1:8888" {
		t.Errorf("settings changed web_tools: %d %+v", rr.Code, cfg.WebTools)
	}
}

func TestWebToolsStatusEndpoint(t *testing.T) {
	fx := newTestSearXNG(t)
	rig := newWebSearchRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{{Content: "x"}}}, config.WebToolsConf{MaxRounds: 7, Search: config.WebSearchConf{Enabled: true, URL: fx.srv.URL, Approve: config.ApproveAsk}})
	resp, b := rig.do(t, "GET", "/api/webtools", nil)
	var st webtools.WebToolsStatus
	if resp.StatusCode != http.StatusOK || json.Unmarshal(b, &st) != nil || st.Search == nil {
		t.Fatalf("%d %s", resp.StatusCode, b)
	}
	if st.MaxRounds != 7 || st.Search.Approve != config.ApproveAsk || !st.Search.Users || st.Search.URL != fx.srv.URL ||
		st.Search.SafeSearch != "moderate" || st.Search.Requests != 0 {
		t.Errorf("status %s", b)
	}
	if rig.ws.Chats.ToolRounds() != 7 {
		t.Errorf("rounds %d, want max_rounds 7", rig.ws.Chats.ToolRounds())
	}

	// Only admins see it.
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	admin, bob, _ := withAdminAndUser(t, rig.chatAPIRig)
	if code, out := admin.do("GET", "/api/webtools", nil); code != http.StatusOK {
		t.Errorf("admin: %d %s", code, out)
	}
	if code, _ := bob.do("GET", "/api/webtools", nil); code != http.StatusForbidden {
		t.Errorf("user: %d, want 403", code)
	}

	ws, _ := newTestServer(t)
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/webtools", nil))
	if rr.Code != http.StatusOK || strings.TrimSpace(rr.Body.String()) != `{"max_rounds":10,"search":null}` {
		t.Errorf("web tools off: %d %s", rr.Code, rr.Body)
	}
}

func chatToolsOf(t *testing.T, code int, b []byte) []tools.ToolToggle {
	t.Helper()
	var st struct {
		ChatTools []tools.ToolToggle `json:"chat_tools"`
	}
	if code != http.StatusOK || json.Unmarshal(b, &st) != nil {
		t.Fatalf("status: %d %s", code, b)
	}
	return st.ChatTools
}

func TestWebSearchSwitchAndDefault(t *testing.T) {
	users := false
	rig := newWebSearchRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{{Content: "plain"}}}, config.WebToolsConf{Search: config.WebSearchConf{Enabled: true, Users: &users}})
	resp, b := rig.do(t, "GET", "/api/status", nil)
	ts := chatToolsOf(t, resp.StatusCode, b)
	if len(ts) != 2 || ts[1].Key != "web" || ts[1].Label != "Web" || ts[1].Icon != "search" || ts[1].On {
		t.Fatalf("toggles %+v", ts)
	}
	// A chat that didn't flip the switch follows chat.web_search.
	c := rig.newChat(t, `{}`)
	rig.send(t, c.ID, "hi")
	rig.waitReply(t, c.ID)
	if reqs := rig.chatRequests(); reqs[len(reqs)-1]["tools"] != nil {
		t.Errorf("tools offered while the default is off: %v", reqs[len(reqs)-1]["tools"])
	}
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.Chat.WebSearch = true
	rig.ws.Cfg.Mu.Unlock()
	rig.send(t, c.ID, "again")
	rig.waitReply(t, c.ID)
	if reqs := rig.chatRequests(); reqs[len(reqs)-1]["tools"] == nil {
		t.Error("no tools offered while the default is on")
	}
	off := rig.newChat(t, `{"tools":{"web":false}}`)
	rig.send(t, off.ID, "hi")
	rig.waitReply(t, off.ID)
	if reqs := rig.chatRequests(); reqs[len(reqs)-1]["tools"] != nil {
		t.Error("tools offered to a chat that turned the switch off")
	}
	if _, b := rig.do(t, "GET", "/api/status", nil); !chatToolsOf(t, 200, b)[1].On {
		t.Error("the switch doesn't start on with the default on")
	}

	// users: false keeps it from the user role.
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	admin, bob, _ := withAdminAndUser(t, rig.chatAPIRig)
	code, out := admin.do("GET", "/api/status", nil)
	if ts := chatToolsOf(t, code, out); len(ts) != 2 {
		t.Errorf("admin's toggles %+v", ts)
	}
	code, out = bob.do("GET", "/api/status", nil)
	if ts := chatToolsOf(t, code, out); len(ts) != 1 || ts[0].Key != "test" {
		t.Errorf("user's toggles %+v", ts)
	}
	src := webtools.WebToolSource{WT: rig.ws.webTools}
	if got := src.Tools(tools.ToolCtx{Prefs: map[string]any{"web": true}}); len(got) != 0 {
		t.Errorf("a user got %d tools", len(got))
	}
	if got := src.Tools(tools.ToolCtx{Admin: true, Prefs: map[string]any{"web": true}}); len(got) != 1 || got[0].Approve != config.ApproveAuto || got[0].Timeout != webtools.WebSearchTimeout {
		t.Errorf("admin's tools %+v", got)
	}
	ask := webtools.NewWebTools(config.WebToolsConf{Search: config.WebSearchConf{Enabled: true, Approve: config.ApproveAsk}}, nil)
	if got := (webtools.WebToolSource{WT: ask}).Tools(tools.ToolCtx{Prefs: map[string]any{"web": true}}); len(got) != 1 || got[0].Approve != config.ApproveAsk {
		t.Errorf("approve: ask gave %+v", got)
	}
	if webtools.NewWebTools(config.WebToolsConf{}, nil) != nil {
		t.Error("web tools without search.enabled")
	}
}
