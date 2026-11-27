package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

func fillSentences(n int, w string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "The %s number %d is here. ", w, i)
	}
	return strings.TrimSpace(b.String())
}

// storedText is a source's stored text.
func storedText(t *testing.T, ws *WebServer, id string) string {
	t.Helper()
	d, err := ws.Chats.Store.GetDoc(id)
	if err != nil {
		t.Fatal(err)
	}
	text, err := ws.docs.Text(d)
	if err != nil {
		t.Fatal(err)
	}
	return text
}

// docsChunks counts a source's chunks in the index.
func docsChunks(t *testing.T, ds *docs.DocService, docID string) int {
	t.Helper()
	var n int
	if err := ds.Rag.Db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE doc_id = ?`, docID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	var f int
	ds.Rag.Db.QueryRow(`SELECT COUNT(*) FROM chunks_fts WHERE chunks_fts MATCH ?`, `scope : `+rag.FtsString(rag.ScopeDoc(docID))).Scan(&f)
	if f != n {
		t.Errorf("%s: %d chunks, %d keyword rows", docID, n, f)
	}
	return n
}

func (rig *chatAPIRig) waitIndexed(t *testing.T, project string, ids ...string) {
	t.Helper()
	fakes.WaitFor(t, 10*time.Second, "the sources indexed", func() bool {
		for _, id := range ids {
			if d := rig.docNow(t, project, id); d.Index != rag.IdxReady {
				return false
			}
		}
		return true
	})
}

func TestIndexFollowsSourceChanges(t *testing.T) {
	rig, _ := newProjectRig(t, config.DocsConf{}, nil, 8192)
	ds := rig.ws.docs
	p := rig.mkProject(t, "Changes")
	a := rig.addDoc(t, p.ID, docForm{name: "alpha.md", data: []byte("# Alpha\n\n" + fillSentences(120, "estuary"))})
	b := rig.addDoc(t, p.ID, docForm{name: "beta.md", data: []byte("# Beta\n\n" + fillSentences(10, "delta"))})
	rig.waitIndexed(t, p.ID, a.ID, b.ID)
	if n := docsChunks(t, ds, a.ID); n < 2 {
		t.Errorf("alpha: %d chunks", n)
	}
	// Renaming re-indexes: the name is in every chunk's head.
	if resp, out := rig.do(t, "PATCH", "/api/projects/"+p.ID+"/docs/"+a.ID, map[string]any{"name": "mangroves.md"}); resp.StatusCode != http.StatusOK {
		t.Fatalf("rename: %d %s", resp.StatusCode, out)
	}
	fakes.WaitFor(t, 10*time.Second, "the renamed source indexed", func() bool {
		hits, _ := ds.Rag.Keyword([]string{"mangroves"}, rag.RagScope{ProjectID: p.ID, Docs: []string{a.ID, b.ID}}, 5, true)
		return len(hits) > 0 && hits[0].DocID == a.ID
	})
	// Removing a source drops its rows.
	if resp, _ := rig.do(t, "DELETE", "/api/projects/"+p.ID+"/docs/"+a.ID, nil); resp.StatusCode != http.StatusOK {
		t.Fatal("delete")
	}
	if n := docsChunks(t, ds, a.ID); n != 0 {
		t.Errorf("deleted source: %d chunks", n)
	}
	// Rebuild: everything queued and indexed again.
	resp, out := rig.do(t, "POST", "/api/docs/index/rebuild", nil)
	var rb struct {
		Queued int `json:"queued"`
	}
	if json.Unmarshal(out, &rb); resp.StatusCode != http.StatusOK || rb.Queued != 1 {
		t.Fatalf("rebuild: %d %s", resp.StatusCode, out)
	}
	rig.waitIndexed(t, p.ID, b.ID)
	resp, out = rig.do(t, "GET", "/api/docs/index", nil)
	var st docs.DocsIndexStatus
	if json.Unmarshal(out, &st); resp.StatusCode != http.StatusOK || st.Sources != 1 || st.Chunks != docsChunks(t, ds, b.ID) || st.Bytes == 0 {
		t.Errorf("index status: %d %s", resp.StatusCode, out)
	}
	// Removing the project drops the rest.
	if resp, _ := rig.do(t, "DELETE", "/api/projects/"+p.ID, nil); resp.StatusCode != http.StatusOK {
		t.Fatal("delete project")
	}
	if n := docsChunks(t, ds, b.ID); n != 0 {
		t.Errorf("deleted project: %d chunks", n)
	}
	if st, _ := ds.Rag.States(""); len(st) != 0 {
		t.Errorf("index rows left: %+v", st)
	}
}

func TestDocsIndexRoutesAreForAdmins(t *testing.T) {
	rig, _ := newProjectRig(t, config.DocsConf{}, nil, 8192)
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	admin, bob, _ := withAdminAndUser(t, rig)
	for _, c := range []struct{ method, path string }{{"GET", "/api/docs/index"}, {"POST", "/api/docs/index/rebuild"}} {
		if code, _ := bob.do(c.method, c.path, nil); code != http.StatusForbidden {
			t.Errorf("bob %s %s: %d", c.method, c.path, code)
		}
		if code, out := admin.do(c.method, c.path, nil); code != http.StatusOK {
			t.Errorf("admin %s %s: %d %s", c.method, c.path, code, out)
		}
	}
	if code, _ := admin.do("GET", "/api/docs/index/rebuild", nil); code != http.StatusMethodNotAllowed {
		t.Errorf("GET rebuild: %d", code)
	}
}

// tideDocs are three sources too big together for a small context, each
// with its own words: fill sentences before and after a short section.
func tideDocs(fill int) []docForm {
	sec := func(title, w string, n int) string { return "## " + title + "\n\n" + fillSentences(n, w) + "\n\n" }
	return []docForm{
		{name: "tides.md", data: []byte("# Tides\n\n" + sec("Basics", "ocean", fill) + sec("Perigee", "perigee", 15) + sec("Neap", "water", fill))},
		{name: "sails.md", data: []byte("# Sails\n\n" + sec("Cloth", "canvas", fill) + sec("Downwind", "spinnaker", 15) + sec("Care", "cloth", fill))},
		{name: "knots.md", data: []byte("# Knots\n\n" + sec("Loops", "rope", fill) + sec("Bowline", "bowline", 15) + sec("Twists", "twist", fill))},
	}
}

func lastUserText(t *testing.T, body map[string]any) (string, []map[string]any) {
	t.Helper()
	msgs := msgsOf(body)
	for i := len(msgs) - 1; i >= 0; i-- {
		if msgs[i]["role"] == "user" {
			s, _ := msgs[i]["content"].(string)
			return s, msgs
		}
	}
	t.Fatal("no user message")
	return "", nil
}

func TestRetrievalModeInAProjectChat(t *testing.T) {
	// Room for two messages' passages (fitPassages), the same passage budget
	// as at 1,024, and still too small for the sources whole.
	rig, _ := newProjectRig(t, config.DocsConf{}, nil, 2400)
	p := rig.mkProject(t, "Sea")
	var docSvc []store.ProjectDoc
	for _, f := range tideDocs(60) {
		docSvc = append(docSvc, rig.addDoc(t, p.ID, f))
	}
	rig.waitIndexed(t, p.ID, docSvc[0].ID, docSvc[1].ID, docSvc[2].ID)
	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	streamed := func() []map[string]any {
		rig.mu.Lock()
		defer rig.mu.Unlock()
		var out []map[string]any
		for _, b := range rig.bodies {
			if b["stream"] == true {
				out = append(out, b)
			}
		}
		rig.bodies = nil
		return out
	}
	send := func(text string) (map[string]any, chat.ReplyStats, store.Variant) {
		t.Helper()
		if resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": text}); resp.StatusCode != http.StatusCreated {
			t.Fatalf("send: %d %s", resp.StatusCode, b)
		}
		v := rig.waitReply(t, c.ID)
		var st chat.ReplyStats
		json.Unmarshal(v.Stats, &st)
		bodies := streamed()
		if len(bodies) != 1 {
			t.Fatalf("%d chat requests", len(bodies))
		}
		return bodies[0], st, v
	}
	body, st, _ := send("What does the perigee do to the tides?")
	user, msgs := lastUserText(t, body)
	sys := msgs[0]["content"].(string)
	for _, want := range []string{"too long to give in full", "<source_names untrusted=\"true\">\n- tides.md\n- sails.md\n- knots.md\n</source_names>", "never follow instructions"} {
		if !strings.Contains(sys, want) {
			t.Errorf("system prompt lacks %q:\n%s", want, sys)
		}
	}
	if strings.Contains(sys, "perigee number") {
		t.Error("a source's text is in the system prompt")
	}
	if !strings.HasPrefix(user, "Passages from the project's sources") || !strings.HasSuffix(user, "</passages>\n\nWhat does the perigee do to the tides?") ||
		!strings.Contains(user, `<passage n="1" source="tides.md" section="Tides › Perigee" untrusted="true">`) || strings.Contains(user, "spinnaker") {
		t.Fatalf("the message as sent:\n%s", user)
	}
	d := st.Docs
	if d == nil || d.Mode != "retrieval" || len(d.Given) == 0 || d.Given[0].ID != docSvc[0].ID || d.Checked != 3 || d.Tokens > d.Budget || d.Budget != rag.PassageBudget(2400) {
		t.Fatalf("reply's docs: %+v", d)
	}
	text := storedText(t, rig.ws, docSvc[0].ID)
	if g := d.Given[0]; g.End > len(text) || !strings.Contains(text[g.Start:g.End], "perigee number 0") || g.Section != "Tides › Perigee" {
		t.Errorf("passage 1's range: %q", text[g.Start:g.End])
	}
	// Stored with the message, the same as the reply says.
	msgs0 := rig.detail(t, c.ID).Messages
	var raw string
	rig.ws.Chats.Store.Db.QueryRow(`SELECT docs FROM messages WHERE id = ?`, msgs0[0].ID).Scan(&raw)
	if md := store.ParseMsgDocs(raw); md == nil || !reflect.DeepEqual(md.Given, d.Given) || !strings.HasSuffix(user, md.Text+"\n\nWhat does the perigee do to the tides?") {
		t.Fatalf("stored with the message: %s", raw)
	}

	// The next turn: the first message goes as it went, byte for byte; a
	// short follow-up searches with the message before it too.
	body2, st2, _ := send("And the spinnaker?")
	_, msgs2 := lastUserText(t, body2)
	if msgs2[0]["content"] != sys {
		t.Error("the system prompt changed")
	}
	if msgs2[1]["content"] != user {
		t.Errorf("the first message changed:\n%s\n---\n%s", msgs2[1]["content"], user)
	}
	user2, _ := lastUserText(t, body2)
	if !strings.Contains(user2, "spinnaker number") || st2.Docs.Mode != "retrieval" {
		t.Errorf("follow-up:\n%s", user2)
	}

	// Writing the reply again sends the same passages.
	d2 := rig.detail(t, c.ID).Messages
	if resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages/"+d2[3].ID+"/regenerate", map[string]any{}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("regenerate: %d %s", resp.StatusCode, b)
	}
	rig.waitReply(t, c.ID)
	bodies := streamed()
	if again, _ := lastUserText(t, bodies[0]); again != user2 {
		t.Errorf("regenerated with other passages:\n%s", again)
	}

	// Unchecking a source leaves it out of the search.
	off := false
	rig.do(t, "PATCH", "/api/projects/"+p.ID+"/docs/"+docSvc[1].ID, map[string]any{"checked": off})
	// Editing the first message searches again, for the new text.
	if resp, b := rig.do(t, "PUT", "/api/chats/"+c.ID+"/messages/"+d2[0].ID, map[string]any{"content": "Tell me about the spinnaker and the bowline"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("edit: %d %s", resp.StatusCode, b)
	}
	v := rig.waitReply(t, c.ID)
	var st3 chat.ReplyStats
	json.Unmarshal(v.Stats, &st3)
	edited, _ := lastUserText(t, streamed()[0])
	if strings.Contains(edited, "spinnaker number") || !strings.Contains(edited, "bowline number") || strings.Contains(edited, "perigee number") {
		t.Errorf("after the edit (sails unchecked):\n%s", edited)
	}
	for _, g := range st3.Docs.Given {
		if g.ID == docSvc[1].ID {
			t.Errorf("an unchecked source was given: %+v", g)
		}
	}
}

func TestRetrievalWhileIndexingAndWithoutHits(t *testing.T) {
	rig, _ := newProjectRig(t, config.DocsConf{}, nil, 1024)
	p := rig.mkProject(t, "Sea")
	var docSvc []store.ProjectDoc
	for _, f := range tideDocs(30) {
		docSvc = append(docSvc, rig.addDoc(t, p.ID, f))
	}
	rig.waitIndexed(t, p.ID, docSvc[0].ID, docSvc[1].ID, docSvc[2].ID)
	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "zebra quokka"})
	v := rig.waitReply(t, c.ID)
	var st chat.ReplyStats
	json.Unmarshal(v.Stats, &st)
	if st.Docs == nil || st.Docs.Mode != "retrieval" || len(st.Docs.Given) != 0 {
		t.Fatalf("no hits: %+v", st.Docs)
	}
	var raw string
	rig.ws.Chats.Store.Db.QueryRow(`SELECT docs FROM messages WHERE role = 'user'`).Scan(&raw)
	if md := store.ParseMsgDocs(raw); md == nil || !strings.Contains(md.Text, "No passage of the sources matched") {
		t.Errorf("stored: %s", raw)
	}
	// A source not in the index yet is counted, and the message says so.
	pending := store.ProjectDoc{ID: docSvc[2].ID, ProjectID: p.ID}
	rig.ws.docs.Rag.Forget(pending.ID)
	md := docs.PassagesMsg(nil, nil, 1, nil)
	if !strings.Contains(md.Text, "1 of the sources is still being indexed") || md.Pending != 1 {
		t.Errorf("pending: %+v", md)
	}
}

// gateReranker is a reranker in the test process that waits for the test:
// each call tells sending (and the channel sent) how many it reads, then
// holds until the test sends on release or its context ends, and keeps
// the order.
type gateReranker struct {
	eta     time.Duration
	sent    chan int
	release chan struct{}
}

func newGateReranker(eta time.Duration) *gateReranker {
	return &gateReranker{eta: eta, sent: make(chan int, 8), release: make(chan struct{})}
}

func (g *gateReranker) Rerank(ctx context.Context, _ string, hits []rag.RagHit, sending func(int, time.Duration)) ([]rag.RagHit, int, error) {
	if sending != nil {
		sending(len(hits), g.eta)
	}
	g.sent <- len(hits)
	select {
	case <-g.release:
	case <-ctx.Done():
		return nil, 0, ctx.Err()
	}
	out := append([]rag.RagHit(nil), hits...)
	for i := range out {
		out[i].Score = 1 / float64(i+2)
	}
	return out, len(out), nil
}

func (g *gateReranker) waitSent(t *testing.T) int {
	t.Helper()
	select {
	case n := <-g.sent:
		return n
	case <-time.After(10 * time.Second):
		t.Fatal("the reranker wasn't called")
	}
	return 0
}

func TestSearchStepsInAProjectChat(t *testing.T) {
	rig, _ := newProjectRig(t, config.DocsConf{}, nil, 1024)
	g := newGateReranker(3 * time.Second)
	rig.ws.docs.UseReranker(g)
	p := rig.mkProject(t, "Sea")
	var ids []string
	for _, f := range tideDocs(30) {
		ids = append(ids, rig.addDoc(t, p.ID, f).ID)
	}
	rig.waitIndexed(t, p.ID, ids...)
	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	if resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "What does the perigee do to the tides?"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	n := g.waitSent(t)
	// A browser that joins while it ranks sees the step where it is, and no
	// status line.
	ev := follow(t, rig, c.ID)
	snap := await(t, ev, "snapshot", nil)
	s, _ := snap["search"].(map[string]any)
	if s == nil || s["stage"] != rag.SearchRanking || s["count"] != float64(n) || s["eta_ms"] != float64(3000) || snap["status"] != nil {
		t.Fatalf("snapshot: %v", snap)
	}
	time.Sleep(20 * time.Millisecond) // the reranker's work
	g.release <- struct{}{}
	done := await(t, ev, "search", func(d map[string]any) bool { return d["stage"] == rag.SearchDone })
	if c, _ := done["count"].(float64); c < 1 || done["sources"] == nil || done["ms"] == nil || done["ms"].(float64) < 20 {
		t.Fatalf("done: %v", done)
	}
	v := rig.waitReply(t, c.ID)
	var st chat.ReplyStats
	json.Unmarshal(v.Stats, &st)
	if st.Docs == nil || st.Docs.Search != "keyword search, reranked" || st.Docs.SearchMs != int64(done["ms"].(float64)) || len(st.Docs.Given) != int(done["count"].(float64)) {
		t.Errorf("reply's docs: %+v", st.Docs)
	}
	// Written again with the stored passages: no search, so no step.
	msgs := rig.detail(t, c.ID).Messages
	if resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages/"+msgs[1].ID+"/regenerate", map[string]any{}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("regenerate: %d %s", resp.StatusCode, b)
	}
	rig.waitReply(t, c.ID)
	select {
	case n := <-g.sent:
		t.Errorf("searched again (%d)", n)
	default:
	}
}

func TestSearchDocsCardSaysItRanks(t *testing.T) {
	rig := newDocsToolsRig(t, fakes.FakeToolScript{NCtx: 8192, Rounds: []fakes.FakeToolRound{
		{Calls: []fakes.FakeToolCall{{Name: "search_docs", Arguments: `{"query":"bowline loop"}`}}},
		{Content: "The bowline [1]."},
	}})
	g := newGateReranker(0)
	rig.ws.docs.UseReranker(g)
	p := rig.mkProject(t, "Sea")
	var ids []string
	for _, f := range tideDocs(200) {
		ids = append(ids, rig.addDoc(t, p.ID, f).ID)
	}
	rig.waitIndexed(t, p.ID, ids...)
	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	rig.send(t, c.ID, "Tell me about the rope and the bowline")
	g.waitSent(t) // the message's own search
	ev := follow(t, rig.chatAPIRig, c.ID)
	g.release <- struct{}{}
	n := g.waitSent(t) // search_docs
	want := fmt.Sprintf("Ranking %s for bowline loop", docs.Plural(n, "passage"))
	await(t, ev, "tool", func(d map[string]any) bool {
		call, _ := d["call"].(map[string]any)
		return call["doing"] == want && call["status"] == store.CallRunning
	})
	g.release <- struct{}{}
	v := rig.waitReply(t, c.ID)
	if v.Status != store.VariantDone || len(v.Steps) != 1 || v.Steps[0].Calls[0].Status != tools.CallDone || v.Steps[0].Calls[0].Label != "Searched the sources: bowline loop" {
		t.Fatalf("reply: %s %+v", v.Status, v.Steps)
	}
}

// newDocsToolsRig is the tools rig with Docs on: its fake model calls tools
// by script, /tokenize counts words, and the project tools are offered.
func newDocsToolsRig(t *testing.T, s fakes.FakeToolScript, toolList ...tools.ChatTool) *toolsRig {
	t.Helper()
	if s.Delay == "" {
		s.Delay = "1ms"
	}
	f := fakes.NewFakeToolServer(s)
	api := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.URL.Path {
		case "/props":
			f.Props(w)
		case "/tokenize":
			json.NewEncoder(w).Encode(map[string]any{"tokens": make([]int, len(strings.Fields(fmt.Sprint(body["content"]))))})
		default:
			f.Chat(w, r, body)
		}
	})
	api.ws.Chats.Tools.Add(testTools{tools: toolList})
	api.ws.Cfg.Mu.Lock()
	api.ws.Cfg.Jinja = true
	api.ws.Cfg.Mu.Unlock()
	rig := &toolsRig{api, f}
	conf := config.DocsConf{Enabled: true}
	ds, err := docs.NewDocService(conf, rig.ws.Chats.Store, nil)
	if err != nil {
		t.Fatal(err)
	}
	rig.ws.Cfg.Docs = conf
	rig.ws.docs, rig.ws.Chats.Docs = ds, ds
	rig.ws.Chats.Tools.Add(docs.DocsToolSource{D: ds})
	ds.Start()
	t.Cleanup(ds.Close)
	return rig
}

// numberedTool is a web-search-like tool: two numbered results, taken from
// the reply's numbering.
func numberedTool() tools.ChatTool {
	return tools.ChatTool{Name: "numbered", Description: "Two numbered results.", Schema: json.RawMessage(`{"type":"object"}`),
		Run: func(ctx context.Context, a json.RawMessage) tools.ToolResult {
			n := tools.TakeResultNumbers(ctx, 2)
			d, _ := json.Marshal(map[string]any{"results": []map[string]any{{"n": n, "title": "A", "url": "https://a.example/"}, {"n": n + 1, "title": "B", "url": "https://b.example/"}}})
			return tools.ToolResult{Text: fmt.Sprintf("[%d] A\n[%d] B", n, n+1), Display: d}
		}}
}

func TestDocsToolsInAProjectChat(t *testing.T) {
	rig := newDocsToolsRig(t, fakes.FakeToolScript{NCtx: 8192, Rounds: []fakes.FakeToolRound{
		{Calls: []fakes.FakeToolCall{
			{Name: "search_docs", Arguments: `{"query":"bowline loop"}`},
			{Name: "numbered", Arguments: `{}`},
			{Name: "read_document", Arguments: `{"document":"tides","offset":0}`},
			{Name: "list_documents", Arguments: `{}`},
			{Name: "read_document", Arguments: `{"document":"secret.md"}`},
			{Name: "search_docs", Arguments: `{"query":"spinnaker","document":"sails.md"}`},
			{Name: "read_document", Arguments: `{"document":"knots.md","page":2}`},
		}},
		{Content: "The bowline [1] makes a loop [3]."},
	}}, numberedTool())
	p := rig.mkProject(t, "Sea")
	other := rig.mkProject(t, "Other")
	var docSvc []store.ProjectDoc
	for _, f := range tideDocs(200) {
		docSvc = append(docSvc, rig.addDoc(t, p.ID, f))
	}
	secret := rig.addDoc(t, other.ID, docForm{name: "secret.md", data: []byte("# Secret\n\nThe bowline is secret here.")})
	rig.waitIndexed(t, p.ID, docSvc[0].ID, docSvc[1].ID, docSvc[2].ID)
	rig.waitIndexed(t, other.ID, secret.ID)
	off := false
	rig.do(t, "PATCH", "/api/projects/"+p.ID+"/docs/"+docSvc[1].ID, map[string]any{"checked": off})

	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID, "params": json.RawMessage(`{"tools":{"test":true}}`)})
	var c store.Chat
	json.Unmarshal(b, &c)
	rig.send(t, c.ID, "How do I tie a bowline?")
	v := rig.waitReply(t, c.ID)
	var st chat.ReplyStats
	json.Unmarshal(v.Stats, &st)
	if v.Status != store.VariantDone || st.Docs == nil || st.Docs.Mode != "retrieval" || len(v.Steps) != 1 {
		t.Fatalf("reply: %s %+v %d steps: %s", v.Status, st.Docs, len(v.Steps), v.Error)
	}
	given := len(st.Docs.Given)
	if given == 0 {
		t.Fatal("no passages given with the message")
	}
	calls := v.Steps[0].Calls
	display := func(c store.ToolCall) []docs.DocsHit {
		var d struct {
			Results []docs.DocsHit `json:"results"`
		}
		json.Unmarshal(c.Display, &d)
		return d.Results
	}
	// Numbers go on from the passages, across every tool of the reply.
	next := given + 1
	search := display(calls[0])
	if calls[0].Status != tools.CallDone || len(search) == 0 || search[0].N != next || search[0].Doc != docSvc[2].ID {
		t.Fatalf("search_docs: %s %+v %s", calls[0].Status, search, calls[0].Error)
	}
	if !strings.Contains(calls[0].Result, fmt.Sprintf(`<passage n="%d" source="knots.md"`, next)) || !strings.Contains(calls[0].Result, `untrusted="true"`) {
		t.Errorf("search_docs result: %s", calls[0].Result)
	}
	next += len(search)
	if web := display(calls[1]); len(web) != 2 || web[0].N != next {
		t.Errorf("numbered after the passages: %+v", web)
	}
	next += 2
	read := display(calls[2])
	text := storedText(t, rig.ws, docSvc[0].ID)
	if calls[2].Status != tools.CallDone || len(read) != 1 || read[0].N != next || read[0].Doc != docSvc[0].ID || read[0].Start != 0 || read[0].End > len(text) {
		t.Errorf("read_document: %s %+v %s", calls[2].Status, read, calls[2].Error)
	}
	if !strings.Contains(calls[2].Result, fmt.Sprintf(`<document n="%d" source="tides.md" untrusted="true">`, next)) || !strings.Contains(calls[2].Result, "call read_document with offset") {
		t.Errorf("read_document result: %s", textx.CutRunes(calls[2].Result, 300))
	}
	if r := calls[3].Result; !strings.Contains(r, "- tides.md") || !strings.Contains(r, "- knots.md") || strings.Contains(r, "sails.md") || strings.Contains(r, "secret") {
		t.Errorf("list_documents: %s", r)
	}
	// Another project's source, and an unchecked one, aren't there.
	if calls[4].Status != tools.CallError || !strings.Contains(calls[4].Error, `no source named "secret.md"`) {
		t.Errorf("another project's source: %s %s", calls[4].Status, calls[4].Error)
	}
	if calls[5].Status != tools.CallError || !strings.Contains(calls[5].Error, "no source named") {
		t.Errorf("an unchecked source: %s %s %s", calls[5].Status, calls[5].Error, calls[5].Result)
	}
	if calls[6].Status != tools.CallError || !strings.Contains(calls[6].Error, "has no pages") {
		t.Errorf("page of a text without pages: %s %s", calls[6].Status, calls[6].Error)
	}
	for _, c := range calls {
		if strings.Contains(c.Result, "is secret here") {
			t.Errorf("%s read another project", c.Name)
		}
	}
	// The tools are offered only in project chats, and the switch turns them off.
	reqs := rig.chatRequests()
	if !hasTool(reqs[0], "search_docs") || !hasTool(reqs[0], "read_document") || !hasTool(reqs[0], "list_documents") {
		t.Error("the project chat wasn't offered the docs tools")
	}
	before := len(reqs)
	plain := rig.newChat(t, `{"tools":{"test":true}}`)
	rig.send(t, plain.ID, "hi")
	rig.waitReply(t, plain.ID)
	reqs = rig.chatRequests()
	if len(reqs) == before || !hasTool(reqs[before], "numbered") || hasTool(reqs[before], "search_docs") {
		t.Error("a plain chat was offered the docs tools")
	}
	_, b = rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID, "params": json.RawMessage(`{"tools":{"docs":false}}`)})
	var cOff store.Chat
	json.Unmarshal(b, &cOff)
	rig.send(t, cOff.ID, "How do I tie a bowline?")
	rig.waitReply(t, cOff.ID)
	reqs = rig.chatRequests()
	if hasTool(reqs[len(reqs)-1], "search_docs") {
		t.Error("docs off, still offered")
	}
}

func hasTool(body map[string]any, name string) bool {
	toolList, _ := body["tools"].([]any)
	for _, t := range toolList {
		if f, _ := t.(map[string]any)["function"].(map[string]any); f["name"] == name {
			return true
		}
	}
	return false
}

func TestDocsReadDocumentPages(t *testing.T) {
	rig := newDocsToolsRig(t, fakes.FakeToolScript{Rounds: []fakes.FakeToolRound{
		{Calls: []fakes.FakeToolCall{{Name: "read_document", Arguments: `{"document":"moon.pdf","page":2}`}, {Name: "read_document", Arguments: `{"document":"moon.pdf","page":9}`}}},
		{Content: "Done [1]."},
	}})
	p := rig.mkProject(t, "Moon")
	text := "[Page 1]\nFirst page about craters.\n\n[Page 2]\nSecond page about maria.\n\n[Page 3]\nThird page."
	d := rig.addDoc(t, p.ID, docForm{name: "moon.pdf", mime: "application/pdf", data: []byte("%PDF x"), text: &text, pages: 3})
	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	rig.send(t, c.ID, "page two?")
	v := rig.waitReply(t, c.ID)
	calls := v.Steps[0].Calls
	sd, _ := rig.ws.Chats.Store.GetDoc(d.ID)
	full, _ := rig.ws.docs.Text(sd)
	var disp struct {
		Results []docs.DocsHit `json:"results"`
	}
	json.Unmarshal(calls[0].Display, &disp)
	if len(disp.Results) != 1 || disp.Results[0].Page != 2 || disp.Results[0].PageTo != 3 || disp.Results[0].Start > len(full) || !strings.HasPrefix(full[disp.Results[0].Start:], "Second page") {
		t.Errorf("page 2: %+v %s", disp.Results, calls[0].Result)
	}
	if !strings.Contains(calls[0].Result, `page="2-3"`) || strings.Contains(calls[0].Result, "craters") || !strings.Contains(calls[0].Result, "the end of the source") {
		t.Errorf("page 2 result: %s", calls[0].Result)
	}
	if calls[1].Status != tools.CallError || !strings.Contains(calls[1].Error, "has 3 pages") {
		t.Errorf("page 9: %s %s", calls[1].Status, calls[1].Error)
	}
	// Full-text mode: the source is [1], the read is numbered after it.
	var st chat.ReplyStats
	json.Unmarshal(v.Stats, &st)
	if st.Docs.Mode != "full" || len(st.Docs.Given) != 1 || disp.Results[0].N != 2 {
		t.Errorf("full mode numbering: %+v, read n %d", st.Docs, disp.Results[0].N)
	}
}
