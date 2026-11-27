package rag

import (
	"container/list"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// Vector search over rag.db: every chunk's embedding is a float32 BLOB in
// the vectors table, deleted with its chunk in one transaction. A search
// embeds the question and compares it with every vector of the project's
// searched sources (exact, in Go: a project of 50k chunks is ~10 ms); the
// project's vectors stay in RAM, least recently used out first, dropped
// whenever its vectors change.
//
// The embedding queue is chunks.embedded = 0, worked by one goroutine
// (embedWorker) in batches, the project with the fewest waiting first.
// While the embedder is down or loading it waits and tries again; a
// changed embedder deletes every vector and queues every chunk again.
// Until all of a search's sources are embedded with the current model the
// search is keyword only: vectors of two models are never mixed, and
// fusion isn't skewed towards the sources that happen to be done.
//
// Chunks whose input changed while they have vectors (embedRenew: their
// source's summary arrived or went, or it was renamed) come after the
// waiting ones. Their old vectors stay in search; the new ones wait in
// vectors_next and replace a source's all at once (swapVectors). A vector
// is stored only for the input it was made from (the chunk's ctx and its
// source's name as the index has them), so one made from an input that
// changed meanwhile is dropped and made again.

// Embedder makes vectors (embedClient; tests use their own).
type Embedder interface {
	ModelID() string
	Ready() error
	Embed(ctx context.Context, texts []string, query bool) ([][]float32, error)
}

var (
	EmbedBatch     = 32
	EmbedReadyPoll = 2 * time.Second
	EmbedBackoff   = []time.Duration{2 * time.Second, 5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute}
)

const vecCacheBytes = 256 << 20

// StageSkipped is why a search stage didn't run; the search goes on
// without it and says so.
type StageSkipped struct{ why string }

func (e StageSkipped) Error() string { return e.why }

// VecIndex is the vectorIndex of rag.db.
type VecIndex struct {
	x    *RagIndex
	Emb  Embedder
	Wake chan struct{}

	Mu    sync.Mutex
	Sets  map[string]*vecSet // by project
	lru   *list.List         // project ids, most recent first
	Bytes int64
	Limit int64
	epoch uint64 // bumped by every change, so a load that raced one isn't kept

	smu   sync.Mutex
	state string // what the worker waits for, for the status
}

// vecSet is a project's vectors in RAM.
type vecSet struct {
	ids   []int64
	docs  []string
	data  []float32 // len(ids) × dims
	dims  int
	bytes int64
	elem  *list.Element
}

func NewVecIndex(x *RagIndex, emb Embedder) *VecIndex {
	return &VecIndex{x: x, Emb: emb, Wake: make(chan struct{}, 1), Sets: map[string]*vecSet{}, lru: list.New(), Limit: vecCacheBytes}
}

func (v *VecIndex) Kick() {
	select {
	case v.Wake <- struct{}{}:
	default:
	}
}

// Add is called when a source's chunks were stored: its project's vectors
// changed, and the queue has work.
func (v *VecIndex) Add(_ context.Context, docID string) error {
	var project string
	if err := v.x.Db.QueryRow(`SELECT project_id FROM indexed WHERE doc_id = ?`, docID).Scan(&project); err == nil {
		v.DropProjects(project)
	} else {
		v.drop([]string{docID}, false)
	}
	v.Kick()
	return nil
}

func (v *VecIndex) Delete(docIDs []string) error {
	v.drop(docIDs, false)
	return nil
}

func (v *VecIndex) Reset() error {
	v.drop(nil, true)
	return nil
}

// drop forgets the cached sets holding any of docs (all of them with all).
func (v *VecIndex) drop(docs []string, all bool) {
	gone := map[string]bool{}
	for _, d := range docs {
		gone[d] = true
	}
	v.Mu.Lock()
	defer v.Mu.Unlock()
	v.epoch++
	for p, s := range v.Sets {
		hit := all
		for i := 0; !hit && i < len(s.docs); i++ {
			hit = gone[s.docs[i]]
		}
		if hit {
			v.evictLocked(p)
		}
	}
}

func (v *VecIndex) DropProjects(projects ...string) {
	v.Mu.Lock()
	defer v.Mu.Unlock()
	v.epoch++
	for _, p := range projects {
		v.evictLocked(p)
	}
}

func (v *VecIndex) evictLocked(project string) {
	if s := v.Sets[project]; s != nil {
		v.lru.Remove(s.elem)
		v.Bytes -= s.bytes
		delete(v.Sets, project)
	}
}

// set is a project's vectors of the current model, from RAM or rag.db.
func (v *VecIndex) set(project, model string, dims int) (*vecSet, error) {
	v.Mu.Lock()
	if s := v.Sets[project]; s != nil {
		v.lru.MoveToFront(s.elem)
		v.Mu.Unlock()
		return s, nil
	}
	epoch := v.epoch
	v.Mu.Unlock()
	s, err := v.x.loadVectors(project, model, dims)
	if err != nil {
		return nil, err
	}
	v.Mu.Lock()
	defer v.Mu.Unlock()
	if v.epoch == epoch && v.Sets[project] == nil && s.bytes <= v.Limit {
		s.elem = v.lru.PushFront(project)
		v.Sets[project] = s
		v.Bytes += s.bytes
		for v.Bytes > v.Limit {
			v.evictLocked(v.lru.Back().Value.(string))
		}
	}
	return s, nil
}

// Search returns the k chunks of scope nearest the query. It is skipped
// (stageSkipped) while the embedder can't answer or a searched source is
// still waiting for vectors.
func (v *VecIndex) Search(ctx context.Context, query string, scope RagScope, k int) ([]RagHit, error) {
	if err := v.Emb.Ready(); err != nil {
		return nil, StageSkipped{"the embedder isn't ready"}
	}
	waiting, err := v.x.waitingDocs(scope.ProjectID)
	if err != nil {
		return nil, err
	}
	for _, d := range scope.Docs {
		if waiting[d] {
			return nil, StageSkipped{"some sources are still being embedded"}
		}
	}
	model := v.Emb.ModelID()
	dims := modelDims(model)
	q, err := v.Emb.Embed(ctx, []string{query}, true)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, StageSkipped{"the embedder failed: " + err.Error()}
	}
	if len(q) != 1 || len(q[0]) != dims {
		return nil, StageSkipped{"the embedder sent no usable vector"}
	}
	s, err := v.set(scope.ProjectID, model, dims)
	if err != nil {
		return nil, err
	}
	ids, scores := nearest(s, q[0], scope, k)
	return v.x.chunksByID(ids, scores)
}

