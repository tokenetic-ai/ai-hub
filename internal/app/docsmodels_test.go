package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/chat"
	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func TestRerankSendsWhatFitsItsTime(t *testing.T) {
	r := newSearchRig(t, config.DocsConf{Reranker: "test-rerank"}, 8192)
	rc := r.dm.Rerank
	const q = "spinnaker canvas"
	text := "the jib and the main went up together on the long reach home"
	hits := make([]rag.RagHit, 10)
	for i := range hits {
		hits[i] = rag.RagHit{ID: int64(i), DocID: fmt.Sprint("d", i), Chunk: rag.RagChunk{Text: text, Tokens: 20}}
	}
	hits[7].Chunk.Text = "spinnaker canvas " + text
	tok := float64(rag.EstimateTokens(q) + rag.EstimateTokens(text))
	plan := func(rate float64, changed time.Time) {
		rc.Mu.Lock()
		rc.Rate, rc.Changed = rate, changed
		rc.Mu.Unlock()
	}
	// The preset's rate before any request: here everything fits.
	if rc.Rate != config.QwenRerankTokPerSec || rc.LastOK != 0 {
		t.Fatalf("start: %+v", rc)
	}
	// A rate that fits five in the time left: only those go, the rest keep
	// their order after them, and sending hears it first.
	plan(5.5*tok/(0.9*5), time.Now())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var sent int
	var eta time.Duration
	got, n, err := rc.Rerank(ctx, q, hits, func(k int, d time.Duration) { sent, eta = k, d })
	if err != nil || n != 5 || sent != 5 || eta < 4*time.Second || eta > 5*time.Second || len(got) != 10 {
		t.Fatalf("partial: n %d, sent %d, eta %s, %v", n, sent, eta, err)
	}
	for i, h := range got[5:] {
		if h.ID != int64(5+i) {
			t.Errorf("the rest out of order: %+v", got[5:])
		}
	}
	if got[0].ID == 7 {
		t.Error("a candidate past the five was reranked")
	}
	rc.Mu.Lock()
	learned := rc.LastOK
	rc.Mu.Unlock()
	if learned <= 0 {
		t.Error("nothing learned")
	}
	// Too slow for even rerankMin: skipped, until rerankRetry has passed,
	// then the preset's rate is tried again.
	plan(1, time.Now())
	if _, _, err := rc.Rerank(ctx, q, hits, nil); !errors.Is(err, rag.ErrRerankSlow) {
		t.Fatalf("slow: %v", err)
	}
	plan(1, time.Now().Add(-docs.RerankRetry-time.Second))
	if got, n, err := rc.Rerank(ctx, q, hits, nil); err != nil || n != 10 || got[0].ID != 7 {
		t.Fatalf("retried: %d %v", n, err)
	}
	// In a search: the note says only the first ones were reranked.
	p := r.mkProject(t, "Sea")
	var ids []string
	for _, f := range tideDocs(150) {
		ids = append(ids, r.addDoc(t, p.ID, f).ID)
	}
	r.waitIndexed(t, p.ID, ids...)
	waitEmbedded(t, r.ds)
	scope, names := r.scope(t, p.ID)
	tr := &rag.RetrieveTrace{}
	var steps []rag.SearchStep
	if _, _, err := r.ds.Rag.Retrieve(context.Background(), rag.RetrieveReq{Query: "perigee spinnaker", Scope: scope, Budget: 1500, Names: names, Trace: tr,
		Progress: func(s rag.SearchStep) { steps = append(steps, s) }}); err != nil {
		t.Fatal(err)
	}
	if len(tr.Reranked) != tr.RerankTop || tr.RerankTop < 8 || len(steps) != 2 || steps[0].Stage != rag.SearchSearching || steps[1].Stage != rag.SearchRanking || steps[1].Count != tr.RerankTop {
		t.Fatalf("all reranked: %d of %d, steps %+v", len(tr.Reranked), tr.RerankTop, steps)
	}
	var total float64
	qt := rag.EstimateTokens("perigee spinnaker")
	for _, h := range tr.Fused[:tr.RerankTop] {
		h.Head = rag.ChunkHead(rag.DocTitle(names[h.DocID]), h.Chunk.Section)
		total += float64(qt + rag.EstimateTokens(rag.CutTokens(docs.RerankInput(h.Head, h.Chunk), rc.Preset.MaxTokens-qt)))
	}
	r.ds.Rag.RerankLimit = 5 * time.Second
	defer func() { r.ds.Rag.RerankLimit = 0 }()
	plan(total*0.55/(0.9*5), time.Now())
	tr = &rag.RetrieveTrace{}
	_, info, err := r.ds.Rag.Retrieve(context.Background(), rag.RetrieveReq{Query: "perigee spinnaker", Scope: scope, Budget: 1500, Names: names, Trace: tr})
	want := fmt.Sprintf("only the first %d of %d: all would take over 5s", len(tr.Reranked), tr.RerankTop)
	if err != nil || !info.Rerank || len(tr.Reranked) < docs.RerankMin || len(tr.Reranked) >= tr.RerankTop || !strings.Contains(info.Text(), want) {
		t.Fatalf("partial in a search: %d of %d, %q %v", len(tr.Reranked), tr.RerankTop, info.Text(), err)
	}
}

