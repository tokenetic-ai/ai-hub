package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
)

// newWebFetchRig is the tools rig with web_tools.fetch on; public marks the
// httptest servers the model may open.
func newWebFetchRig(t *testing.T, s fakes.FakeToolScript, conf config.WebFetchConf, public ...*httptest.Server) *toolsRig {
	t.Helper()
	rig := newToolsRig(t, s)
	conf.Enabled = true
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.WebTools = config.WebToolsConf{Fetch: conf}
	rig.ws.Cfg.Mu.Unlock()
	rig.ws.webFetch = webtools.NewWebFetcher(conf, nil, rig.ws.Cfg)
	ok := map[netip.AddrPort]bool{}
	for _, srv := range public {
		ok[netip.MustParseAddrPort(srv.Listener.Addr().String())] = true
	}
	rig.ws.webFetch.Guard.TestPublic = func(ap netip.AddrPort) bool { return ok[ap] }
	rig.ws.attachWebTools(rig.ws.Chats)
	return rig
}

func fetchDisplay(t *testing.T, c store.ToolCall) webtools.WebFetchPage {
	t.Helper()
	var d struct {
		Page webtools.WebFetchPage `json:"page"`
	}
	if err := json.Unmarshal(c.Display, &d); err != nil {
		t.Fatalf("display %s: %v", c.Display, err)
	}
	return d.Page
}

func TestFetchURLInAReply(t *testing.T) {
	page := httptest.NewServer(htmlPage("GPU notes", articleBody))
	defer page.Close()
	rig := newWebFetchRig(t, fakes.FakeToolScript{NCtx: 32768, Rounds: []fakes.FakeToolRound{
		{Content: "Reading.", Calls: []fakes.FakeToolCall{
			{Name: "fetch_url", Arguments: `{"url": "` + page.URL + `/notes", "max_chars": "5000"}`},
			{Name: "fetch_url", Arguments: `{"url": "` + rigManagerURL + `/api/status"}`}}},
		{Content: "The page says: {{results}}"},
	}}, config.WebFetchConf{}, page)
	c := rig.newChat(t, `{"tools":{"fetch":true}}`)
	rig.send(t, c.ID, "what does the page say?")
	v := rig.waitReply(t, c.ID)
	if v.Status != store.VariantDone || len(v.Steps) != 1 || len(v.Steps[0].Calls) != 2 {
		t.Fatalf("reply %+v", v)
	}
	a, b := v.Steps[0].Calls[0], v.Steps[0].Calls[1]
	shown := strings.TrimPrefix(page.URL, "http://") + "/notes"
	if a.Status != tools.CallDone || a.Label != "Read: "+shown || a.Doing != "Reading "+shown || (a.Summary == "" || strings.Contains(a.Summary, "page")) {
		t.Errorf("first call %+v", a)
	}
	if !strings.HasPrefix(a.Result, "URL: "+page.URL+"/notes\nTitle: GPU notes\n") || !strings.Contains(a.Result, "32 GB of HBM2") {
		t.Errorf("result:\n%s", a.Result)
	}
	if d := fetchDisplay(t, a); d.URL != page.URL+"/notes" || d.Title != "GPU notes" || d.Status != 200 || d.Bytes == 0 || !strings.Contains(d.Preview, "HBM2") {
		t.Errorf("display %+v", d)
	}
	if b.Status != tools.CallError || b.Error != "address not allowed (private network)" || b.Result != "Error: address not allowed (private network)" {
		t.Errorf("the manager's own address: %+v", b)
	}
	if !strings.Contains(v.Content, "32 GB of HBM2") {
		t.Errorf("answer %q", v.Content)
	}
	reqs := rig.chatRequests()
	toolList, _ := reqs[0]["tools"].([]any)
	if len(toolList) != 1 {
		t.Fatalf("tools offered: %v", reqs[0]["tools"])
	}
	fn := toolList[0].(map[string]any)["function"].(map[string]any)
	props := fn["parameters"].(map[string]any)["properties"].(map[string]any)
	if fn["name"] != "fetch_url" || props["url"] == nil || props["focus"] == nil || props["max_chars"] == nil || props["offset"] == nil {
		t.Errorf("tool definition %v", fn)
	}
}

// rigManagerURL stands for the manager itself: 127.0.0.1 is never public.
const rigManagerURL = "http://127.0.0.1:8080"

