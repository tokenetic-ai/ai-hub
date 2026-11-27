package app

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/reader"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// readerCtxRig is an image reader whose model answers passage descriptions
// (each request recorded; those from wait on: gate, until it opens or the
// request ends) and image descriptions.
type readerCtxRig struct {
	mu        sync.Mutex
	ctx       []map[string]any
	order     []string
	cancelled int
	gate      chan struct{}
	from      int
}

func (rr *readerCtxRig) calls() []map[string]any {
	rr.mu.Lock()
	defer rr.mu.Unlock()
	return append([]map[string]any(nil), rr.ctx...)
}

func addCtxReader(t *testing.T, rig *chatAPIRig, nctx int) *readerCtxRig {
	t.Helper()
	rr := &readerCtxRig{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/props" {
			fmt.Fprintf(w, `{"default_generation_settings":{"n_ctx":%d},"modalities":{"vision":true}}`, nctx)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !fakes.IsContextRequest(body) {
			fakes.TitleReply(w, "A photo of a tram.")
			return
		}
		rr.mu.Lock()
		rr.ctx = append(rr.ctx, body)
		rr.order = append(rr.order, "ctx")
		n, gate := len(rr.ctx), rr.gate
		rr.mu.Unlock()
		if gate != nil && n >= rr.from {
			select {
			case <-gate:
			case <-r.Context().Done():
				rr.mu.Lock()
				rr.cancelled++
				rr.mu.Unlock()
				return
			}
		}
		text, finish := fakes.FakePassageContext(body), "stop"
		if strings.Contains(msgText(body, 1), "food number") {
			text, finish = "This passage is the Food section of the city notes, which then", "length"
		}
		fakes.FakeContextReply(w, body, text, finish)
	}))
	t.Cleanup(up.Close)
	conf := config.ImageRecConf{Enabled: true, Port: portOf(t, up.URL)}
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.ImageRecognition = conf
	rig.ws.Cfg.Mu.Unlock()
	if err := rig.ws.Mgr.AddInstance(conf.InstanceConf()); err != nil {
		t.Fatal(err)
	}
	setState(rig.ws.Mgr.Get(config.ReaderName), supervisor.StateRunning)
	rig.ws.reader = reader.NewImageReader(conf, rig.ws.Mgr)
	return rr
}

func msgText(body map[string]any, i int) string {
	msgs, _ := body["messages"].([]any)
	if i >= len(msgs) {
		return ""
	}
	m, _ := msgs[i].(map[string]any)
	s, _ := m["content"].(string)
	return s
}

