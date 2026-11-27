package app

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// waitEval waits for a project's eval to end.
func waitEval(t *testing.T, rig *chatAPIRig, project string) docs.EvalStatus {
	t.Helper()
	var st docs.EvalStatus
	fakes.WaitFor(t, 30*time.Second, "the eval", func() bool {
		_, b := rig.do(t, "GET", "/api/projects/"+project+"/eval", nil)
		st = docs.EvalStatus{}
		json.Unmarshal(b, &st)
		return st.State != "running"
	})
	return st
}

func TestEvalOnAFixtureProject(t *testing.T) {
	r := newSearchRig(t, config.DocsConf{Reranker: "test-rerank"}, 1024)
	p := r.mkProject(t, "Sea")
	var ids []string
	for _, f := range append(tideDocs(30), docForm{name: "dealers.md", data: []byte("# Dealers\n\nTo purchase a car, visit the dealer on Monday morning.\n")}) {
		ids = append(ids, r.addDoc(t, p.ID, f).ID)
	}
	off := r.addDoc(t, p.ID, docForm{name: "off.md", data: []byte("# Off\n\nUnchecked words.")})
	r.do(t, "PATCH", "/api/projects/"+p.ID+"/docs/"+off.ID, map[string]any{"checked": false})
	r.waitIndexed(t, p.ID, ids...)
	waitEmbedded(t, r.ds)

	if _, b := r.do(t, "GET", "/api/projects/"+p.ID+"/eval", nil); !strings.Contains(string(b), `"state":"none"`) {
		t.Fatalf("before: %s", b)
	}
	if resp, b := r.do(t, "POST", "/api/projects/"+p.ID+"/eval", map[string]any{"questions": []any{}}); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("no questions: %d %s", resp.StatusCode, b)
	}
	file := map[string]any{"name": "fixture", "questions": []map[string]any{
		{"id": "paraphrase", "question": "Where can I buy an automobile?", "source": "dealers.md", "quote": "purchase a CAR,"},
		{"id": "words", "question": "What is the spinnaker number 3?", "source": "sails", "quote": "The spinnaker number 3 is here."},
		{"id": "none", "question": "zebra quokka migration"},
		{"id": "badsource", "question": "Anything?", "source": "nope.md"},
		{"id": "badquote", "question": "Anything?", "source": "knots.md", "quote": "no such words"},
		{"id": "unchecked", "question": "Anything?", "source": "off.md"},
	}}
	resp, b := r.do(t, "POST", "/api/projects/"+p.ID+"/eval", file)
	if resp.StatusCode != http.StatusAccepted || !strings.Contains(string(b), `"total":6`) {
		t.Fatalf("start: %d %s", resp.StatusCode, b)
	}
	st := waitEval(t, r.chatAPIRig, p.ID)
	res := st.Result
	if st.State != "done" || res == nil || st.Done != 6 {
		t.Fatalf("eval: %+v", st)
	}
	if res.Counts != (docs.EvalCounts{Questions: 6, Answerable: 2, Unanswerable: 1, Invalid: 3}) {
		t.Errorf("counts: %+v", res.Counts)
	}
	s := res.Setup
	if s.Embedder != "test-embed" || !strings.HasPrefix(s.EmbedderModel, "test-embed@") || s.Reranker != "test-rerank" || s.ChunkerVersion != rag.ChunkerVersion ||
		s.ChunkTokens != rag.DefaultChunkSize.Target || s.Budget != rag.MaxPassageBudget || s.Sources != 4 || s.Chunks == 0 || s.Embedded != s.Chunks || s.RerankTop != config.RagRerankTop {
		t.Errorf("setup: %+v", s)
	}
	q := map[string]docs.EvalQuestion{}
	for _, x := range res.Questions {
		q[x.ID] = x
	}
	errs := map[string]string{"badsource": `no source is named "nope.md"`, "badquote": "isn't in the text of knots.md", "unchecked": "off.md isn't searched: it is unchecked"}
	for id, want := range errs {
		if !strings.Contains(q[id].Error, want) {
			t.Errorf("%s: %q", id, q[id].Error)
		}
	}
	// A paraphrase: keyword search can't find it, meaning search can, and the
	// reranker puts it first; the passages a chat gets hold it except with
	// keywords alone.
	want := map[string]int{docs.StKeyword: 0, docs.StVector: 1, docs.StHybrid: 1, docs.StRerank: 1, docs.StRerankChat: 1}
	if got := q["paraphrase"].Ranks; !reflect.DeepEqual(got, want) {
		t.Errorf("paraphrase ranks %v, want %v", got, want)
	}
	if f := q["paraphrase"].Final; f[docs.StKeyword] != 0 || f[docs.StRerank] != 1 || f[docs.StVector] != 1 {
		t.Errorf("paraphrase final %v", f)
	}
	if got := q["words"].Ranks; got[docs.StKeyword] != 1 || got[docs.StRerank] != 1 || got[docs.StHybrid] != 1 {
		t.Errorf("words ranks %v", got)
	}
	if x := q["none"]; x.Answerable || len(x.Ranks) != 0 || x.TopVector == nil || x.TopRerank == nil || len(x.Top) == 0 {
		t.Errorf("unanswerable: %+v", x)
	}
	if x := q["paraphrase"]; len(x.Top) == 0 || !x.Top[0].Expected || x.Top[0].Source != "dealers.md" || x.Ms[docs.StRerank] < 0 {
		t.Errorf("paraphrase top: %+v", x.Top)
	}
	byKey := map[string]docs.EvalStage{}
	for _, st := range res.Stages {
		byKey[st.Key] = st
	}
	kw, rr, rc := byKey[docs.StKeyword], byKey[docs.StRerank], byKey[docs.StRerankChat]
	if kw.Ran != 2 || !reflect.DeepEqual(kw.Hit, []float64{0.5, 0.5, 0.5}) || kw.MRR != 0.5 || kw.FinalHit != 0.5 {
		t.Errorf("keyword stage: %+v", kw)
	}
	if rr.Ran != 2 || !reflect.DeepEqual(rr.Hit, []float64{1, 1, 1}) || !reflect.DeepEqual(rr.Recall, []float64{1, 1, 1}) || rr.MRR != 1 || rr.FinalRecall != 1 || rr.FinalTokens <= 0 ||
		rr.TotalMs.Max <= 0 || rr.Note != "" {
		t.Errorf("rerank stage: %+v", rr)
	}
	// The chat's row: the same here (the fake reranks in no time), and what
	// it read.
	if rc.Ran != 2 || !reflect.DeepEqual(rc.Hit, rr.Hit) || rc.Note != "within a chat's 10s the reranker read every candidate for 3 questions" ||
		len(res.Stages) != len(docs.EvalStages) || rc.Label != "Reranked (as in a chat)" {
		t.Errorf("chat's rerank stage: %+v", rc)
	}
	// No summaries in this index: the rows without them don't run, and say why.
	for _, k := range []string{docs.StKeywordNoSum, docs.StRerankNoSum} {
		if st := byKey[k]; st.Ran != 0 || st.Note != docs.EvalNoSumReason || res.Setup.WithSummary != 0 {
			t.Errorf("%s: %+v", k, st)
		}
	}
	if n := q["paraphrase"].ChatReranked; n != nil {
		t.Errorf("paraphrase: a chat's reranker read only %d", *n)
	}
	// Source level: never worse than the passage level.
	for _, st := range res.Stages {
		for i := range st.Hit {
			if st.Ran > 0 && st.SourceHit[i] < st.Hit[i] {
				t.Errorf("%s: source hit %v under %v", st.Key, st.SourceHit, st.Hit)
			}
		}
	}
	for _, x := range res.Questions {
		for k, r := range x.Ranks {
			if sr := x.SourceRanks[k]; r > 0 && (sr == 0 || sr > r) {
				t.Errorf("%s %s: source rank %d, passage rank %d", x.ID, k, sr, r)
			}
		}
	}
	if q["words"].SourceRanks[docs.StKeyword] != 1 || len(res.Notes) != 1 || res.Counts.OverBudget != 0 {
		t.Errorf("words source ranks %v, notes %q", q["words"].SourceRanks, res.Notes)
	}
	sc := res.Scores
	if sc.Vector == nil || sc.Rerank == nil || sc.Vector.Expected.N == 0 || sc.Vector.Other.N == 0 || sc.Vector.NoAnswerTop.N != 1 || len(sc.Vector.Floors) == 0 ||
		sc.Rerank.BestExpected.Max != 1 || sc.Vector.BestExpected.N != 2 {
		t.Errorf("scores: %+v %+v", sc.Vector, sc.Rerank)
	}

	// A chat's limit too short for any reranking: every question over it,
	// and the chat's row is the fused order, saying why.
	r.ds.Rag.RerankLimit = time.Nanosecond
	one := map[string]any{"questions": []map[string]any{{"question": "Where can I buy an automobile?", "source": "dealers.md"}, {"question": "What is the spinnaker number 3?", "source": "sails.md"}}}
	r.do(t, "POST", "/api/projects/"+p.ID+"/eval", one)
	st = waitEval(t, r.chatAPIRig, p.ID)
	r.ds.Rag.RerankLimit = 0
	if st.State != "done" || st.Result.Counts.OverBudget != 2 || len(st.Result.Notes) != 2 ||
		st.Result.Notes[1] != "reranking every candidate took longer than a chat allows (1ns) for 2 questions: a chat kept the fused order for 2" {
		t.Fatalf("over the chat's limit: %+v %q", st.Result.Counts, st.Result.Notes)
	}
	if c := stageOf(st.Result, docs.StRerankChat); c.Ran != 2 || c.Note != "within a chat's 1ns the reranker read none for 2 questions (it would take over 1ns): the fused order stood" ||
		st.Result.Questions[0].Ranks[docs.StRerankChat] != st.Result.Questions[0].Ranks[docs.StHybrid] || *st.Result.Questions[0].ChatReranked != 0 || st.Result.Setup.RerankBudgetMs != 0 {
		t.Errorf("chat's row: %+v, %+v", c, st.Result.Questions[0])
	}

	// Without a reranker its rows say so; the others are measured.
	rer := r.ds.Rag.Rerank
	r.ds.Rag.Rerank = nil
	r.do(t, "POST", "/api/projects/"+p.ID+"/eval", map[string]any{"questions": []map[string]any{{"question": "Where can I buy an automobile?", "source": "dealers.md"}}})
	st = waitEval(t, r.chatAPIRig, p.ID)
	r.ds.Rag.Rerank = rer
	if st.State != "done" || stageOf(st.Result, docs.StRerank).Note == "" || stageOf(st.Result, docs.StRerank).Ran != 0 || stageOf(st.Result, docs.StRerankChat).Note == "" ||
		stageOf(st.Result, docs.StRerankChat).Ran != 0 || stageOf(st.Result, docs.StHybrid).Ran != 1 || st.Result.Setup.Reranker != "" || st.Result.Scores.Rerank != nil {
		t.Errorf("without a reranker: %+v", st.Result.Stages)
	}
}

