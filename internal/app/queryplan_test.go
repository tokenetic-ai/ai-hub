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

	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func TestUseRunningNeverLoads(t *testing.T) {
	r := newSchedRig(t, map[int]int64{0: 32000}, schedInst{name: "a", load: config.LoadOnDemand, needMB: 20000})
	a := r.mgr.Get("a")
	if rel, ok := r.mgr.Sched.UseRunning(a); ok {
		rel()
		t.Fatal("used a model that isn't running")
	}
	time.Sleep(50 * time.Millisecond)
	if r.starts("a") != 0 || r.odState("a").Op != nil {
		t.Fatal("a model was loaded")
	}
	r.mustUse("a")()
	used := r.odState("a").LastUsed
	rel, ok := r.mgr.Sched.UseRunning(a)
	if !ok || r.odState("a").Inflight != 1 || !r.odState("a").LastUsed.After(used) {
		t.Fatalf("a running model wasn't used: %+v", r.odState("a"))
	}
	rel()
	rel()
	if n := r.odState("a").Inflight; n != 0 {
		t.Errorf("in flight after: %d", n)
	}
}

// planChat is a project chat in retrieval mode on the project rig: three
// sources too big for its context.
func planChat(t *testing.T, rig *chatAPIRig) (store.Project, []store.ProjectDoc, store.Chat) {
	t.Helper()
	p := rig.mkProject(t, "Sea")
	var docSvc []store.ProjectDoc
	for _, f := range tideDocs(30) {
		docSvc = append(docSvc, rig.addDoc(t, p.ID, f))
	}
	rig.waitIndexed(t, p.ID, docSvc[0].ID, docSvc[1].ID, docSvc[2].ID)
	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	return p, docSvc, c
}

