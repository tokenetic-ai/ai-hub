package docs

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

func TestRerankRateLearning(t *testing.T) {
	timeout := fmt.Errorf("post: %w", context.DeadlineExceeded)
	r := &rerankClient{Rate: 2000}
	// Before any request finished: a timeout halves what it got through.
	r.learn(timeout, 18000, 10*time.Second)
	if r.Rate != 900 || r.LastOK != 0 {
		t.Fatalf("first timeout: %+v", r)
	}
	// A finished request replaces the guess, the next ones average.
	r.learn(nil, 3000, time.Second)
	r.learn(nil, 1000, time.Second)
	if r.Rate != 2000 || r.LastOK != 1000 {
		t.Fatalf("finished: %+v", r)
	}
	// A timeout never goes below what the last finished one measured…
	r.learn(timeout, 5000, 10*time.Second)
	if r.Rate != 1000 {
		t.Fatalf("timeout after a finished one: %v", r.Rate)
	}
	// …and never raises it; a quick failure or another error changes nothing.
	r.learn(timeout, 90000, 10*time.Second)
	r.learn(timeout, 100, 10*time.Millisecond)
	r.learn(errors.New("500"), 100, time.Second)
	if r.Rate != 1000 {
		t.Fatalf("after more timeouts: %v", r.Rate)
	}
	// Scores on 0-1: logits through a sigmoid, ordered as before.
	hits := []rag.RagHit{{ID: 1}, {ID: 2}, {ID: 3}, {ID: 4}}
	res := []struct {
		Index int     `json:"index"`
		Score float64 `json:"relevance_score"`
	}{{0, 0.47}, {1, -9.79}, {2, 2.57}}
	lr := &rerankClient{name: "x", Preset: config.DocModelPresets["gte-reranker-modernbert-base"]}
	got, err := lr.order(hits, 3, res)
	if err != nil || len(got) != 4 || got[0].ID != 3 || got[1].ID != 1 || got[2].ID != 2 || got[3].ID != 4 ||
		math.Abs(got[0].Score-0.9289) > 1e-3 || math.Abs(got[1].Score-0.6154) > 1e-3 || got[2].Score <= 0 || got[2].Score > 1e-4 {
		t.Fatalf("logits: %+v %v", got, err)
	}
	if q := (&rerankClient{Preset: config.DocModelPresets["qwen3-reranker-0.6b"]}); q.scale(0.7) != 0.7 {
		t.Error("a probability reranker's scores changed")
	}
}

// wordEmbedder embeds in the test process: the fake server's word vectors.
type wordEmbedder struct {
	model string
	dims  int
	down  atomic.Bool
	calls atomic.Int32
}

func (e *wordEmbedder) ModelID() string { return e.model }

func (e *wordEmbedder) Ready() error {
	if e.down.Load() {
		return &tika.ExtractError{Status: http.StatusServiceUnavailable, Reason: "starting", Msg: "it is loading"}
	}
	return nil
}

func (e *wordEmbedder) Embed(_ context.Context, texts []string, query bool) ([][]float32, error) {
	if e.down.Load() {
		return nil, &DocModelErr{Status: http.StatusServiceUnavailable, Msg: "loading"}
	}
	e.calls.Add(1)
	out := make([][]float32, len(texts))
	for i, t := range texts {
		v, _ := normalize(fakes.FakeVector(fakes.FakeWords(t, map[string]string{"automobile": "car"}), e.dims))
		out[i] = v
	}
	return out, nil
}

func newWordEmbedder(name string, dims int) *wordEmbedder {
	return &wordEmbedder{model: fmt.Sprintf("%s@0/%d", name, dims), dims: dims}
}

// embedAll works x's embedding queue to the end, as the worker would.
func embedAll(t *testing.T, x *rag.RagIndex, emb rag.Embedder) {
	t.Helper()
	for {
		batch, err := x.Pending(8)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) == 0 {
			return
		}
		texts := make([]string, len(batch))
		for i, p := range batch {
			texts[i] = p.Chunk.Text
		}
		vecs, err := emb.Embed(context.Background(), texts, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := x.StoreVectors(batch, vecs, emb.ModelID()); err != nil {
			t.Fatal(err)
		}
	}
}