func stageOf(r *docs.EvalResult, key string) docs.EvalStage {
	for _, s := range r.Stages {
		if s.Key == key {
			return s
		}
	}
	return docs.EvalStage{}
}

func TestEvalRouteIsForAdminsAndOwners(t *testing.T) {
	rig, _ := newProjectRig(t, config.DocsConf{}, nil, 8192)
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	admin, bob, _ := withAdminAndUser(t, rig)
	code, out := admin.do("POST", "/api/projects", map[string]string{"name": "Mine"})
	var mine store.Project
	json.Unmarshal(out, &mine)
	code2, out2 := bob.do("POST", "/api/projects", map[string]string{"name": "Bob's"})
	var bobs store.Project
	json.Unmarshal(out2, &bobs)
	if code != http.StatusCreated || code2 != http.StatusCreated {
		t.Fatalf("projects: %d %s / %d %s", code, out, code2, out2)
	}
	// A user can't run one, even on their own project; the rest of the
	// project stays theirs.
	for _, m := range []string{"GET", "POST", "DELETE"} {
		if code, _ := bob.do(m, "/api/projects/"+bobs.ID+"/eval", map[string]any{"questions": []map[string]string{{"question": "q"}}}); code != http.StatusForbidden {
			t.Errorf("bob %s: %d", m, code)
		}
	}
	if code, _ := bob.do("GET", "/api/projects/"+bobs.ID, nil); code != http.StatusOK {
		t.Errorf("bob's own project: %d", code)
	}
	// An admin only on their own projects.
	if code, _ := admin.do("GET", "/api/projects/"+bobs.ID+"/eval", nil); code != http.StatusNotFound {
		t.Errorf("admin on bob's: %d", code)
	}
	if code, out := admin.do("GET", "/api/projects/"+mine.ID+"/eval", nil); code != http.StatusOK || !strings.Contains(string(out), `"none"`) {
		t.Errorf("admin on own: %d %s", code, out)
	}
	if code, out := admin.do("POST", "/api/projects/"+mine.ID+"/eval", map[string]any{"questions": []map[string]string{{"question": "q"}}}); code != http.StatusAccepted {
		t.Errorf("admin start: %d %s", code, out)
	}
	// It ends at once: nothing in the project to search.
	var st docs.EvalStatus
	fakes.WaitFor(t, 10*time.Second, "the eval", func() bool {
		_, out := admin.do("GET", "/api/projects/"+mine.ID+"/eval", nil)
		st = docs.EvalStatus{}
		json.Unmarshal(out, &st)
		return st.State != "running"
	})
	if st.State != "failed" || !strings.Contains(st.Error, "no source of this project can be searched") {
		t.Errorf("empty project: %+v", st)
	}
	if code, _ := admin.do("PUT", "/api/projects/"+mine.ID+"/eval", nil); code != http.StatusMethodNotAllowed {
		t.Errorf("PUT: %d", code)
	}
}