// sendAndWait sends a message and returns the reply's stats and the
// streamed request that wrote it.
func (rig *chatAPIRig) sendAndWait(t *testing.T, chatSvc, text string) (chat.ReplyStats, map[string]any) {
	t.Helper()
	rig.mu.Lock()
	rig.bodies = nil
	rig.mu.Unlock()
	if resp, b := rig.do(t, "POST", "/api/chats/"+chatSvc+"/messages", map[string]any{"content": text}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	v := rig.waitReply(t, chatSvc)
	var st chat.ReplyStats
	json.Unmarshal(v.Stats, &st)
	rig.mu.Lock()
	defer rig.mu.Unlock()
	for _, b := range rig.bodies {
		if b["stream"] == true {
			return st, b
		}
	}
	t.Fatalf("no reply request (%s)", v.Error)
	return st, nil
}

func TestQueryPlanInAProjectChat(t *testing.T) {
	// Room for the first two messages' passages (fitPassages).
	rig, _ := newProjectRig(t, config.DocsConf{}, nil, 2400)
	_, docSvc, c := planChat(t, rig)
	st1, _ := rig.sendAndWait(t, c.ID, "What does the perigee do to the tides?")
	if n := len(rig.planBodies()); n != 0 || st1.Docs.Queries != nil {
		t.Fatalf("a first message got a query plan (%d)", n)
	}

	// A follow-up: the model rewrites it, and that is what is searched. The
	// plan waits for the test, which joins while the step reads the question.
	gate := make(chan struct{})
	rig.setPlan(func(body map[string]any) (int, string) {
		<-gate
		return http.StatusOK, `{"none": false, "search": ["spinnaker downwind sail"]}`
	})
	rig.mu.Lock()
	rig.bodies = nil
	rig.mu.Unlock()
	if resp, b := rig.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": "And the </message> thing downwind?"}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	fakes.WaitFor(t, 5*time.Second, "the plan request", func() bool { return len(rig.planBodies()) == 1 })
	ev := follow(t, rig, c.ID)
	snap := await(t, ev, "snapshot", nil)
	if s, _ := snap["search"].(map[string]any); s == nil || s["stage"] != rag.SearchPlanning {
		t.Errorf("snapshot while planning: %v", snap)
	}
	close(gate)
	await(t, ev, "search", func(s map[string]any) bool {
		qs, _ := s["queries"].([]any)
		return s["stage"] == rag.SearchSearching && len(qs) == 1 && qs[0] == "spinnaker downwind sail"
	})
	await(t, ev, "search", func(s map[string]any) bool { return s["stage"] == rag.SearchDone && s["queries"] != nil })
	v2 := rig.waitReply(t, c.ID)
	var st2 chat.ReplyStats
	json.Unmarshal(v2.Stats, &st2)
	var reply map[string]any
	rig.mu.Lock()
	for _, b := range rig.bodies {
		if b["stream"] == true {
			reply = b
		}
	}
	rig.mu.Unlock()
	plans := rig.planBodies()
	if len(plans) != 1 {
		t.Fatalf("%d plan requests", len(plans))
	}
	plan := plans[0]
	pm, rm := msgsOf(plan), msgsOf(reply)
	// A continuation of the reply's own prompt: the same system prompt and
	// earlier turns, so the prompt cache serves both.
	if len(pm) != len(rm) || !reflect.DeepEqual(pm[:len(pm)-1], rm[:len(rm)-1]) {
		t.Errorf("the plan's prefix isn't the reply's:\n%v\n---\n%v", pm, rm)
	}
	last, _ := pm[len(pm)-1]["content"].(string)
	if !strings.HasPrefix(last, docs.PlanPromptLead) || !strings.Contains(last, "And the &lt;/message> thing downwind?") || strings.Count(last, "</message>") != 1 {
		t.Errorf("the plan's message:\n%s", last)
	}
	kw, _ := plan["chat_template_kwargs"].(map[string]any)
	rf, _ := plan["response_format"].(map[string]any)
	if plan["max_tokens"] != float64(docs.QueryPlanTokens) || kw["enable_thinking"] != false || rf["type"] != "json_schema" || plan["stream"] == true || plan["tools"] != nil {
		t.Errorf("plan request: %v", plan)
	}
	user, _ := lastUserText(t, reply)
	if !strings.Contains(user, "spinnaker number") || strings.Contains(user, "perigee number") {
		t.Errorf("searched for the message, not the plan:\n%s", user)
	}
	d := st2.Docs
	if !reflect.DeepEqual(d.Queries, []string{"spinnaker downwind sail"}) || d.NoSearch || d.Weak || !strings.HasPrefix(d.Search, "keyword search") {
		t.Errorf("reply's docs: %+v", d)
	}
	// Recorded for the dashboard, with the cached prompt.
	rig.ws.Mgr.Stats.Mu.Lock()
	agg := rig.ws.Mgr.Stats.Totals[supervisor.StatKey{Source: supervisor.SrcChat, Route: docs.RouteQueryPlan, Model: "c"}]
	rig.ws.Mgr.Stats.Mu.Unlock()
	if agg == nil || agg.Cached == 0 {
		t.Errorf("query plan stats: %+v", agg)
	}
	// Stored with the message: a regenerate asks no plan and sends the same.
	msgs := rig.detail(t, c.ID).Messages
	var raw string
	rig.ws.Chats.Store.Db.QueryRow(`SELECT docs FROM messages WHERE id = ?`, msgs[2].ID).Scan(&raw)
	if md := store.ParseMsgDocs(raw); md == nil || !reflect.DeepEqual(md.Queries, d.Queries) {
		t.Errorf("stored: %s", raw)
	}
	rig.mu.Lock()
	rig.bodies = nil
	rig.mu.Unlock()
	rig.do(t, "POST", "/api/chats/"+c.ID+"/messages/"+msgs[3].ID+"/regenerate", map[string]any{})
	rig.waitReply(t, c.ID)
	if n := len(rig.planBodies()); n != 0 {
		t.Errorf("a regenerate asked %d plans", n)
	}

	// The plan says no search: no passages for the message; the earlier
	// ones keep their numbers.
	rig.setPlan(func(body map[string]any) (int, string) { return http.StatusOK, `{"none": true, "search": []}` })
	st3, reply3 := rig.sendAndWait(t, c.ID, "Thanks!")
	user3, _ := lastUserText(t, reply3)
	if !strings.HasPrefix(user3, "(No search of the project's sources was made for this message") || !strings.HasSuffix(user3, "\n\nThanks!") || strings.Contains(user3, "<passage ") {
		t.Errorf("no-search message:\n%s", user3)
	}
	if d3 := st3.Docs; !d3.NoSearch || !reflect.DeepEqual(d3.Given, d.Given) || d3.Tokens != 0 || d3.Queries != nil {
		t.Errorf("no-search docs: %+v", d3)
	}
	// The earlier message still goes byte for byte as it went.
	um := msgsOf(reply3)
	if second, _ := um[3]["content"].(string); second != user {
		t.Errorf("an earlier message changed:\n%s", second)
	}

	// The plan fails: the message is searched as written, and the row says why.
	rig.setPlan(func(body map[string]any) (int, string) { return http.StatusInternalServerError, "" })
	st4, _ := rig.sendAndWait(t, c.ID, "What about the bowline?")
	if d4 := st4.Docs; !strings.Contains(d4.Search, "searched for the message as written: the query plan c: refused by the test") || d4.Queries != nil || len(d4.Given) == 0 {
		t.Errorf("failed plan: %+v", d4)
	}
	// Too slow: the same, after queryPlanTimeout.
	old := docs.QueryPlanTimeout
	docs.QueryPlanTimeout = 100 * time.Millisecond
	t.Cleanup(func() { docs.QueryPlanTimeout = old })
	rig.setPlan(func(body map[string]any) (int, string) {
		time.Sleep(400 * time.Millisecond)
		return http.StatusOK, `{"none": false, "search": ["x"]}`
	})
	st5, _ := rig.sendAndWait(t, c.ID, "And the twist?")
	if d5 := st5.Docs; !strings.Contains(d5.Search, "the query plan took over 100ms") || d5.Queries != nil {
		t.Errorf("slow plan: %+v", d5)
	}
	docs.QueryPlanTimeout = old
	// A server that refuses the schema is asked again without it.
	tries := 0
	rig.setPlan(func(body map[string]any) (int, string) {
		tries++
		if body["response_format"] != nil {
			return http.StatusBadRequest, ""
		}
		return http.StatusOK, `{"none": false, "search": ["bowline loop", "perigee tide"]}`
	})
	st6, reply6 := rig.sendAndWait(t, c.ID, "Both of them, please")
	user6, _ := lastUserText(t, reply6)
	if tries != 2 || !reflect.DeepEqual(st6.Docs.Queries, []string{"bowline loop", "perigee tide"}) || !strings.Contains(user6, "bowline number") || !strings.Contains(user6, "perigee number") {
		t.Errorf("two queries after a 400 (%d tries): %+v\n%s", tries, st6.Docs, user6)
	}
	_ = docSvc
}

func TestQueryPlanWithTools(t *testing.T) {
	rig := newDocsToolsRig(t, fakes.FakeToolScript{NCtx: 8192, Plan: `{"none": false, "search": ["bowline knot"]}`, Rounds: []fakes.FakeToolRound{{Content: "The bowline [1]."}}})
	p := rig.mkProject(t, "Sea")
	var ids []string
	for _, f := range tideDocs(200) {
		ids = append(ids, rig.addDoc(t, p.ID, f).ID)
	}
	rig.waitIndexed(t, p.ID, ids...)
	_, b := rig.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID, "params": json.RawMessage(`{"think": true}`)})
	var c store.Chat
	json.Unmarshal(b, &c)
	rig.sendAndWait(t, c.ID, "Tell me about the rope loops")
	_, reply := rig.sendAndWait(t, c.ID, "And the other one?")
	plans := rig.planBodies()
	if len(plans) != 1 {
		t.Fatalf("%d plans", len(plans))
	}
	plan := plans[0]
	pm, rm := msgsOf(plan), msgsOf(reply)
	// The same tools as the reply's first round, never called.
	if !reflect.DeepEqual(plan["tools"], reply["tools"]) || plan["tool_choice"] != "none" || plan["tools"] == nil ||
		len(pm) != len(rm) || !reflect.DeepEqual(pm[:len(pm)-1], rm[:len(rm)-1]) {
		t.Errorf("plan with tools: %v\nreply: %v", plan, reply)
	}
	// The chat thinks: reasoning_effort goes where the reply's does (it
	// sends none), thinking is off for the plan.
	kw, _ := plan["chat_template_kwargs"].(map[string]any)
	if _, ok := plan["reasoning_effort"]; ok || kw["enable_thinking"] != false {
		t.Errorf("thinking: %v", plan)
	}
	user, _ := lastUserText(t, reply)
	if !strings.Contains(user, "bowline number") {
		t.Errorf("searched:\n%s", user)
	}
}