// nearest is the k vectors of s with the highest dot product with q (all
// are length 1: the cosine), among scope's sources.
func nearest(s *vecSet, q []float32, scope RagScope, k int) ([]int64, []float64) {
	in := make(map[string]bool, len(scope.Docs))
	for _, d := range scope.Docs {
		in[d] = true
	}
	type scored struct {
		i int
		s float32
	}
	var all []scored
	for i := range s.ids {
		if !in[s.docs[i]] {
			continue
		}
		all = append(all, scored{i, Dot(q, s.data[i*s.dims:(i+1)*s.dims])})
	}
	sort.Slice(all, func(a, b int) bool {
		if all[a].s != all[b].s {
			return all[a].s > all[b].s
		}
		return s.ids[all[a].i] < s.ids[all[b].i]
	})
	if len(all) > k {
		all = all[:k]
	}
	ids, scores := make([]int64, len(all)), make([]float64, len(all))
	for j, a := range all {
		ids[j], scores[j] = s.ids[a.i], float64(a.s)
	}
	return ids, scores
}

func Dot(a, b []float32) float32 {
	var s0, s1, s2, s3 float32
	i := 0
	for ; i+4 <= len(a); i += 4 {
		s0 += a[i] * b[i]
		s1 += a[i+1] * b[i+1]
		s2 += a[i+2] * b[i+2]
		s3 += a[i+3] * b[i+3]
	}
	for ; i < len(a); i++ {
		s0 += a[i] * b[i]
	}
	return s0 + s1 + s2 + s3
}

// modelDims is the vector length a modelID names.
func modelDims(model string) int {
	i := strings.LastIndexByte(model, '/')
	n, _ := strconv.Atoi(model[i+1:])
	return n
}

func EncodeVec(v []float32) []byte {
	b := make([]byte, 4*len(v))
	for i, f := range v {
		binary.LittleEndian.PutUint32(b[4*i:], math.Float32bits(f))
	}
	return b
}

// loadVectors reads a project's vectors of model; ones of another length
// are left out.
func (x *RagIndex) loadVectors(project, model string, dims int) (*vecSet, error) {
	rows, err := x.Db.Query(`SELECT chunk_id, doc_id, vec FROM vectors WHERE project_id = ? AND model = ? ORDER BY chunk_id`, project, model)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	s := &vecSet{dims: dims}
	for rows.Next() {
		var id int64
		var doc string
		var b []byte
		if err := rows.Scan(&id, &doc, &b); err != nil {
			return nil, err
		}
		if len(b) != 4*dims {
			continue
		}
		s.ids = append(s.ids, id)
		s.docs = append(s.docs, doc)
		for i := 0; i < dims; i++ {
			s.data = append(s.data, math.Float32frombits(binary.LittleEndian.Uint32(b[4*i:])))
		}
	}
	s.bytes = int64(len(s.data))*4 + int64(len(s.ids))*40
	return s, rows.Err()
}