func TestDocModelsCantBeEditedAndCantChat(t *testing.T) {
	ws, _ := newTestServerWith(t, func(c *config.Config) { c.Docs = config.DocsConf{Enabled: true, Embedder: "qwen3-embedding-0.6b"} })
	for _, m := range []string{http.MethodPut, http.MethodDelete} {
		rr := httptest.NewRecorder()
		ws.ServeHTTP(rr, httptest.NewRequest(m, "/api/config/instances/"+config.DocEmbedderName, strings.NewReader(`{"name":"doc-embedder","model":"/m.gguf","port":9130,"gpu_ids":[0]}`)))
		if rr.Code != http.StatusConflict || !strings.Contains(rr.Body.String(), "Add-ons, Documents") {
			t.Errorf("%s: %d %s", m, rr.Code, rr.Body)
		}
	}
	cs := chat.NewChatService(nil, ws.Mgr)
	if _, err := cs.UsableInstance(config.DocEmbedderName); err == nil || !strings.Contains(err.Error(), "can't chat") {
		t.Errorf("chat with the embedder: %v", err)
	}
}

// docTestPresets registers small Docs presets (test-embed with 64 numbers,
// test-embed-b with 48, test-rerank), their files in a fresh HF cache or
// with serve only on a fake HuggingFace.
func docTestPresets(t *testing.T, serve bool) *atomic.Int32 {
	t.Helper()
	t.Setenv("HF_HUB_CACHE", t.TempDir())
	files := map[string][]byte{}
	var hits atomic.Int32
	if serve {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, ok := files[strings.TrimPrefix(r.URL.Path, "/")]
			if !ok {
				http.NotFound(w, r)
				return
			}
			hits.Add(1)
			w.Write(b)
		}))
		t.Cleanup(srv.Close)
		old := hfcache.HfResolveBase
		hfcache.HfResolveBase = srv.URL
		t.Cleanup(func() { hfcache.HfResolveBase = old })
	}
	add := func(key string, p config.DocModelPreset) {
		body := []byte("GGUF " + key)
		p.File = config.ImageFile{Repo: "test/" + key, Rev: strings.Repeat("a", 40), Path: key + ".gguf", Size: int64(len(body)), SHA256: sha(body)}
		p.Ref = p.File.Repo + ":Q8_0"
		files[p.File.Repo+"/resolve/"+p.File.Rev+"/"+p.File.Path] = body
		if !serve {
			dir := p.File.SnapshotDir(p.File.Rev)
			os.MkdirAll(dir, 0o755)
			os.WriteFile(filepath.Join(dir, p.File.Path), body, 0o644)
		}
		config.DocModelPresets[key] = p
		t.Cleanup(func() { delete(config.DocModelPresets, key) })
	}
	emb := config.DocModelPresets["qwen3-embedding-0.6b"]
	emb.Dims = 64
	add("test-embed", emb)
	emb.Dims = 48
	add("test-embed-b", emb)
	add("test-rerank", config.DocModelPresets["qwen3-reranker-0.6b"])
	old := supervisor.StartingPollInterval
	supervisor.StartingPollInterval = 20 * time.Millisecond
	t.Cleanup(func() { supervisor.StartingPollInterval = old })
	oldPoll, oldBack := rag.EmbedReadyPoll, rag.EmbedBackoff
	rag.EmbedReadyPoll, rag.EmbedBackoff = 50*time.Millisecond, []time.Duration{50 * time.Millisecond, 100 * time.Millisecond}
	t.Cleanup(func() { rag.EmbedReadyPoll, rag.EmbedBackoff = oldPoll, oldBack })
	return &hits
}