func TestFetchURLSwitchDefaultAndUsers(t *testing.T) {
	users := false
	rig := newWebFetchRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{{Content: "plain"}}}, config.WebFetchConf{Users: &users, Approve: config.ApproveAsk})
	resp, b := rig.do(t, "GET", "/api/status", nil)
	ts := chatToolsOf(t, resp.StatusCode, b)
	if len(ts) != 2 || ts[1].Key != "fetch" || ts[1].Label != "Read pages" || ts[1].Icon != "link" || !ts[1].On {
		t.Fatalf("toggles %+v", ts)
	}
	c := rig.newChat(t, `{}`)
	rig.send(t, c.ID, "hi")
	rig.waitReply(t, c.ID)
	if reqs := rig.chatRequests(); reqs[len(reqs)-1]["tools"] == nil {
		t.Error("no tools offered while the switch starts on")
	}
	// The admin's chat.read_pages turns it off in chats that didn't flip it;
	// the Web search default has no say.
	no := false
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.Chat.ReadPages, rig.ws.Cfg.Chat.WebSearch = &no, true
	rig.ws.Cfg.Mu.Unlock()
	rig.send(t, c.ID, "again")
	rig.waitReply(t, c.ID)
	if reqs := rig.chatRequests(); reqs[len(reqs)-1]["tools"] != nil {
		t.Errorf("tools offered while the default is off: %v", reqs[len(reqs)-1]["tools"])
	}
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.Chat.ReadPages = nil
	rig.ws.Cfg.Mu.Unlock()
	off := rig.newChat(t, `{"tools":{"fetch":false}}`)
	rig.send(t, off.ID, "hi")
	rig.waitReply(t, off.ID)
	if reqs := rig.chatRequests(); reqs[len(reqs)-1]["tools"] != nil {
		t.Error("tools offered to a chat that turned the switch off")
	}
	src := webtools.WebFetchSource{F: rig.ws.webFetch}
	if got := src.Tools(tools.ToolCtx{Admin: true, Prefs: map[string]any{"fetch": true}}); len(got) != 1 || got[0].Approve != config.ApproveAsk || got[0].Timeout != 20*time.Second+webtools.FetchExtractTime {
		t.Errorf("admin's tools %+v", got)
	}
	if got := src.Tools(tools.ToolCtx{Prefs: map[string]any{"fetch": true}}); len(got) != 0 {
		t.Errorf("a user got %d tools with users: false", len(got))
	}
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	admin, bob, _ := withAdminAndUser(t, rig.chatAPIRig)
	if code, out := admin.do("GET", "/api/status", nil); len(chatToolsOf(t, code, out)) != 2 {
		t.Error("the admin lost the switch")
	}
	if code, out := bob.do("GET", "/api/status", nil); len(chatToolsOf(t, code, out)) != 1 {
		t.Error("a user got the switch with users: false")
	}
	code, out := admin.do("GET", "/api/webtools", nil)
	var st webtools.WebToolsStatus
	if code != http.StatusOK || json.Unmarshal(out, &st) != nil || st.Fetch == nil || st.Fetch.Approve != config.ApproveAsk || st.Fetch.Users || st.Fetch.MaxBytes != "5MB" || st.Fetch.Timeout != "20s" || st.Search != nil {
		t.Errorf("webtools: %d %s", code, out)
	}
	if code, _ := bob.do("GET", "/api/webtools", nil); code != http.StatusForbidden {
		t.Errorf("a user read /api/webtools: %d", code)
	}
}

// TestWebFetchChangesOnlyThroughItsSection: the general settings call can't
// change page reading; Settings' web tools section and an import can (with
// accounts, allowing more private addresses needs the admin's password).
func TestWebFetchChangesOnlyThroughItsSection(t *testing.T) {
	ws, cfg := newTestServer(t)
	cfg.Mu.Lock()
	cfg.WebTools = config.WebToolsConf{Fetch: config.WebFetchConf{Enabled: true, AllowHosts: []string{"wiki.lan"}}}
	cfg.Mu.Unlock()
	same := "server_bin: /bin/true\nallowed_hosts: [example.com]\nweb_tools:\n  fetch:\n    enabled: true\n    allow_hosts: [wiki.lan]\n"
	for name, y := range map[string]string{
		"turn off":    "server_bin: /bin/true\nallowed_hosts: [example.com]\nweb_tools:\n  fetch:\n    enabled: false\n    allow_hosts: [wiki.lan]\n",
		"allow more":  "server_bin: /bin/true\nallowed_hosts: [example.com]\nweb_tools:\n  fetch:\n    enabled: true\n    allow_hosts: [wiki.lan, 192.168.0.0/16]\n",
		"bigger":      same + "    max_bytes: 32MB\n",
		"no asking":   same + "    approve: auto\n",
		"users":       same + "    users: true\n",
		"slower":      same + "    timeout: 2m\n",
		"drop":        "server_bin: /bin/true\nallowed_hosts: [example.com]\n",
		"search too":  same + "  search:\n    enabled: true\n    url: http://127.0.0.1:8888\n",
		"rounds":      "server_bin: /bin/true\nallowed_hosts: [example.com]\nweb_tools:\n  max_rounds: 3\n  fetch:\n    enabled: true\n    allow_hosts: [wiki.lan]\n",
		"no allowing": "server_bin: /bin/true\nallowed_hosts: [example.com]\nweb_tools:\n  fetch:\n    enabled: true\n",
	} {
		if rr := postImport(t, ws, y); rr.Code != http.StatusOK {
			t.Errorf("an import sets the section (%s): %d %s", name, rr.Code, rr.Body)
		}
	}
	if rr := postImport(t, ws, same+"api_keys: [sk-x]\n"); rr.Code != http.StatusOK {
		t.Errorf("import with the same section: %d %s", rr.Code, rr.Body)
	}
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/settings", strings.NewReader(`{"ngl":5,"web_tools":{"fetch":{"enabled":true,"allow_hosts":["0.0.0.0/1"]}}}`)))
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	if strings.Join(cfg.WebTools.Fetch.AllowHosts, ",") != "wiki.lan" {
		t.Errorf("settings changed web_tools.fetch: %d %+v", rr.Code, cfg.WebTools)
	}
}
