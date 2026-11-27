package docs

import (
	"context"
	"database/sql"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// ragSchemaV2 is rag.db's schema as v2 had it, for the migration tests.
const ragSchemaV2 = `
CREATE TABLE IF NOT EXISTS indexed (
	doc_id     TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	state      TEXT NOT NULL,
	sig        TEXT NOT NULL DEFAULT '',
	chunks     INTEGER NOT NULL DEFAULT 0,
	error      TEXT NOT NULL DEFAULT '',
	queued_at  INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS indexed_queue ON indexed(state, queued_at);
CREATE INDEX IF NOT EXISTS indexed_project ON indexed(project_id);
CREATE TABLE IF NOT EXISTS chunks (
	id         INTEGER PRIMARY KEY,
	doc_id     TEXT NOT NULL,
	project_id TEXT NOT NULL,
	seq        INTEGER NOT NULL,
	section    TEXT NOT NULL DEFAULT '',
	lead       TEXT NOT NULL DEFAULT '',
	page       INTEGER NOT NULL DEFAULT 0,
	page_to    INTEGER NOT NULL DEFAULT 0,
	char_start INTEGER NOT NULL,
	char_end   INTEGER NOT NULL,
	tokens     INTEGER NOT NULL,
	text       TEXT NOT NULL,
	embedded   INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS chunks_doc ON chunks(doc_id, seq);
CREATE INDEX IF NOT EXISTS chunks_project ON chunks(project_id);
CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
	text, head, scope,
	content='', contentless_delete=1,
	tokenize='porter unicode61 remove_diacritics 2'
);
-- v2: the embedding queue (chunks.embedded = 0) by project, and the vectors.
CREATE INDEX IF NOT EXISTS chunks_pending ON chunks(embedded, project_id);
CREATE TABLE IF NOT EXISTS vectors (
	chunk_id   INTEGER PRIMARY KEY,
	project_id TEXT NOT NULL,
	doc_id     TEXT NOT NULL,
	model      TEXT NOT NULL,
	vec        BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS vectors_project ON vectors(project_id, model);
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value TEXT NOT NULL
);
`

// makeRAGFile writes a rag.db from statements and returns its path.
func makeRAGFile(t *testing.T, qs ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "rag.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range qs {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	return path
}

func vecLiteral(v []float32) string { return "X'" + hex.EncodeToString(rag.EncodeVec(v)) + "'" }

func TestRAGMigratesFromV2(t *testing.T) {
	const p, d1, d2 = "p10000000000000001", "d10000000000000001", "d20000000000000001"
	emb := newWordEmbedder("words", 32)
	type old struct {
		id         int64
		doc, name  string
		seq        int
		section, s string
	}
	rows := []old{
		{1, d1, "harbour-guide.md", 0, "Tides", "The tide turns twice a day at the mouth."},
		{2, d1, "harbour-guide.md", 1, "Moorings", "Moorings are free for one night."},
		{3, d2, "scan_0017.pdf", 0, "", "The ferry leaves at dawn."},
	}
	qs := []string{ragSchemaV2, `PRAGMA user_version = 2`, `INSERT INTO meta (key, value) VALUES ('embed_model', '` + emb.model + `')`,
		`INSERT INTO indexed (doc_id, project_id, state, sig, chunks, updated_at) VALUES ('` + d1 + `', '` + p + `', 'ready', 'v1|300|harbour-guide.md', 2, 1)`,
		`INSERT INTO indexed (doc_id, project_id, state, sig, chunks, updated_at) VALUES ('` + d2 + `', '` + p + `', 'ready', 'v1|25|scan_0017.pdf', 1, 1)`}
	oldVecs := map[int64][]byte{}
	for _, r := range rows {
		head := rag.ChunkHead(rag.DocTitle(r.name), r.section)
		qs = append(qs, fmt.Sprintf(`INSERT INTO chunks (id, doc_id, project_id, seq, section, char_start, char_end, tokens, text, embedded) VALUES (%d, '%s', '%s', %d, '%s', 0, %d, 9, '%s', 1)`,
			r.id, r.doc, p, r.seq, r.section, len(r.s), r.s),
			fmt.Sprintf(`INSERT INTO chunks_fts (rowid, text, head, scope) VALUES (%d, '%s', '%s', '%s')`, r.id, r.s, head, rag.ScopeProject(p)+" "+rag.ScopeDoc(r.doc)))
		v, _ := emb.Embed(context.Background(), []string{head + "\n\n" + r.s}, false)
		oldVecs[r.id] = rag.EncodeVec(v[0])
		qs = append(qs, fmt.Sprintf(`INSERT INTO vectors (chunk_id, project_id, doc_id, model, vec) VALUES (%d, '%s', '%s', '%s', %s)`, r.id, p, r.doc, emb.model, vecLiteral(v[0])))
	}
	path := makeRAGFile(t, qs...)

	x, err := rag.OpenRAG(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { x.Close() }()
	check := func(x *rag.RagIndex) {
		t.Helper()
		var v int
		x.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
		if v != rag.RagSchemaVersion {
			t.Fatalf("version %d", v)
		}
		// The vectors are kept, as they were.
		got := map[int64][]byte{}
		r, _ := x.Db.Query(`SELECT chunk_id, vec FROM vectors`)
		for r.Next() {
			var id int64
			var b []byte
			r.Scan(&id, &b)
			got[id] = b
		}
		r.Close()
		if !reflect.DeepEqual(got, oldVecs) {
			t.Fatalf("vectors after the migration: %d of %d", len(got), len(oldVecs))
		}
		var waiting, ctxs int
		x.Db.QueryRow(`SELECT COALESCE(SUM(embedded != 1), 0), COALESCE(SUM(ctx != '' OR pctx != ''), 0) FROM chunks`).Scan(&waiting, &ctxs)
		if waiting != 0 || ctxs != 0 {
			t.Errorf("%d chunks not embedded, %d with a context", waiting, ctxs)
		}
		// The names come from the sigs, and the keyword rows have their heads.
		names := map[string]string{}
		r, _ = x.Db.Query(`SELECT doc_id, name FROM indexed`)
		for r.Next() {
			var id, n string
			r.Scan(&id, &n)
			names[id] = n
		}
		r.Close()
		if names[d1] != "harbour-guide.md" || names[d2] != "scan_0017.pdf" {
			t.Errorf("names: %v", names)
		}
		scope := rag.RagScope{ProjectID: p, Docs: []string{d1, d2}}
		for q, want := range map[string][]int64{"moorings": {2}, "guide": {1, 2}, "0017": {3}, "ferry": {3}} {
			hits, err := x.Keyword(rag.RagTerms(q), scope, 5, true)
			var got []int64
			for _, h := range hits {
				got = append(got, h.ID)
			}
			slices.Sort(got)
			if err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("keyword %q after the migration: %v %v", q, got, err)
			}
		}
		// Meaning search works on the kept vectors, nothing waits.
		vi := rag.NewVecIndex(x, emb)
		hits, err := vi.Search(context.Background(), "ferry dawn", scope, 3)
		if err != nil || len(hits) == 0 || hits[0].ID != 3 {
			t.Errorf("vector search after the migration: %+v %v", hits, err)
		}
	}
	check(x)
	// A source without a summary keeps its sig: nothing is indexed again.
	st, _ := x.States(p)
	ds := &DocService{ChunkSize: rag.DefaultChunkSize}
	if ds.needsIndex(store.ProjectDoc{ID: d1, TextSize: 300, Name: "harbour-guide.md", Summary: "A guide."}, st[d1], true, store.SearchSwitches{}) {
		t.Error("a source without a context would be indexed again")
	}
	if !ds.needsIndex(store.ProjectDoc{ID: d1, TextSize: 300, Name: "harbour-guide.md", Summary: "A guide."}, st[d1], true, store.SearchSwitches{Summaries: true}) {
		t.Error("a source with a summary wouldn't be indexed with it")
	}
	x.Close()
	// Opened again at the same version, nothing is lost.
	x, err = rag.OpenRAG(path)
	if err != nil {
		t.Fatal(err)
	}
	check(x)
}

func TestSearchContextAndInputs(t *testing.T) {
	c := rag.RagChunk{Lead: "| a | b |", Text: "| 1 | 2 |", Ctx: "A table of figures."}
	if got := rag.EmbedInput("t › s", c); got != "t › s\n\nA table of figures.\n\n| a | b |\n| 1 | 2 |" {
		t.Errorf("embed input: %q", got)
	}
	if RerankInput("t", c) != rag.EmbedInput("t", c) {
		t.Error("the reranker reads something else than the embedder")
	}
	if got := rag.EmbedInput("", rag.RagChunk{Text: "x"}); got != "x" {
		t.Errorf("bare input: %q", got)
	}
	long := strings.Repeat("The summary goes on\n\nand   on. ", 100)
	flat := strings.Join(strings.Fields(long), " ")
	s := rag.SearchContext(long)
	if rag.EstimateTokens(s) > rag.RagCtxTokens || len(s) < 300 || !strings.HasPrefix(flat, s) || flat[len(s)] != ' ' {
		t.Errorf("context of a long summary (%d tokens): %q", rag.EstimateTokens(s), s)
	}
	if rag.SearchContext("  Short.\n") != "Short." {
		t.Error("short summary")
	}
	if docSearchCtx(store.ProjectDoc{Summary: "S."}, false) != "" || docSearchCtx(store.ProjectDoc{Summary: "S."}, true) != "S." {
		t.Error("the project's switch")
	}
	// The sig: unchanged without a context, its name readable.
	d := store.ProjectDoc{TextSize: 9, Name: "a|b.md"}
	if rag.IndexSig(d, "", "") != "v1|9|a|b.md" || rag.IndexSig(d, "x", "") == rag.IndexSig(d, "y", "") || rag.SigName(rag.IndexSig(d, "x", "")) != "a|b.md" || rag.SigName("") != "" {
		t.Errorf("sigs: %q %q", rag.IndexSig(d, "", ""), rag.IndexSig(d, "x", ""))
	}
	if rag.IndexSig(d, "x", "c1|9|ab") == rag.IndexSig(d, "x", "") || rag.SigName(rag.IndexSig(d, "", "c1|9|ab")) != "a|b.md" || rag.IndexSig(d, "", "c1|9|ab") == rag.IndexSig(d, "", "c1|9|cd") {
		t.Errorf("sigs with descriptions: %q", rag.IndexSig(d, "x", "c1|9|ab"))
	}
}

// embedQueue works up to batches of x's embedding queue (n chunks each) as
// embedWorker does, from the index's own inputs; it returns how many were
// embedded.
func embedQueue(t *testing.T, x *rag.RagIndex, emb rag.Embedder, n, batches int) int {
	t.Helper()
	done := 0
	for b := 0; b != batches; b++ {
		batch, err := x.Pending(n)
		if err != nil {
			t.Fatal(err)
		}
		if len(batch) == 0 {
			break
		}
		texts := make([]string, len(batch))
		for i, p := range batch {
			texts[i] = rag.EmbedInput(rag.ChunkHead(rag.DocTitle(p.Name), p.Chunk.Section), p.Chunk)
		}
		vecs, err := emb.Embed(context.Background(), texts, false)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := x.StoreVectors(batch, vecs, emb.ModelID()); err != nil {
			t.Fatal(err)
		}
		done += len(batch)
	}
	return done
}

// restore indexes doc again as the worker would, with ctx on every chunk.
func restore(t *testing.T, x *rag.RagIndex, doc store.ProjectDoc, text, ctx string) {
	t.Helper()
	if err := x.Queue(doc); err != nil {
		t.Fatal(err)
	}
	var at int64
	x.Db.QueryRow(`SELECT queued_at FROM indexed WHERE doc_id = ?`, doc.ID).Scan(&at)
	chunks := rag.ChunkText(text, nil, rag.ChunkOpts{}, wordSize)
	for i := range chunks {
		chunks[i].Ctx = ctx
	}
	if ok, err := x.Store(doc, rag.IndexSig(doc, ctx, ""), at, chunks); err != nil || !ok {
		t.Fatalf("store %s: %v %v", doc.ID, ok, err)
	}
}

func chunkStates(t *testing.T, x *rag.RagIndex, doc string) []int {
	t.Helper()
	rows, err := x.Db.Query(`SELECT embedded FROM chunks WHERE doc_id = ? ORDER BY seq`, doc)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []int
	for rows.Next() {
		var s int
		rows.Scan(&s)
		out = append(out, s)
	}
	return out
}

func docVectors(t *testing.T, x *rag.RagIndex, table, doc string) map[int64]string {
	t.Helper()
	rows, err := x.Db.Query(`SELECT chunk_id, hex(vec) FROM `+table+` WHERE doc_id = ?`, doc)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var v string
		rows.Scan(&id, &v)
		out[id] = v
	}
	return out
}