// waitingDocs are a project's sources with chunks still waiting for a
// vector.
func (x *RagIndex) waitingDocs(project string) (map[string]bool, error) {
	rows, err := x.Db.Query(`SELECT DISTINCT doc_id FROM chunks WHERE embedded = ? AND project_id = ?`, EmbedWaiting, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out[d] = true
	}
	return out, rows.Err()
}

// chunksByID reads chunks as hits, in the order of ids.
func (x *RagIndex) chunksByID(ids []int64, scores []float64) ([]RagHit, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(ids)), ",")
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	rows, err := x.Db.Query(`SELECT id, doc_id, seq, section, lead, page, page_to, char_start, char_end, tokens, text, ctx, pctx FROM chunks WHERE id IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	byID := map[int64]RagHit{}
	for rows.Next() {
		var h RagHit
		c := &h.Chunk
		if err := rows.Scan(&h.ID, &h.DocID, &c.Seq, &c.Section, &c.Lead, &c.Page, &c.PageTo, &c.Start, &c.End, &c.Tokens, &c.Text, &c.Ctx, &c.PCtx); err != nil {
			return nil, err
		}
		h.Seq, h.Source = c.Seq, "vector"
		byID[h.ID] = h
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]RagHit, 0, len(ids))
	for i, id := range ids {
		if h, ok := byID[id]; ok {
			h.Score = scores[i]
			out = append(out, h)
		}
	}
	return out, nil
}

// PendingChunk is a chunk waiting for its vector: State is embedWaiting or
// embedRenew, Name its source's name as the index has it.
type PendingChunk struct {
	ID      int64
	DocID   string
	Project string
	Name    string
	State   int
	Chunk   RagChunk
}

// Pending is the next batch to embed: chunks of the project with the
// fewest waiting, in their order; chunks to renew only when none waits
// (those still have vectors, the waiting ones keep their projects' search
// keyword only).
func (x *RagIndex) Pending(n int) ([]PendingChunk, error) {
	for _, state := range []int{EmbedWaiting, EmbedRenew} {
		var project string
		err := x.Db.QueryRow(`SELECT c.project_id FROM chunks c JOIN indexed i ON i.doc_id = c.doc_id WHERE c.embedded = ? GROUP BY c.project_id ORDER BY COUNT(*), MIN(c.id) LIMIT 1`, state).Scan(&project)
		if errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		rows, err := x.Db.Query(`SELECT c.id, c.doc_id, i.name, c.section, c.lead, c.text, c.ctx, c.pctx FROM chunks c JOIN indexed i ON i.doc_id = c.doc_id
			WHERE c.embedded = ? AND c.project_id = ? ORDER BY c.id LIMIT ?`, state, project, n)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		var out []PendingChunk
		for rows.Next() {
			p := PendingChunk{Project: project, State: state}
			if err := rows.Scan(&p.ID, &p.DocID, &p.Name, &p.Chunk.Section, &p.Chunk.Lead, &p.Chunk.Text, &p.Chunk.Ctx, &p.Chunk.PCtx); err != nil {
				return nil, err
			}
			out = append(out, p)
		}
		return out, rows.Err()
	}
	return nil, nil
}

// StoreVectors keeps the vectors of chunks that still exist, still wait and
// still have the input they were made from (a source indexed again
// meanwhile has new chunks, or a new context or name). A renewed chunk's
// vector is staged; a source whose renewed chunks are all staged swaps them
// in. changed reports whether searched vectors changed.
func (x *RagIndex) StoreVectors(batch []PendingChunk, vecs [][]float32, model string) (changed bool, err error) {
	err = x.Tx(func(tx *sql.Tx) error {
		if cur := txMeta(tx, "embed_model"); cur != model {
			return fmt.Errorf("the embedder changed to %s", cur)
		}
		renewed := map[string]bool{}
		for i, p := range batch {
			table, next := "vectors", EmbedDone
			if p.State == EmbedRenew {
				table, next = "vectors_next", EmbedStaged
			}
			res, err := tx.Exec(`INSERT OR REPLACE INTO `+table+` (chunk_id, project_id, doc_id, model, vec) SELECT c.id, c.project_id, c.doc_id, ?, ?
				FROM chunks c JOIN indexed i ON i.doc_id = c.doc_id WHERE c.id = ? AND c.embedded = ? AND c.ctx = ? AND c.pctx = ? AND i.name = ?`,
				model, EncodeVec(vecs[i]), p.ID, p.State, p.Chunk.Ctx, p.Chunk.PCtx, p.Name)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n == 0 {
				continue
			}
			if _, err := tx.Exec(`UPDATE chunks SET embedded = ? WHERE id = ?`, next, p.ID); err != nil {
				return err
			}
			if p.State == EmbedRenew {
				renewed[p.DocID] = true
			} else {
				changed = true
			}
		}
		for doc := range renewed {
			did, err := swapVectors(tx, doc)
			if err != nil {
				return err
			}
			changed = changed || did
		}
		return nil
	})
	return changed, err
}

// swapVectors puts a source's staged vectors in search once none of its
// chunks waits to be renewed; a chunk the embedder refused on renewal loses
// its old vector (keyword search still finds it).
func swapVectors(tx *sql.Tx, docID string) (bool, error) {
	var left int
	if err := tx.QueryRow(`SELECT COUNT(*) FROM chunks WHERE doc_id = ? AND embedded = ?`, docID, EmbedRenew).Scan(&left); err != nil || left > 0 {
		return false, err
	}
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM vectors WHERE chunk_id IN (SELECT id FROM chunks WHERE doc_id = ? AND embedded = ?)`, []any{docID, EmbedSkipped}},
		{`INSERT OR REPLACE INTO vectors (chunk_id, project_id, doc_id, model, vec) SELECT chunk_id, project_id, doc_id, model, vec FROM vectors_next WHERE doc_id = ?`, []any{docID}},
		{`DELETE FROM vectors_next WHERE doc_id = ?`, []any{docID}},
		{`UPDATE chunks SET embedded = ? WHERE doc_id = ? AND embedded = ?`, []any{EmbedDone, docID, EmbedStaged}},
	} {
		if _, err := tx.Exec(q.sql, q.args...); err != nil {
			return false, err
		}
	}
	return true, nil
}