func TestNoCloseMatchAndDepthInAChat(t *testing.T) {
	r := newSearchRig(t, config.DocsConf{Reranker: "test-rerank"}, 1024)
	p := r.mkProject(t, "Sea")
	var ids []string
	for _, f := range tideDocs(30) {
		ids = append(ids, r.addDoc(t, p.ID, f).ID)
	}
	r.waitIndexed(t, p.ID, ids...)
	waitEmbedded(t, r.ds)
	_, b := r.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	// One section has the word: the others score 0, under the floor, and
	// the list is cut to the best three.
	st, _ := r.sendAndWait(t, c.ID, "Perigee?")
	if d := st.Docs; !strings.HasSuffix(d.Search, ", reranked, the best 3 kept") || d.Weak {
		t.Errorf("depth: %+v", d)
	}
	// Nothing has the words: the three closest go as weak matches, and the
	// message says what to do.
	r.setPlan(func(body map[string]any) (int, string) {
		return http.StatusOK, `{"none": false, "search": ["zebra quokka migration"]}`
	})
	st2, reply := r.sendAndWait(t, c.ID, "Zebra quokka migration?")
	d := st2.Docs
	if !d.Weak || len(d.Given) == 0 || len(d.Given) > 3 || d.Search != "keyword and meaning search, reranked" {
		t.Fatalf("no close match: %+v", d)
	}
	user, _ := lastUserText(t, reply)
	if !strings.Contains(user, "No passage is a close match for this message") || !strings.Contains(user, `match="weak"`) ||
		!strings.Contains(user, "</passages>\nNone of these passages is a close match. If they don't answer the message, say so plainly") {
		t.Errorf("weak block:\n%s", user)
	}

	// Strict, with the docs tools: the strict wording, and search again first.
	md := docs.PassagesMsg([]rag.Passage{{DocID: "d", Text: "x", Tokens: 1}}, map[string]string{"d": "a.md"}, 0, &docs.NoCloseMatch{Strict: true, Tools: true})
	if !md.Weak || !strings.Contains(md.Text, "(search_docs) or read the source that should cover it (read_document) before you answer; if the sources still don't cover it, say so in one clear sentence, such as \"The sources don't cover this.\"") {
		t.Errorf("strict block:\n%s", md.Text)
	}
	// None found at all: nothing to call weak.
	if md := docs.PassagesMsg(nil, nil, 0, &docs.NoCloseMatch{}); md.Weak || strings.Contains(md.Text, "close match") {
		t.Errorf("empty weak block: %+v", md)
	}
	// search_docs says it too.
	scope, names := r.scope(t, p.ID)
	ps, info, err := r.ds.Rag.Retrieve(context.Background(), rag.RetrieveReq{Query: "zebra quokka", Scope: scope, Budget: 1500, Names: names, Best: docs.DocsSearchBest})
	if err != nil || !info.Weak || len(ps) == 0 {
		t.Errorf("tool's search: %+v %v", info, err)
	}
}