func TestSummaryRenewsVectorsWhileTheOldOnesAreSearched(t *testing.T) {
	x := openTestRAG(t)
	emb := newWordEmbedder("words", 64)
	if _, err := x.UseEmbedModel(emb.model); err != nil {
		t.Fatal(err)
	}
	v := rag.NewVecIndex(x, emb)
	x.Vectors = v
	const p = "pppppppppppppppp01"
	city := store.ProjectDoc{ID: "c10000000000000001", ProjectID: p, Name: "doc-017.md", TextSize: 1}
	other := store.ProjectDoc{ID: "c20000000000000001", ProjectID: p, Name: "doc-018.md", TextSize: 1}
	cityText := "## Trams\n\n" + repeatWord(30, "trams") + "\n\n## Museums\n\n" + repeatWord(30, "museums")
	cityChunks := rag.ChunkText(cityText, nil, rag.ChunkOpts{}, wordSize)
	if len(cityChunks) != 2 {
		t.Fatalf("%d chunks", len(cityChunks))
	}
	otherText := "## Trams\n\n" + repeatWord(30, "trams") + "\n\n## Fjord\n\n" + repeatWord(30, "fjord")
	restore(t, x, city, cityText, "")
	restore(t, x, other, otherText, "")
	embedQueue(t, x, emb, 8, -1)
	scope := rag.RagScope{ProjectID: p, Docs: []string{city.ID, other.ID}}
	ctx := context.Background()
	if hits, _ := x.Keyword([]string{"lisbon"}, scope, 10, true); len(hits) != 0 {
		t.Fatalf("lisbon before the summary: %+v", hits)
	}
	before := docVectors(t, x, "vectors", city.ID)
	if len(before) != 2 {
		t.Fatalf("%d vectors", len(before))
	}

	// The summary arrives: the keyword rows have it at once, the vectors are
	// renewed while the old ones are still searched.
	sum := rag.SearchContext("Lisbon is the capital of Portugal.")
	restore(t, x, city, cityText, sum)
	if got := chunkStates(t, x, city.ID); !reflect.DeepEqual(got, []int{rag.EmbedRenew, rag.EmbedRenew}) {
		t.Fatalf("states after the summary: %v", got)
	}
	if got := chunkStates(t, x, other.ID); !reflect.DeepEqual(got, []int{rag.EmbedDone, rag.EmbedDone}) {
		t.Fatalf("the other source: %v", got)
	}
	if hits, _ := x.Keyword([]string{"lisbon"}, scope, 10, true); len(hits) != 2 || hits[0].DocID != city.ID || hits[0].Chunk.Ctx != sum {
		t.Fatalf("lisbon with the summary: %+v", hits)
	}
	if hits, _ := x.Keyword([]string{"lisbon"}, scope, 10, false); len(hits) != 0 {
		t.Fatalf("lisbon without the context: %+v", hits)
	}
	if st, _ := x.Stats(); st.Renewing != 2 || st.Waiting != 0 || st.Embedded != 4 {
		t.Fatalf("stats while renewing: %+v", st)
	}
	hits, err := v.Search(ctx, "museums", scope, 10)
	if err != nil || len(hits) == 0 || hits[0].DocID != city.ID {
		t.Fatalf("meaning search while renewing: %+v %v", hits, err)
	}
	if !reflect.DeepEqual(docVectors(t, x, "vectors", city.ID), before) {
		t.Fatal("the old vectors changed")
	}
	// What the model reads doesn't change.
	ps, _, err := x.Retrieve(ctx, rag.RetrieveReq{Query: "lisbon museums", Scope: scope, Budget: 1000})
	if err != nil || len(ps) == 0 {
		t.Fatal(err)
	}
	for _, p := range ps {
		if strings.Contains(p.Text, "Lisbon") {
			t.Errorf("the summary is in a passage: %q", p.Text)
		}
	}

	// A batch made before the context changed again isn't stored.
	stale, _ := x.Pending(8)
	sum2 := rag.SearchContext("Lisbon, on the Tagus.")
	restore(t, x, city, cityText, sum2)
	vecs, _ := emb.Embed(ctx, []string{"a", "b"}, false)
	if changed, err := x.StoreVectors(stale, vecs, emb.model); err != nil || changed || len(docVectors(t, x, "vectors_next", city.ID)) != 0 {
		t.Fatalf("a stale batch was stored: %v %v", changed, err)
	}

	// Half done: the new vector waits, the source is searched with its old
	// ones only.
	embedQueue(t, x, emb, 1, 1)
	if got := chunkStates(t, x, city.ID); !reflect.DeepEqual(got, []int{rag.EmbedStaged, rag.EmbedRenew}) {
		t.Fatalf("states half done: %v", got)
	}
	if len(docVectors(t, x, "vectors_next", city.ID)) != 1 || !reflect.DeepEqual(docVectors(t, x, "vectors", city.ID), before) {
		t.Fatal("half a source swapped")
	}
	// The embedder refuses the last one: the source swaps without it.
	last, _ := x.Pending(8)
	if len(last) != 1 {
		t.Fatalf("pending: %+v", last)
	}
	if changed, err := x.SkipChunks(last...); err != nil || !changed {
		t.Fatalf("skip: %v %v", changed, err)
	}
	after := docVectors(t, x, "vectors", city.ID)
	if got := chunkStates(t, x, city.ID); !reflect.DeepEqual(got, []int{rag.EmbedDone, rag.EmbedSkipped}) || len(after) != 1 || len(docVectors(t, x, "vectors_next", city.ID)) != 0 {
		t.Fatalf("after the swap: %v, %d vectors", got, len(after))
	}
	for id, vec := range after {
		if before[id] == vec {
			t.Error("the swapped vector is the old one")
		}
	}
	// It was made from the head, the summary and the text.
	first := cityChunks[0]
	first.Ctx = sum2
	want, _ := emb.Embed(ctx, []string{"doc-017 › Trams\n\nLisbon, on the Tagus.\n\n" + first.Text}, false)
	if rag.EmbedInput(rag.ChunkHead("doc-017", first.Section), first) != "doc-017 › Trams\n\nLisbon, on the Tagus.\n\n"+first.Text || !reflect.DeepEqual(after, map[int64]string{1: strings.ToUpper(hex.EncodeToString(rag.EncodeVec(want[0])))}) {
		t.Errorf("the renewed vector isn't the input's")
	}

	// Renamed: the head is in every input, so its vectors are renewed too.
	city.Name = "lisbon.md"
	restore(t, x, city, cityText, sum2)
	if got := chunkStates(t, x, city.ID); !reflect.DeepEqual(got, []int{rag.EmbedRenew, rag.EmbedSkipped}) {
		t.Fatalf("states after a rename: %v", got)
	}
	embedQueue(t, x, emb, 8, -1)
	// Indexed again unchanged: nothing to renew.
	restore(t, x, city, cityText, sum2)
	if got := chunkStates(t, x, city.ID); !reflect.DeepEqual(got, []int{rag.EmbedDone, rag.EmbedSkipped}) {
		t.Fatalf("states after an unchanged run: %v", got)
	}

	// A source still waiting for its first vectors gets them all made with
	// the summary: never half with it, half without.
	fresh := store.ProjectDoc{ID: "c30000000000000001", ProjectID: p, Name: "doc-019.md", TextSize: 1}
	restore(t, x, fresh, cityText, "")
	embedQueue(t, x, emb, 1, 1)
	if got := chunkStates(t, x, fresh.ID); !reflect.DeepEqual(got, []int{rag.EmbedDone, rag.EmbedWaiting}) {
		t.Fatalf("fresh, half embedded: %v", got)
	}
	restore(t, x, fresh, cityText, rag.SearchContext("Porto is in the north."))
	if got := chunkStates(t, x, fresh.ID); !reflect.DeepEqual(got, []int{rag.EmbedWaiting, rag.EmbedWaiting}) || len(docVectors(t, x, "vectors", fresh.ID)) != 0 {
		t.Fatalf("fresh after its summary: %v", got)
	}

	// The summary taken away (summaries off): renewed back without it.
	restore(t, x, city, cityText, "")
	if hits, _ := x.Keyword([]string{"lisbon"}, scope, 10, true); len(hits) != 2 || hits[0].Chunk.Ctx != "" {
		t.Errorf("lisbon after the summary went: %+v", hits)
	}
	if got := chunkStates(t, x, city.ID); !reflect.DeepEqual(got, []int{rag.EmbedRenew, rag.EmbedSkipped}) {
		t.Errorf("states after the summary went: %v", got)
	}
	// Text changed: replaced, as before.
	restore(t, x, city, cityText+"\n\n## Port\n\n"+repeatWord(30, "port"), "")
	if got := chunkStates(t, x, city.ID); !reflect.DeepEqual(got, []int{rag.EmbedWaiting, rag.EmbedWaiting, rag.EmbedWaiting}) || len(docVectors(t, x, "vectors", city.ID)) != 0 {
		t.Errorf("states after the text changed: %v", got)
	}
}