const fakeSynonyms = "buy=purchase,automobile=car,vehicle=car"

// searchRig is a project rig whose Docs models are the fake server's:
// touching down (downRerank) makes the embedder (reranker) answer 503.
type searchRig struct {
	*chatAPIRig
	ds               *docs.DocService
	dm               *docs.DocModels
	down, downRerank string
	conf             config.DocsConf
}

func newSearchRig(t *testing.T, conf config.DocsConf, nctx int) *searchRig {
	t.Helper()
	return newSearchRigSum(t, conf, nctx, nil)
}

// newSearchRigSum is newSearchRig whose sources get summaries from summary
// (newProjectRigSum).
func newSearchRigSum(t *testing.T, conf config.DocsConf, nctx int, summary func(w http.ResponseWriter, r *http.Request, body map[string]any)) *searchRig {
	t.Helper()
	docTestPresets(t, false)
	dir := t.TempDir()
	r := &searchRig{down: filepath.Join(dir, "down"), downRerank: filepath.Join(dir, "down-rerank")}
	conf.Enabled = true
	if conf.Embedder == "" {
		conf.Embedder = "test-embed"
	}
	conf.EmbedderPort = fakes.FreePort(t)
	conf.EmbedderArgs = append([]string{"--fake-embed", strconv.Itoa(config.DocModelPresets[conf.Embedder].Dims), "--fake-down", r.down, "--fake-synonyms", fakeSynonyms}, conf.EmbedderArgs...)
	if conf.Reranker != "" {
		conf.RerankerPort = fakes.FreePort(t)
		conf.RerankerArgs = append([]string{"--fake-rerank", "--fake-down", r.downRerank, "--fake-synonyms", fakeSynonyms}, conf.RerankerArgs...)
	}
	r.conf = conf
	rig, _ := newProjectRigSum(t, conf, nil, nctx, true, func(c *config.Config) { c.ServerBin = fakes.FakeServerBin(t); c.Docs = conf }, true, summary)
	r.chatAPIRig, r.ds, r.dm = rig, rig.ws.docs, rig.ws.docModels
	for _, e := range r.dm.Models {
		inst := rig.ws.Mgr.Get(e.Name)
		fakes.WaitFor(t, 20*time.Second, e.Name+" running", func() bool { return inst.State() == supervisor.StateRunning })
	}
	return r
}