func TestEvalFollowupsAndDepth(t *testing.T) {
	r := newSearchRig(t, config.DocsConf{Reranker: "test-rerank"}, 1024)
	r.ds.Mgr = r.ws.Mgr
	p := r.mkProject(t, "Sea")
	var ids []string
	for _, f := range append(tideDocs(30), docForm{name: "dealers.md", data: []byte("# Dealers\n\nTo purchase a car, visit the dealer on Monday morning.\n")}) {
		ids = append(ids, r.addDoc(t, p.ID, f).ID)
	}
	r.waitIndexed(t, p.ID, ids...)
	waitEmbedded(t, r.ds)
	// The fake model's plans: the dealer for "where then", nothing for thanks.
	r.setPlan(func(body map[string]any) (int, string) {
		msgs := msgsOf(body)
		last, _ := msgs[len(msgs)-1]["content"].(string)
		switch {
		case strings.Contains(last, "Where then?"):
			return http.StatusOK, `{"none": false, "search": ["dealer to purchase a car"]}`
		case strings.Contains(last, "Thanks"):
			return http.StatusOK, `{"none": true, "search": []}`
		}
		return http.StatusInternalServerError, ""
	})
	after := []map[string]string{{"role": "user", "content": "I want an automobile."}, {"role": "assistant", "content": "Cars are sold by dealers."}}
	file := map[string]any{"questions": []map[string]any{
		{"id": "first", "question": "What is the spinnaker number 3?", "source": "sails.md", "quote": "The spinnaker number 3 is here."},
		{"id": "where", "question": "Where then?", "after": after, "source": "dealers.md", "quote": "purchase a car"},
		{"id": "thanks", "question": "Thanks", "after": after},
		{"id": "fails", "question": "And the bowline number 2?", "after": after, "source": "knots.md", "quote": "The bowline number 2 is here."},
		{"id": "none", "question": "zebra quokka xylophone"},
	}}
	r.do(t, "POST", "/api/projects/"+p.ID+"/eval", file)
	st := waitEval(t, r.chatAPIRig, p.ID)
	if st.State != "done" {
		t.Fatalf("eval: %+v", st)
	}
	res := st.Result
	q := map[string]docs.EvalQuestion{}
	for _, x := range res.Questions {
		q[x.ID] = x
	}
	fu, pl := stageOf(res, docs.StFollowup), stageOf(res, docs.StPlan)
	// Two follow-ups with an answer: as written, "Where then?" isn't found;
	// the plan finds it first. The failed plan is searched as written.
	if fu.Ran != 2 || pl.Ran != 2 || pl.Hit[0] <= fu.Hit[0] || q["where"].Ranks[docs.StPlan] != 1 || q["where"].Ranks[docs.StFollowup] == 1 {
		t.Errorf("follow-up rows: %+v\n%+v\nwhere: %+v", fu, pl, q["where"])
	}
	if x := q["where"].Plan; x == nil || !reflect.DeepEqual(x.Queries, []string{"dealer to purchase a car"}) || q["where"].After != 2 {
		t.Errorf("where's plan: %+v", q["where"])
	}
	if x := q["thanks"].Plan; x == nil || !x.None {
		t.Errorf("thanks' plan: %+v", q["thanks"].Plan)
	}
	if x := q["fails"]; x.Plan == nil || x.Plan.Err == "" || x.Ranks[docs.StPlan] != x.Ranks[docs.StFollowup] {
		t.Errorf("failed plan: %+v", x)
	}
	if q["first"].Plan != nil || len(q["first"].Ranks) == 0 {
		t.Errorf("a first question got a plan: %+v", q["first"])
	}
	if res.Setup.PlanModel != "c" || !strings.HasPrefix(pl.Note, "query plans by c: 1 rewritten, 1 needed no search (no passages) and 1 failed and were searched as written") ||
		fu.Note != "3 questions asked after earlier turns, searched for as written: the fullest search's own runs" {
		t.Errorf("notes: %q / %q", pl.Note, fu.Note)
	}
	// The depth rule's line: it ran in every reranked search, cut them, and
	// found no close match for the question without an answer.
	rr := stageOf(res, docs.StRerank)
	if rr.Depth == nil || rr.Depth.Ran != 5 || rr.Depth.Cut == 0 || rr.Depth.NoAnswer != 2 || rr.Depth.WeakNoAnswer < 1 || rr.Depth.Best != rag.RagBest || rr.Depth.Kept <= 0 {
		t.Errorf("rerank depth: %+v", rr.Depth)
	}
	if fu.Depth != nil {
		t.Errorf("the follow-up row counted the depth again: %+v", fu.Depth)
	}
	if res.Setup.ScoreFloor != 0.002 || res.Setup.ScoreGap != 0.5 || res.Setup.PlanTimeoutMs != docs.QueryPlanTimeout.Milliseconds() {
		t.Errorf("setup: %+v", res.Setup)
	}
	if x := q["none"]; x.Kept[docs.StRerank] == 0 || !strings.Contains(fmt.Sprint(x.Weak), docs.StRerank) {
		t.Errorf("none's depth: %+v %v", x.Kept, x.Weak)
	}

	// No chat model running: the plan row says so, the rest is measured.
	inst := r.ws.Mgr.Get("c")
	inst.Mu.Lock()
	inst.RawState = supervisor.StateStopped
	inst.Mu.Unlock()
	r.do(t, "POST", "/api/projects/"+p.ID+"/eval", file)
	st = waitEval(t, r.chatAPIRig, p.ID)
	inst.Mu.Lock()
	inst.RawState = supervisor.StateRunning
	inst.Mu.Unlock()
	if pl := stageOf(st.Result, docs.StPlan); st.State != "done" || pl.Ran != 0 || pl.Note != "no chat model is running: start one to measure the query plan" || stageOf(st.Result, docs.StFollowup).Ran != 2 {
		t.Errorf("without a model: %+v", pl)
	}
	// Named in the file: that one, or why not.
	file["model"] = "nope"
	r.do(t, "POST", "/api/projects/"+p.ID+"/eval", file)
	st = waitEval(t, r.chatAPIRig, p.ID)
	if pl := stageOf(st.Result, docs.StPlan); pl.Note != `no instance is named "nope" (the file's model)` {
		t.Errorf("named model: %q", pl.Note)
	}
}
