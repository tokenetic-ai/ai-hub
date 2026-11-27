package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// cityDocs are sources whose passages never name their city, with file
// names that don't either.
func cityDocs() []docForm {
	page := func(sights, extra string) []byte {
		return []byte("# Guide\n\n## Getting around\n\n" + fillSentences(60, "trams") + "\n\n## Sights\n\n" + sights + " " + fillSentences(60, extra))
	}
	return []docForm{
		{name: "doc-017.md", data: page("The tile museums show five centuries of painted tiles.", "tiles")},
		{name: "doc-018.md", data: page("The museums by the water: the ship museums, the ski museums and the museums of modern art.", "ships")},
		{name: "doc-019.md", data: page("The museums of wine and the museums of football, two museums near the river.", "wine")},
	}
}

var cityRe = regexp.MustCompile(`<document title="(doc-\d+)\.md"`)

var citySummaries = map[string]string{
	"doc-017": "Lisbon is the capital of Portugal, on the Tagus. A guide to getting around and to its sights.",
	"doc-018": "Oslo is the capital of Norway, at the head of a fjord. A guide to getting around and to its sights.",
	"doc-019": "Porto is a city in the north of Portugal. A guide to getting around and to its sights.",
}

// readFakeLog is what the fake server logged, one request a line.
func readFakeLog(t *testing.T, path string) []map[string]any {
	t.Helper()
	b, _ := os.ReadFile(path)
	var out []map[string]any
	for _, line := range bytes.Split(b, []byte("\n")) {
		var m map[string]any
		if json.Unmarshal(line, &m) == nil {
			out = append(out, m)
		}
	}
	return out
}