func (r *searchRig) index(t *testing.T) rag.RagStats {
	t.Helper()
	st, err := r.ds.Rag.Stats()
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// waitEmbedded waits until every chunk of ds's index has its vector of its
// current input.
func waitEmbedded(t *testing.T, ds *docs.DocService) rag.RagStats {
	t.Helper()
	var st rag.RagStats
	fakes.WaitFor(t, 20*time.Second, "every chunk embedded", func() bool {
		st, _ = ds.Rag.Stats()
		return st.Queued == 0 && st.Chunks > 0 && st.Waiting == 0 && st.Renewing == 0 && st.Embedded+st.Skipped == st.Chunks
	})
	return st
}

func (r *searchRig) scope(t *testing.T, project string) (rag.RagScope, map[string]string) {
	t.Helper()
	docSvc, err := r.ds.Store.ProjectDocs(project)
	if err != nil {
		t.Fatal(err)
	}
	s := rag.RagScope{ProjectID: project}
	names := map[string]string{}
	for _, d := range docSvc {
		if d.Checked {
			s.Docs = append(s.Docs, d.ID)
			names[d.ID] = d.Name
		} else {
			s.Others = append(s.Others, d.ID)
		}
	}
	return s, names
}

func TestEmbedQueueEndToEnd(t *testing.T) {
	r := newSearchRig(t, config.DocsConf{}, 8192)
	p := r.mkProject(t, "Sea")
	var ids []string
	for _, f := range tideDocs(30) {
		ids = append(ids, r.addDoc(t, p.ID, f).ID)
	}
	r.waitIndexed(t, p.ID, ids...)
	st := waitEmbedded(t, r.ds)
	model := config.DocModelPresets["test-embed"].ModelID("test-embed")
	var n, bad int
	r.ds.Rag.Db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(model != ? OR length(vec) != 256), 0) FROM vectors`, model).Scan(&n, &bad)
	if n != st.Chunks || bad != 0 || st.Embedded != st.Chunks {
		t.Fatalf("%d vectors (%d wrong) for %+v", n, bad, st)
	}
	// Recorded for the dashboard, like every model call.
	k := supervisor.StatKey{Source: supervisor.SrcChat, Route: "embeddings", Model: config.DocEmbedderName}
	r.ws.Mgr.Stats.Mu.Lock()
	agg := r.ws.Mgr.Stats.Totals[k]
	r.ws.Mgr.Stats.Mu.Unlock()
	if agg == nil {
		t.Error("no stats for the embedder")
	}
	// The admin status line.
	resp, out := r.do(t, "GET", "/api/docs/index", nil)
	var is docs.DocsIndexStatus
	if json.Unmarshal(out, &is); resp.StatusCode != http.StatusOK || len(is.Models) != 1 || is.Models[0].State != supervisor.StateRunning || is.Models[0].Preset != "test-embed" ||
		is.Embedded != st.Chunks || is.Waiting != 0 || is.Models[0].GPU != 0 {
		t.Fatalf("index status: %s", out)
	}
	scope, names := r.scope(t, p.ID)
	_, info, err := r.ds.Rag.Retrieve(context.Background(), rag.RetrieveReq{Query: "perigee", Scope: scope, Budget: 2000, Names: names})
	if err != nil || !info.Vector || info.Rerank || len(info.Notes) != 0 {
		t.Fatalf("hybrid search: %+v %v", info, err)
	}

	// The embedder goes down: a new source is searchable by keyword at once,
	// the project's search is keyword only until it has its vectors.
	os.WriteFile(r.down, nil, 0o644)
	lagoon := r.addDoc(t, p.ID, docForm{name: "lagoon.md", data: []byte("# Lagoon\n\n" + fillSentences(30, "lagoon"))})
	r.waitIndexed(t, p.ID, lagoon.ID)
	fakes.WaitFor(t, 10*time.Second, "the queue to wait for the embedder", func() bool {
		_, out := r.do(t, "GET", "/api/docs/index", nil)
		var is docs.DocsIndexStatus
		json.Unmarshal(out, &is)
		return is.Waiting > 0 && strings.Contains(is.EmbedWait, "Loading model")
	})
	scope, names = r.scope(t, p.ID)
	ps, info, err := r.ds.Rag.Retrieve(context.Background(), rag.RetrieveReq{Query: "lagoon", Scope: scope, Budget: 2000, Names: names})
	if err != nil || info.Vector || len(ps) == 0 || ps[0].DocID != lagoon.ID || !strings.Contains(info.Text(), "still being embedded") {
		t.Fatalf("while embedding: %+v %+v %v", ps, info, err)
	}
	// Back up: it catches up.
	os.Remove(r.down)
	waitEmbedded(t, r.ds)
	if _, info, _ := r.ds.Rag.Retrieve(context.Background(), rag.RetrieveReq{Query: "lagoon", Scope: scope, Budget: 2000, Names: names}); !info.Vector {
		t.Errorf("after catching up: %+v", info)
	}

	// Stopped with passages waiting: the next start goes on with them.
	os.WriteFile(r.down, nil, 0o644)
	reef := r.addDoc(t, p.ID, docForm{name: "reef.md", data: []byte("# Reef\n\n" + fillSentences(30, "coral"))})
	r.waitIndexed(t, p.ID, reef.ID)
	if st := r.index(t); st.Waiting == 0 {
		t.Fatal("nothing waiting")
	}
	r.ds.Close()
	os.Remove(r.down)
	ds2, err := docs.NewDocService(r.conf, r.ws.Chats.Store, nil)
	if err != nil {
		t.Fatal(err)
	}
	ds2.UseModels(r.dm)
	ds2.Start()
	t.Cleanup(ds2.Close)
	st2 := waitEmbedded(t, ds2)
	if st2.Chunks <= st.Chunks || st2.Reembed != 0 {
		t.Errorf("after the restart: %+v", st2)
	}
}

func TestHybridSearchAndReranker(t *testing.T) {
	r := newSearchRig(t, config.DocsConf{Reranker: "test-rerank"}, 1024)
	p := r.mkProject(t, "Cars")
	var ids []string
	for _, f := range append(tideDocs(30), docForm{name: "dealers.md", data: []byte("# Dealers\n\nTo purchase a car, visit the dealer on Monday morning.\n")}) {
		ids = append(ids, r.addDoc(t, p.ID, f).ID)
	}
	dealer := ids[3]
	r.waitIndexed(t, p.ID, ids...)
	waitEmbedded(t, r.ds)
	scope, names := r.scope(t, p.ID)
	ctx := context.Background()
	const q = "Where can I buy an automobile?"
	// Keyword search alone misses the paraphrase…
	if hits, _ := r.ds.Rag.Keyword(rag.RagTerms(q), scope, 100, true); len(hits) != 0 {
		t.Fatalf("keyword hits: %+v", hits)
	}
	// …meaning search finds it, and the reranker puts it first.
	ps, info, err := r.ds.Rag.Retrieve(ctx, rag.RetrieveReq{Query: q, Scope: scope, Budget: 1500, Names: names, Best: 1, Near: -1})
	if err != nil || !info.Vector || !info.Rerank || len(ps) != 1 || ps[0].DocID != dealer {
		t.Fatalf("hybrid: %+v %+v %v", ps, info, err)
	}
	if info.Text() != "keyword and meaning search, reranked" {
		t.Errorf("info: %q", info.Text())
	}

	// The reranker reorders: the passage with all the question's words first.
	chunk := func(id, text string) rag.RagHit {
		return rag.RagHit{ID: int64(len(text)), DocID: id, Chunk: rag.RagChunk{Text: text, Tokens: 10}}
	}
	hits := []rag.RagHit{chunk("a", "the weather was fine"), chunk("b", "canvas sails"), chunk("c", "spinnaker and canvas sails flew"), chunk("d", "nothing")}
	got, n, err := r.dm.Rerank.Rerank(ctx, "spinnaker canvas sails", hits, nil)
	if err != nil || len(got) != 4 || n != 4 || got[0].DocID != "c" || got[1].DocID != "b" || got[0].Score != 1 {
		t.Fatalf("reranked: %+v %d %v", got, n, err)
	}

	// Too slow or failing: the fusion order stands, and the search says so.
	rr := r.ds.Rag.Rerank
	r.ds.Rag.Rerank = nil
	want, _, _ := r.ds.Rag.Retrieve(ctx, rag.RetrieveReq{Query: "perigee spinnaker", Scope: scope, Budget: 1500, Names: names})
	r.ds.Rag.Rerank = rr
	r.ds.Rag.RerankLimit = time.Nanosecond
	ps, info, err = r.ds.Rag.Retrieve(ctx, rag.RetrieveReq{Query: "perigee spinnaker", Scope: scope, Budget: 1500, Names: names})
	if err != nil || info.Rerank || !strings.Contains(info.Text(), "not reranked: it would take over 1ns") || !reflect.DeepEqual(ps, want) {
		t.Errorf("timed out: %+v %v", info, err)
	}
	r.ds.Rag.RerankLimit = 0
	os.WriteFile(r.downRerank, nil, 0o644)
	ps, info, err = r.ds.Rag.Retrieve(ctx, rag.RetrieveReq{Query: "perigee spinnaker", Scope: scope, Budget: 1500, Names: names})
	if err != nil || info.Rerank || !strings.Contains(info.Text(), "not reranked") || !reflect.DeepEqual(ps, want) {
		t.Errorf("reranker down: %+v %v", info, err)
	}
	os.Remove(r.downRerank)
	// Known to be slow: the next search sends fewer candidates, or none.
	r.dm.Rerank.Mu.Lock()
	r.dm.Rerank.Rate = 1
	r.dm.Rerank.Mu.Unlock()
	if _, info, _ = r.ds.Rag.Retrieve(ctx, rag.RetrieveReq{Query: "perigee spinnaker", Scope: scope, Budget: 1500, Names: names}); info.Rerank {
		t.Errorf("a slow reranker ran: %+v", info)
	}
	r.dm.Rerank.Mu.Lock()
	r.dm.Rerank.Rate = 0
	r.dm.Rerank.Mu.Unlock()

	// A project chat: the passage reaches the model, the reply says how it
	// was found.
	_, b := r.do(t, "POST", "/api/chats", map[string]any{"instance": "c", "project_id": p.ID})
	var c store.Chat
	json.Unmarshal(b, &c)
	if resp, b := r.do(t, "POST", "/api/chats/"+c.ID+"/messages", map[string]any{"content": q}); resp.StatusCode != http.StatusCreated {
		t.Fatalf("send: %d %s", resp.StatusCode, b)
	}
	v := r.waitReply(t, c.ID)
	var st chat.ReplyStats
	json.Unmarshal(v.Stats, &st)
	// The other candidates score 0, under the reranker's floor: the depth
	// rule keeps the best 3.
	if st.Docs == nil || st.Docs.Mode != "retrieval" || st.Docs.Search != "keyword and meaning search, reranked, the best 3 kept" || len(st.Docs.Given) == 0 {
		t.Fatalf("reply's docs: %+v", st.Docs)
	}
	found := false
	for _, g := range st.Docs.Given {
		found = found || g.ID == dealer
	}
	if !found {
		t.Errorf("the dealers passage wasn't given: %+v", st.Docs.Given)
	}
	r.mu.Lock()
	var user string
	for _, body := range r.bodies {
		if body["stream"] == true {
			user, _ = lastUserText(t, body)
		}
	}
	r.mu.Unlock()
	if !strings.Contains(user, "To purchase a car") {
		t.Errorf("the message as sent:\n%s", user)
	}
}

func TestDocModelsDownloadAndStart(t *testing.T) {
	hits := docTestPresets(t, true)
	down := filepath.Join(t.TempDir(), "down")
	ws, cfg := newTestServerWith(t, func(c *config.Config) {
		c.ServerBin = fakes.FakeServerBin(t)
		c.Docs = config.DocsConf{Enabled: true, Embedder: "test-embed", Reranker: "test-rerank", EmbedderPort: fakes.FreePort(t), RerankerPort: fakes.FreePort(t),
			EmbedderArgs: []string{"--fake-embed", "64", "--fake-down", down}, RerankerArgs: []string{"--fake-rerank"}}
	})
	dm := docs.NewDocModels(cfg.Docs, ws.Mgr)
	ws.docModels = dm
	t.Cleanup(func() { dm.Close(); ws.Mgr.Shutdown() })
	dm.Boot()
	for _, name := range []string{config.DocEmbedderName, config.DocRerankerName} {
		inst := ws.Mgr.Get(name)
		fakes.WaitFor(t, 20*time.Second, name+" to download and run", func() bool { return inst.State() == supervisor.StateRunning })
	}
	if hits.Load() != 2 {
		t.Errorf("%d downloads", hits.Load())
	}
	for _, s := range dm.Status() {
		if s.State != supervisor.StateRunning || s.Download != nil || s.GPU != 0 || s.VRAMMB != 1600 {
			t.Errorf("status: %+v", s)
		}
	}
	var events []string
	for _, e := range ws.Mgr.Events.Recent(20) {
		if e.Kind == supervisor.EvDownload {
			events = append(events, e.Model+": "+e.Msg)
		}
	}
	if len(events) != 4 || !slices.ContainsFunc(events, func(s string) bool {
		return strings.HasPrefix(s, "doc-embedder: ") && strings.HasSuffix(s, " downloaded")
	}) {
		t.Errorf("events: %q", events)
	}
	// /api/status tells admins; the instance rows can't be edited.
	rr := httptest.NewRecorder()
	ws.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	var st ServerStatus
	if json.Unmarshal(rr.Body.Bytes(), &st); len(st.DocModels) != 2 || st.DocModels[0].Instance != config.DocEmbedderName {
		t.Errorf("status: %s", rr.Body)
	}
	// The embedder answers, through the scheduler and the stats.
	vecs, err := dm.Embed.Embed(context.Background(), []string{"red sails", "red sails"}, false)
	if err != nil || len(vecs) != 2 || len(vecs[0]) != 64 || rag.Dot(vecs[0], vecs[1]) < 0.999 {
		t.Fatalf("embed: %v %v", len(vecs), err)
	}
	os.WriteFile(down, nil, 0o644)
	var me *docs.DocModelErr
	if _, err := dm.Embed.Embed(context.Background(), []string{"x"}, true); !errors.As(err, &me) || me.Status != http.StatusServiceUnavailable || me.Answered() {
		t.Errorf("loading: %v", err)
	}
	// A file that fails its hash isn't used.
	f := config.DocModelPresets["test-rerank"].File
	os.Remove(filepath.Join(f.SnapshotDir(f.Rev), f.Path))
	p := config.DocModelPresets["test-rerank"]
	p.File.SHA256 = sha([]byte("other"))
	config.DocModelPresets["test-rerank"] = p
	if err := imagegen.FetchPinnedFile(context.Background(), p.File, hfcache.Progress{Log: func(string) {}}); err == nil || !strings.Contains(err.Error(), "corrupt") {
		t.Errorf("corrupt file: %v", err)
	}
	if _, ok := p.File.LocalPath(); ok {
		t.Error("a corrupt file was kept")
	}
}

func TestEmbedWorkerSkipsWhatTheEmbedderRefuses(t *testing.T) {
	r := newSearchRig(t, config.DocsConf{EmbedderArgs: []string{"--fake-embed-max", "60"}}, 8192)
	p := r.mkProject(t, "Mixed")
	short := r.addDoc(t, p.ID, docForm{name: "short.md", data: []byte("# Short\n\nA few words about kelp.")})
	long := r.addDoc(t, p.ID, docForm{name: "long.md", data: []byte("# Long\n\n" + fillSentences(40, "kelp"))})
	r.waitIndexed(t, p.ID, short.ID, long.ID)
	st := waitEmbedded(t, r.ds)
	if st.Skipped == 0 || st.Embedded == 0 {
		t.Fatalf("%+v", st)
	}
	var skipped int
	r.ds.Rag.Db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE doc_id = ? AND embedded = ?`, short.ID, rag.EmbedSkipped).Scan(&skipped)
	if skipped != 0 {
		t.Error("the short source was skipped too")
	}
}