func TestVectorSearchScopeAndCache(t *testing.T) {
	x := openTestRAG(t)
	emb := newWordEmbedder("words", 32)
	if _, err := x.UseEmbedModel(emb.model); err != nil {
		t.Fatal(err)
	}
	v := rag.NewVecIndex(x, emb)
	x.Vectors = v
	pa, pb := "aaaaaaaaaaaaaaaaa1", "bbbbbbbbbbbbbbbbb1"
	a1, a2, a3, a4, b1 := "a10000000000000001", "a20000000000000001", "a30000000000000001", "a40000000000000001", "b10000000000000001"
	text := "## Wind\n\nThe car turbine spins in the wind."
	for _, d := range []store.ProjectDoc{{ID: a1, ProjectID: pa, Name: "one.md"}, {ID: a2, ProjectID: pa, Name: "two.md"}, {ID: b1, ProjectID: pb, Name: "other.md"}} {
		indexText(t, x, d, text, wordSize)
	}
	embedAll(t, x, emb)
	ctx := context.Background()
	docsOf := func(hits []rag.RagHit) []string {
		var out []string
		for _, h := range hits {
			if !slices.Contains(out, h.DocID) {
				out = append(out, h.DocID)
			}
		}
		slices.Sort(out)
		return out
	}
	for _, tc := range []struct {
		scope rag.RagScope
		want  []string
	}{
		{rag.RagScope{ProjectID: pa, Docs: []string{a1}, Others: []string{a2}}, []string{a1}},
		{rag.RagScope{ProjectID: pa, Docs: []string{a1, a2}}, []string{a1, a2}},
		{rag.RagScope{ProjectID: pa, Docs: []string{a2}}, []string{a2}},
		{rag.RagScope{ProjectID: pa, Docs: []string{b1}}, nil},
		{rag.RagScope{ProjectID: pb, Docs: []string{b1}}, []string{b1}},
	} {
		hits, err := v.Search(ctx, "automobile turbines", tc.scope, 10)
		if err != nil {
			t.Fatal(err)
		}
		if got := docsOf(hits); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.scope, got, tc.want)
		}
		for _, h := range hits {
			if h.Source != "vector" || h.Score < 0.2 || h.Chunk.Text == "" {
				t.Errorf("hit %+v", h)
			}
		}
	}
	v.Mu.Lock()
	cached := len(v.Sets)
	v.Mu.Unlock()
	if cached != 2 {
		t.Errorf("%d sets cached", cached)
	}
	// A new source: its project's set is dropped and loaded again with it.
	indexText(t, x, store.ProjectDoc{ID: a3, ProjectID: pa, Name: "three.md"}, "## Wind\n\nThe car turbine spins in the wind.", wordSize)
	v.Add(ctx, a3)
	v.Mu.Lock()
	_, stale := v.Sets[pa]
	v.Mu.Unlock()
	if stale {
		t.Error("project a's set kept after a source was added")
	}
	// Not embedded yet: no vector search for a scope with it, as before
	// for one without.
	if _, err := v.Search(ctx, "car", rag.RagScope{ProjectID: pa, Docs: []string{a1, a3}}, 10); !errors.As(err, new(rag.StageSkipped)) {
		t.Errorf("a source waiting: %v", err)
	}
	if hits, err := v.Search(ctx, "car", rag.RagScope{ProjectID: pa, Docs: []string{a1}}, 10); err != nil || len(hits) == 0 {
		t.Errorf("without it: %v %v", hits, err)
	}
	embedAll(t, x, emb)
	v.DropProjects(pa)
	if hits, _ := v.Search(ctx, "car", rag.RagScope{ProjectID: pa, Docs: []string{a1, a3}}, 10); !reflect.DeepEqual(docsOf(hits), []string{a1, a3}) {
		t.Errorf("after embedding: %v", docsOf(hits))
	}
	// Removing a source takes its vectors (same transaction) and the cache.
	if err := x.Forget(a1); err != nil {
		t.Fatal(err)
	}
	var n int
	x.Db.QueryRow(`SELECT COUNT(*) FROM vectors WHERE doc_id = ?`, a1).Scan(&n)
	if n != 0 {
		t.Errorf("%d vectors left", n)
	}
	if hits, _ := v.Search(ctx, "car", rag.RagScope{ProjectID: pa, Docs: []string{a1, a3}}, 10); !reflect.DeepEqual(docsOf(hits), []string{a3}) {
		t.Errorf("after forget: %v", docsOf(hits))
	}
	// The embedder down: skipped, not failed.
	emb.down.Store(true)
	if _, err := v.Search(ctx, "car", rag.RagScope{ProjectID: pa, Docs: []string{a3}}, 10); !errors.As(err, new(rag.StageSkipped)) {
		t.Errorf("embedder down: %v", err)
	}
	emb.down.Store(false)
	// A small cache keeps the most recent project only.
	v.Mu.Lock()
	v.Limit = 400
	v.Mu.Unlock()
	v.Reset()
	v.Search(ctx, "car", rag.RagScope{ProjectID: pa, Docs: []string{a2, a3}}, 10)
	v.Search(ctx, "car", rag.RagScope{ProjectID: pb, Docs: []string{b1}}, 10)
	v.Mu.Lock()
	_, hasA := v.Sets[pa]
	_, hasB := v.Sets[pb]
	bytes := v.Bytes
	v.Mu.Unlock()
	if hasA || !hasB || bytes > v.Limit {
		t.Errorf("LRU: a %v b %v, %d bytes", hasA, hasB, bytes)
	}
	// Exact search ranks by cosine.
	indexText(t, x, store.ProjectDoc{ID: a4, ProjectID: pa, Name: "four.md"}, "## Sea\n\nBoats and harbours, nothing about wind.", wordSize)
	embedAll(t, x, emb)
	v.Reset()
	hits, _ := v.Search(ctx, "car turbine wind", rag.RagScope{ProjectID: pa, Docs: []string{a2, a3, a4}}, 10)
	if len(hits) != 3 || hits[2].DocID != a4 || hits[0].Score < hits[2].Score {
		t.Errorf("ranking: %+v", hits)
	}
}