func TestSummaryFindsASourceWhoseChunksDontNameIt(t *testing.T) {
	fastSummaries(t)
	var mu sync.Mutex
	gate := make(chan struct{})
	logs := t.TempDir()
	embLog, rrLog := filepath.Join(logs, "embed.jsonl"), filepath.Join(logs, "rerank.jsonl")
	r := newSearchRigSum(t, config.DocsConf{Reranker: "test-rerank", EmbedderArgs: []string{"--fake-log", embLog}, RerankerArgs: []string{"--fake-log", rrLog}}, 1024,
		func(w http.ResponseWriter, req *http.Request, body map[string]any) {
			mu.Lock()
			g := gate
			mu.Unlock()
			select {
			case <-g:
			case <-req.Context().Done():
				return
			}
			prompt := body["messages"].([]any)[0].(map[string]any)["content"].(string)
			m := cityRe.FindStringSubmatch(prompt)
			if m == nil {
				http.Error(w, "no title", http.StatusBadRequest)
				return
			}
			summaryAnswer(w, citySummaries[m[1]], "What is there?", "How do I get around?", "Which museums are there?")
		})
	p := r.mkProject(t, "Cities")
	var ids []string
	for _, f := range cityDocs() {
		ids = append(ids, r.addDoc(t, p.ID, f).ID)
	}
	lisbon := ids[0]
	r.waitIndexed(t, p.ID, ids...)
	waitEmbedded(t, r.ds)
	scope, names := r.scope(t, p.ID)
	ctx := context.Background()
	const q = "Which museums are in Lisbon?"
	search := func(skip rag.RetrieveSkip) ([]rag.Passage, rag.SearchInfo) {
		t.Helper()
		ps, info, err := r.ds.Rag.Retrieve(ctx, rag.RetrieveReq{Query: q, Scope: scope, Budget: 1000, Names: names, Best: 1, Near: -1, Skip: skip})
		if err != nil || len(ps) != 1 {
			t.Fatalf("search: %+v %v", ps, err)
		}
		return ps, info
	}
	// Nothing names Lisbon: another city's museums come first.
	if ps, info := search(rag.RetrieveSkip{}); ps[0].DocID == lisbon || !info.Vector || !info.Rerank {
		t.Fatalf("before the summaries: %s first, %+v", names[ps[0].DocID], info)
	}

	// The summaries land: each source is indexed again with its own, and
	// the Lisbon page is found.
	mu.Lock()
	close(gate)
	mu.Unlock()
	fakes.WaitFor(t, 10*time.Second, "the summaries", func() bool {
		for _, id := range ids {
			if r.docNow(t, p.ID, id).Summary == "" {
				return false
			}
		}
		return true
	})
	found := func(word string) bool {
		hits, _ := r.ds.Rag.Keyword([]string{word}, scope, 10, true)
		return len(hits) > 0
	}
	fakes.WaitFor(t, 10*time.Second, "the sources indexed with their summaries", func() bool { return found("lisbon") && found("oslo") && found("porto") })
	r.waitIndexed(t, p.ID, ids...)
	waitEmbedded(t, r.ds)
	ps, info := search(rag.RetrieveSkip{})
	if ps[0].DocID != lisbon || !info.Vector || !info.Rerank || !strings.Contains(ps[0].Text, "tile museums") || strings.Contains(ps[0].Text, "capital of Portugal") {
		t.Fatalf("with the summaries: %s first (%q), %+v", names[ps[0].DocID], ps[0].Text, info)
	}
	// Without them in keyword search and the reranker, it isn't.
	if ps, _ := search(rag.RetrieveSkip{Context: true, Vector: true}); ps[0].DocID == lisbon {
		t.Error("found first without the summaries")
	}
	// The embedder and the reranker read the summary with the passage.
	sawEmbed, sawRerank := false, false
	for _, l := range readFakeLog(t, embLog) {
		in, _ := l["embed"].([]any)
		for _, x := range in {
			s, _ := x.(string)
			sawEmbed = sawEmbed || strings.Contains(s, "Lisbon is the capital") && strings.Contains(s, "doc-017")
		}
	}
	for _, l := range readFakeLog(t, rrLog) {
		in, _ := l["texts"].([]any)
		for _, x := range in {
			s, _ := x.(string)
			sawRerank = sawRerank || strings.HasPrefix(s, "doc-017") && strings.Contains(s, "\n\nLisbon is the capital of Portugal, on the Tagus.") && strings.Contains(s, "museums")
		}
	}
	if !sawEmbed || !sawRerank {
		t.Errorf("the summary reached the embedder %v, the reranker %v", sawEmbed, sawRerank)
	}

	// The reranker's time counts what it reads, the summary too.
	hits, _ := r.ds.Rag.Keyword(rag.RagTerms(q), scope, 4, true)
	var eta [2]time.Duration
	for i, withCtx := range []bool{true, false} {
		r.dm.Rerank.Mu.Lock()
		r.dm.Rerank.Rate = 100
		r.dm.Rerank.Mu.Unlock()
		hs := append([]rag.RagHit(nil), hits...)
		for j := range hs {
			hs[j].Head = rag.DocTitle(names[hs[j].DocID])
			if !withCtx {
				hs[j].Chunk.Ctx = ""
			}
		}
		if _, _, err := r.dm.Rerank.Rerank(ctx, q, hs, func(_ int, e time.Duration) { eta[i] = e }); err != nil {
			t.Fatal(err)
		}
	}
	extra := 0
	for _, h := range hits {
		extra += rag.EstimateTokens(h.Chunk.Ctx)
	}
	if want := time.Duration(float64(extra) / 100 * float64(time.Second)); extra == 0 || eta[0]-eta[1] < want*9/10 {
		t.Errorf("rerank time with the summaries %s, without %s: want %s more", eta[0], eta[1], want)
	}
	r.dm.Rerank.Mu.Lock()
	r.dm.Rerank.Rate = 0
	r.dm.Rerank.Mu.Unlock()

	// The eval shows the search with and without them.
	resp, b := r.do(t, "POST", "/api/projects/"+p.ID+"/eval", map[string]any{"questions": []map[string]any{{"question": q, "source": "doc-017.md", "quote": "tile museums"}}})
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("eval: %d %s", resp.StatusCode, b)
	}
	st := waitEval(t, r.chatAPIRig, p.ID)
	if st.State != "done" {
		t.Fatalf("eval: %+v", st)
	}
	res := st.Result
	stage := map[string]docs.EvalStage{}
	for _, s := range res.Stages {
		stage[s.Key] = s
	}
	if !res.Setup.Summaries || res.Setup.WithSummary != res.Setup.Chunks || res.Setup.VectorsWithSummary != res.Setup.Chunks || res.Setup.Renewing != 0 {
		t.Errorf("setup: %+v", res.Setup)
	}
	if stage[docs.StRerank].Hit[0] != 1 || stage[docs.StRerankNoSum].Ran != 1 || stage[docs.StKeywordNoSum].Ran != 1 || stage[docs.StKeywordNoSum].Hit[0] != 0 ||
		!strings.Contains(stage[docs.StRerankNoSum].Note, "vectors made with them") {
		t.Errorf("stages: %+v", res.Stages)
	}
	if _, ok := res.Questions[0].Ranks[docs.StRerankNoSum]; !ok {
		t.Errorf("question ranks: %+v", res.Questions[0].Ranks)
	}

	// A project chat: the passage reaches the model, the summary doesn't.
	_, b = r.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	if resp, b := r.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": q}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	r.waitReply(t, c.ID)
	r.mu.Lock()
	var sent string
	for _, body := range r.bodies {
		if body["stream"] == true {
			b, _ := json.Marshal(body["messages"])
			sent = string(b)
		}
	}
	r.mu.Unlock()
	if !strings.Contains(sent, "tile museums") || strings.Contains(sent, "capital of") {
		t.Errorf("what the model got: %s", sent)
	}

	// Summaries off: the sources are indexed again without them.
	if resp, b := r.do(t, "PATCH", "/api/projects/"+p.ID, map[string]any{"summaries": false}); resp.StatusCode != http.StatusOK {
		t.Fatalf("off: %d %s", resp.StatusCode, b)
	}
	fakes.WaitFor(t, 10*time.Second, "the summaries out of the index", func() bool { return !found("lisbon") && !found("oslo") && !found("porto") })
	r.waitIndexed(t, p.ID, ids...)
	waitEmbedded(t, r.ds)
	if ps, _ := search(rag.RetrieveSkip{}); ps[0].DocID == lisbon {
		t.Error("found first with the summaries off")
	}
	var withCtx int
	r.ds.Rag.Db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE ctx != ''`).Scan(&withCtx)
	if withCtx != 0 {
		t.Errorf("%d chunks still have a context", withCtx)
	}
}