// SkipChunks takes chunks the embedder refuses off the queue; changed:
// a source's renewed vectors were swapped in.
func (x *RagIndex) SkipChunks(ps ...PendingChunk) (changed bool, err error) {
	err = x.Tx(func(tx *sql.Tx) error {
		for _, p := range ps {
			res, err := tx.Exec(`UPDATE chunks SET embedded = ? WHERE id = ? AND embedded = ?`, EmbedSkipped, p.ID, p.State)
			if err != nil {
				return err
			}
			if n, _ := res.RowsAffected(); n > 0 && p.State == EmbedRenew {
				did, err := swapVectors(tx, p.DocID)
				if err != nil {
					return err
				}
				changed = changed || did
			}
		}
		return nil
	})
	return changed, err
}

func txMeta(tx *sql.Tx, key string) string {
	var v string
	_ = tx.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	return v
}

// UseEmbedModel makes model the one whose vectors the index holds. Another
// model's are deleted and every chunk queued again; n is how many.
func (x *RagIndex) UseEmbedModel(model string) (n int, err error) {
	err = x.Tx(func(tx *sql.Tx) error {
		cur := txMeta(tx, "embed_model")
		if cur == model {
			return nil
		}
		if cur != "" {
			for _, q := range []string{`DELETE FROM vectors`, `DELETE FROM vectors_next`} {
				if _, err := tx.Exec(q); err != nil {
					return err
				}
			}
			res, err := tx.Exec(`UPDATE chunks SET embedded = ?`, EmbedWaiting)
			if err != nil {
				return err
			}
			m, _ := res.RowsAffected()
			n = int(m)
			if _, err := tx.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES ('reembed', ?)`, strconv.Itoa(n)); err != nil {
				return err
			}
		}
		_, err := tx.Exec(`INSERT OR REPLACE INTO meta (key, value) VALUES ('embed_model', ?)`, model)
		return err
	})
	return n, err
}

// embedState is what the embedding queue waits for, for the status.
func (v *VecIndex) SetState(s string) {
	v.smu.Lock()
	v.state = s
	v.smu.Unlock()
}

func (v *VecIndex) WaitingFor() string {
	v.smu.Lock()
	defer v.smu.Unlock()
	return v.state
}

// EmbedWaitText is why the queue waits, as the status line says it.
func EmbedWaitText(err error) string {
	var ee *tika.ExtractError
	if errors.As(err, &ee) {
		return strings.TrimSuffix(strings.TrimSuffix(ee.Msg, " Try again in a moment."), ".")
	}
	return err.Error()
}