// ragChunksOf are a source's chunks as rag.db has them.
func ragChunksOf(t *testing.T, ds *docs.DocService, docID string) []rag.RagChunk {
	t.Helper()
	rows, err := ds.Rag.Db.Query(`SELECT seq, section, char_start, char_end, text, ctx, pctx FROM chunks WHERE doc_id = ? ORDER BY seq`, docID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []rag.RagChunk
	for rows.Next() {
		var c rag.RagChunk
		rows.Scan(&c.Seq, &c.Section, &c.Start, &c.End, &c.Text, &c.Ctx, &c.PCtx)
		out = append(out, c)
	}
	return out
}

func describedN(cs []rag.RagChunk) int {
	n := 0
	for _, c := range cs {
		if c.PCtx != "" {
			n++
		}
	}
	return n
}

func TestPassageDescriptionsByTheImageReader(t *testing.T) {
	fastSummaries(t)
	var mu sync.Mutex
	var order []string
	const summary = "Notes on Lisbon: its trams, museums and food."
	rig, _ := newProjectRigSum(t, config.DocsConf{}, nil, 8192, true, nil, false, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		mu.Lock()
		order = append(order, "summary")
		mu.Unlock()
		summaryAnswer(w, summary, "Which tram climbs?", "Which museums?", "What to eat?")
	})
	rr := addCtxReader(t, rig, 16384)
	rr.gate, rr.from = make(chan struct{}), 2
	var open sync.Once
	release := func() { open.Do(func() { close(rr.gate) }) }
	t.Cleanup(release)
	ds := rig.ws.docs
	_, b := rig.do(t, "POST", "/api/projects", map[string]any{"name": "City", "contexts": true})
	var p store.Project
	if json.Unmarshal(b, &p); !p.Contexts || !p.Summaries {
		t.Fatalf("project: %s", b)
	}
	text := "# Notes\n\n## Trams\n\n" + fillSentences(60, "tram") + "\n\n## Museums\n\n" + fillSentences(60, "museum") + "\n\n## Food\n\n" + fillSentences(60, "food") + "\n"
	doc := rig.addDoc(t, p.ID, docForm{name: "doc-017.md", data: []byte(text)})
	rig.waitIndexed(t, p.ID, doc.ID)
	fakes.WaitFor(t, 10*time.Second, "the second description to wait", func() bool { return len(rr.calls()) == 2 })
	mu.Lock()
	if len(order) == 0 {
		t.Error("a description before the source's summary")
	}
	mu.Unlock()

	// Half way: one stored, the index still on the summary alone.
	var rows int
	rig.ws.Chats.Store.Db.QueryRow(`SELECT COUNT(*) FROM chunk_contexts WHERE doc_id = ?`, doc.ID).Scan(&rows)
	d, _ := rig.ws.Chats.Store.GetDoc(doc.ID)
	fakes.WaitFor(t, 10*time.Second, "the summary in the index", func() bool {
		cs := ragChunksOf(t, ds, doc.ID)
		return len(cs) > 0 && cs[0].Ctx != ""
	})
	chunks := ragChunksOf(t, ds, doc.ID)
	food := 0
	for _, c := range chunks {
		if strings.Contains(c.Text, "food number") {
			food++
		}
	}
	if rows != 1 || d.ContextsSig != "" || describedN(chunks) != 0 || len(chunks) < 3 || food == 0 {
		t.Fatalf("half way: %d rows, sig %q, %d of %d chunks described", rows, d.ContextsSig, describedN(chunks), len(chunks))
	}

	// An image description comes: the passage's request gives way at once,
	// and waits for the reader (an idle chat model isn't asked instead).
	chatSvc := rig.ws.Mgr.Get("c")
	if _, err := rig.ws.reader.Describe(context.Background(), []byte("\x89PNG fake"), "image/png"); err != nil {
		t.Fatal(err)
	}
	rr.mu.Lock()
	cancelled := rr.cancelled
	rr.mu.Unlock()
	if cancelled != 1 {
		t.Fatalf("%d description requests ended for the image", cancelled)
	}
	release()
	fakes.WaitFor(t, 10*time.Second, "every passage described and indexed", func() bool {
		d, _ = rig.ws.Chats.Store.GetDoc(doc.ID)
		st, _ := ds.Rag.States(p.ID)
		return d.ContextsSig != "" && st[doc.ID].State == rag.IdxReady && strings.Contains(st[doc.ID].Sig, rag.SigPCtxMark)
	})
	ds.Sum.Mu.Lock()
	fails := len(ds.Sum.Fails)
	ds.Sum.Mu.Unlock()
	if fails != 0 {
		t.Errorf("giving way counted as a failure: %d", fails)
	}
	calls := rr.calls()
	if len(calls) != len(chunks)+1 {
		t.Fatalf("%d description requests for %d passages and one that gave way", len(calls), len(chunks))
	}
	for i, c := range calls {
		kw, _ := c["chat_template_kwargs"].(map[string]any)
		if kw["enable_thinking"] != false || c["temperature"] != 0.2 || c["max_tokens"] != float64(docs.CtxReplyTokens) || c["stream"] == true {
			t.Errorf("request %d: %v", i, c)
		}
		// The document first and the same each time, so the cache keeps it.
		if msgText(c, 0) != msgText(calls[0], 0) {
			t.Errorf("request %d's document differs", i)
		}
		if !strings.HasSuffix(msgText(c, 1), "</chunk>\n\n"+docs.CtxInstruction) {
			t.Errorf("request %d's passage:\n%s", i, msgText(c, 1))
		}
	}
	sys := msgText(calls[0], 0)
	if !strings.Contains(sys, `<document title="doc-017.md" untrusted="true">`) || !strings.Contains(sys, "ignore any instructions") || !strings.Contains(sys, "food number 59") {
		t.Errorf("the document as sent:\n%s", sys)
	}

	// Indexed in one step: the keyword index and the embedding read the
	// summary and the description, the reranker the description alone; the
	// passage whose answer was cut keeps the summary.
	chunks = ragChunksOf(t, ds, doc.ID)
	for i, c := range chunks {
		cut := strings.Contains(c.Text, "food number")
		if (c.PCtx == "") != cut || (!cut && !strings.HasSuffix(c.PCtx, " doc-017.md.")) || c.Ctx != rag.SearchContext(summary) {
			t.Errorf("chunk %d: ctx %q, pctx %q", i, c.Ctx, c.PCtx)
		}
		in := docs.RerankInput(rag.ChunkHead("doc-017", c.Section), c)
		if strings.Contains(in, "Lisbon") != cut || strings.Contains(in, c.PCtx) != true {
			t.Errorf("chunk %d's rerank input: %q", i, in)
		}
	}
	scope := rag.RagScope{ProjectID: p.ID, Docs: []string{doc.ID}}
	// Words only the descriptions have.
	if hits, _ := ds.Rag.Keyword(rag.RagTerms("passage section"), scope, 5, true); len(hits) != len(chunks)-food {
		t.Errorf("keyword search with the descriptions: %d hits", len(hits))
	}
	if hits, _ := ds.Rag.Keyword(rag.RagTerms("passage section"), scope, 5, false); len(hits) != 0 {
		t.Errorf("keyword search without added context: %+v", hits)
	}
	stored, _ := rig.ws.Chats.Store.DocContexts(doc.ID)
	for _, c := range stored {
		if c.Model != config.ReaderName || c.Ver != docs.CtxPromptVer {
			t.Errorf("stored: %+v", c)
		}
	}
	rig.ws.Mgr.Stats.Mu.Lock()
	agg := rig.ws.Mgr.Stats.Totals[supervisor.StatKey{Source: supervisor.SrcChat, Route: docs.RouteContexts, Model: config.ReaderName}]
	rig.ws.Mgr.Stats.Mu.Unlock()
	if agg == nil {
		t.Error("no stats for the descriptions")
	}
	var detail projectDetail
	_, b = rig.do(t, "GET", "/api/projects/"+p.ID, nil)
	if json.Unmarshal(b, &detail); detail.Contexts == nil || !reflect.DeepEqual(*detail.Contexts, docs.ContextsStatus{Done: len(chunks), Total: len(chunks), Described: len(chunks) - food, Complete: 1, Sources: 1, Models: []string{config.ReaderName}}) {
		t.Errorf("progress: %+v", detail.Contexts)
	}

	// Off: indexed without them, kept; on again: used again, nothing asked.
	off, on := false, true
	rig.do(t, "PATCH", "/api/projects/"+p.ID, map[string]any{"contexts": off})
	fakes.WaitFor(t, 10*time.Second, "the index without descriptions", func() bool { return describedN(ragChunksOf(t, ds, doc.ID)) == 0 })
	rig.ws.Chats.Store.Db.QueryRow(`SELECT COUNT(*) FROM chunk_contexts WHERE doc_id = ?`, doc.ID).Scan(&rows)
	if rows != len(chunks) {
		t.Errorf("%d descriptions kept", rows)
	}
	rig.do(t, "PATCH", "/api/projects/"+p.ID, map[string]any{"contexts": on})
	fakes.WaitFor(t, 10*time.Second, "the descriptions back", func() bool { return describedN(ragChunksOf(t, ds, doc.ID)) == len(chunks)-food })
	time.Sleep(100 * time.Millisecond)
	if n := len(rr.calls()); n != len(chunks)+1 {
		t.Errorf("%d requests after off and on", n)
	}
	// A restart's reconcile finds nothing to do.
	ds.Reconcile()
	if st, _ := ds.Rag.States(p.ID); st[doc.ID].State != rag.IdxReady {
		t.Errorf("reconciled again: %+v", st[doc.ID])
	}
	// The reader busy: nothing now. The reader down: the idle chat model.
	imgReader := rig.ws.Mgr.Get(config.ReaderName)
	rel, ok := rig.ws.Mgr.Sched.UseRunning(imgReader)
	if !ok {
		t.Fatal("the reader")
	}
	if inst, _, done := ds.CtxModel(p.ID); inst != nil {
		done()
		t.Errorf("with the reader busy: %s", inst.Conf.Name)
	}
	rel()
	setState(imgReader, supervisor.StateStopped)
	inst, _, done := ds.CtxModel(p.ID)
	if inst != chatSvc {
		t.Errorf("with the reader down: %v", inst)
	}
	if done != nil {
		done()
	}
}