func TestEmbedderChangeReembeds(t *testing.T) {
	chatStore, _ := newTestStore(t)
	p, _ := chatStore.CreateProject("", "P")
	conf := config.DocsConf{Enabled: true}
	old, oldBack := rag.EmbedReadyPoll, rag.EmbedBackoff
	rag.EmbedReadyPoll, rag.EmbedBackoff = 20*time.Millisecond, []time.Duration{20 * time.Millisecond}
	t.Cleanup(func() { rag.EmbedReadyPoll, rag.EmbedBackoff = old, oldBack })
	start := func(emb rag.Embedder) *DocService {
		ds, err := NewDocService(conf, chatStore, nil)
		if err != nil {
			t.Fatal(err)
		}
		ds.useEmbedder(emb)
		ds.Start()
		return ds
	}
	embA := newWordEmbedder("a", 32)
	ds := start(embA)
	var ids []string
	for i, w := range []string{"harbour", "lighthouse", "estuary"} {
		rc, _ := ds.Receive(strings.NewReader("# Part\n\n" + fillSentences(40, w)))
		d, err := ds.Add(DocUpload{ProjectID: p.ID, Name: fmt.Sprintf("%d.md", i), Mime: "text/markdown"}, rc)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, d.ID)
	}
	st := waitEmbedded(t, ds)
	if st.Reembed != 0 || ds.Rag.Meta("embed_model") != embA.model {
		t.Fatalf("first embedding: %+v %q", st, ds.Rag.Meta("embed_model"))
	}
	ds.Close()

	// Another embedder, still loading: every vector of the old one is gone
	// at once, every chunk waits, and search is keyword only meanwhile.
	embB := newWordEmbedder("b", 24)
	embB.down.Store(true)
	ds = start(embB)
	defer ds.Close()
	st, _ = ds.Rag.Stats()
	var left int
	ds.Rag.Db.QueryRow(`SELECT COUNT(*) FROM vectors`).Scan(&left)
	if left != 0 || st.Waiting != st.Chunks || st.Reembed != st.Chunks || st.Embedded != 0 || ds.Rag.Meta("embed_model") != embB.model {
		t.Fatalf("after the change: %+v, %d vectors left", st, left)
	}
	scope := rag.RagScope{ProjectID: p.ID, Docs: ids}
	ps, info, err := ds.Rag.Retrieve(context.Background(), rag.RetrieveReq{Query: "lighthouse", Scope: scope, Budget: 2000})
	if err != nil || info.Vector || len(ps) == 0 || ps[0].DocID != ids[1] {
		t.Fatalf("keyword only meanwhile: %+v %v", info, err)
	}
	embB.down.Store(false)
	ds.Vec.Kick()
	st = waitEmbedded(t, ds)
	var models []string
	rows, _ := ds.Rag.Db.Query(`SELECT DISTINCT model FROM vectors`)
	for rows.Next() {
		var m string
		rows.Scan(&m)
		models = append(models, m)
	}
	rows.Close()
	if !reflect.DeepEqual(models, []string{embB.model}) || st.Reembed != 0 {
		t.Errorf("after re-embedding: %v %+v", models, st)
	}
	if _, info, _ := ds.Rag.Retrieve(context.Background(), rag.RetrieveReq{Query: "lighthouse", Scope: scope, Budget: 2000}); !info.Vector {
		t.Errorf("not hybrid after re-embedding: %+v", info)
	}
	// The same embedder again: nothing to do.
	if n, err := ds.Rag.UseEmbedModel(embB.model); n != 0 || err != nil {
		t.Errorf("same model: %d %v", n, err)
	}
}