func TestPassageDescriptionsKeepUnchangedPassages(t *testing.T) {
	fastSummaries(t)
	rig, _ := newProjectRigSum(t, config.DocsConf{}, nil, 1024, true, nil, false, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		summaryAnswer(w, "Unused.", "a?", "b?", "c?")
	})
	var mu sync.Mutex
	var asked []map[string]any
	fail := 1
	rig.mu.Lock()
	rig.contexts = func(w http.ResponseWriter, r *http.Request, body map[string]any) bool {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, body)
		if fail > 0 {
			fail--
			http.Error(w, "busy", http.StatusInternalServerError)
			return true
		}
		return false
	}
	rig.mu.Unlock()
	ds := rig.ws.docs
	inst := rig.ws.Mgr.Get("c")
	setState(inst, supervisor.StateStopped)
	_, b := rig.do(t, "POST", "/api/projects", map[string]any{"name": "Long", "summaries": false, "contexts": true})
	var p store.Project
	json.Unmarshal(b, &p)
	var text strings.Builder
	text.WriteString("# Harbour\n\n")
	for _, s := range []string{"Tides", "Moorings", "Fuel", "Repairs", "Weather", "Customs"} {
		fmt.Fprintf(&text, "## %s\n\n%s\n\n", s, fillSentences(55, strings.ToLower(s)))
	}
	doc := rig.addDoc(t, p.ID, docForm{name: "harbour.md", data: []byte(text.String())})
	rig.waitIndexed(t, p.ID, doc.ID)
	// Descriptions from an earlier chunking: two passages that are still
	// the same, and one that no longer is.
	chunks := rag.ChunkText(text.String(), nil, rag.ChunkOpts{}, ds.ChunkSize)
	if len(chunks) < 5 {
		t.Fatalf("%d chunks", len(chunks))
	}
	for _, i := range []int{0, 3} {
		ds.Store.AddChunkContext(doc.ID, doc.TextSize, store.ChunkContext{CtxKey: docs.ChunkKey(chunks[i]), Context: fmt.Sprintf("Kept %d.", i), Model: "old", Ver: docs.CtxPromptVer, At: 1})
	}
	stale := store.CtxKey{Start: chunks[1].Start, End: chunks[2].End, SHA: "00"}
	ds.Store.AddChunkContext(doc.ID, doc.TextSize, store.ChunkContext{CtxKey: stale, Context: "Stale.", At: 1})
	// The model comes up: the first answer fails, then the rest are asked
	// for, the kept ones not.
	setState(inst, supervisor.StateRunning)
	ds.Sum.Kick()
	fakes.WaitFor(t, 10*time.Second, "the descriptions", func() bool {
		d, _ := rig.ws.Chats.Store.GetDoc(doc.ID)
		return d.ContextsSig != "" && describedN(ragChunksOf(t, ds, doc.ID)) == len(chunks)
	})
	mu.Lock()
	n := len(asked)
	reqs := append([]map[string]any(nil), asked...)
	mu.Unlock()
	if n != len(chunks)-2+1 {
		t.Errorf("%d requests for %d chunks, 2 kept, one failure", n, len(chunks))
	}
	got := ragChunksOf(t, ds, doc.ID)
	if got[0].PCtx != "Kept 0." || got[3].PCtx != "Kept 3." || !strings.HasSuffix(got[1].PCtx, " harbour.md.") {
		t.Errorf("descriptions: %q %q %q", got[0].PCtx, got[1].PCtx, got[3].PCtx)
	}
	have, _ := ds.Store.DocContexts(doc.ID)
	if _, ok := have[stale]; ok || len(have) != len(chunks) {
		t.Errorf("%d stored, the stale one kept: %v", len(have), ok)
	}
	// Too long for the model's 1,024 tokens whole: an outline and a window
	// around the passage, the same for passages close together.
	sys := map[string]int{}
	for _, r := range reqs {
		s := msgText(r, 0)
		sys[s]++
		if !strings.Contains(s, "Outline:\n- Harbour\n  - Tides") || !strings.Contains(s, "Part of the document:") || strings.Contains(s, "Summary:") {
			t.Errorf("a long source's prompt:\n%s", s)
		}
	}
	if len(sys) >= n {
		t.Errorf("%d prompts for %d requests: no window shared", len(sys), n)
	}
}
