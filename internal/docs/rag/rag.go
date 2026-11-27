package rag

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// rag.db: the search index of the Docs projects, beside chats.db. Everything
// in it is derived from the sources' stored text, so it can be deleted at
// any time and is rebuilt at the next start. It has its own schema version:
// an older one is migrated in place (ragMigrations: vectors take hours to
// make again), one this build doesn't know is dropped and rebuilt.
//
// Keyword search is SQLite FTS5 with its English stemmer (porter
// unicode61), BM25 ranking, contentless (the text lives in chunks). Each row
// carries a scope column "p<project>0 d<source>0" that every query ANDs in,
// so a search reads only the project's rows: an UNINDEXED column or a JOIN
// would filter after scoring. The trailing 0 keeps the stemmer off the ids:
// porter cuts endings like -e and -ed off hex ids (…b8ce → …b8c), and two
// ids could then share a token; no porter rule ends in a digit.
//
// A chunk is searched with its text, its head (the source's title and the
// heading path) and its context (the FTS column ctx: the source's summary,
// chunks.ctx, searchContext; and the passage's own description, chunks.pctx,
// when its project describes passages); the model only ever reads the text.

const RagSchemaVersion = 4

// ragFTSTable is the keyword index; bm25 weighs its columns in keyword.
const ragFTSTable = `CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
	text, head, ctx, scope,
	content='', contentless_delete=1,
	tokenize='porter unicode61 remove_diacritics 2'
);`

// ragSchema is the whole schema, made with IF NOT EXISTS so that running it
// on an older file adds what is new; ragMigrations change what exists.
const ragSchema = `
-- One row per source that is in the index or waiting for it.
CREATE TABLE IF NOT EXISTS indexed (
	doc_id     TEXT PRIMARY KEY,             -- project_docs.id in chats.db
	project_id TEXT NOT NULL,
	state      TEXT NOT NULL,                -- queued, ready or error
	sig        TEXT NOT NULL DEFAULT '',     -- what was indexed (indexSig): another one re-indexes
	chunks     INTEGER NOT NULL DEFAULT 0,
	error      TEXT NOT NULL DEFAULT '',
	queued_at  INTEGER NOT NULL DEFAULT 0,   -- order of the queue; a newer one supersedes a run in progress
	updated_at INTEGER NOT NULL,
	name       TEXT NOT NULL DEFAULT ''      -- v3: the source's name the rows were made with (heads, embedding inputs)
);
CREATE INDEX IF NOT EXISTS indexed_queue ON indexed(state, queued_at);
CREATE INDEX IF NOT EXISTS indexed_project ON indexed(project_id);
CREATE TABLE IF NOT EXISTS chunks (
	id         INTEGER PRIMARY KEY,          -- the FTS rowid, and the vector's key
	doc_id     TEXT NOT NULL,
	project_id TEXT NOT NULL,
	seq        INTEGER NOT NULL,             -- order in the source: its neighbours are seq ± 1
	section    TEXT NOT NULL DEFAULT '',     -- heading path
	lead       TEXT NOT NULL DEFAULT '',     -- a cut table's header rows, repeated
	page       INTEGER NOT NULL DEFAULT 0,
	page_to    INTEGER NOT NULL DEFAULT 0,
	char_start INTEGER NOT NULL,             -- byte offsets in the source's text: text = its [char_start, char_end)
	char_end   INTEGER NOT NULL,
	tokens     INTEGER NOT NULL,
	text       TEXT NOT NULL,
	embedded   INTEGER NOT NULL DEFAULT 0,   -- embed*: 1 once its vector is stored; 0 and 3 are the embedding work list
	ctx        TEXT NOT NULL DEFAULT '',     -- v3: what search reads with it besides its text (ragChunk.Ctx)
	pctx       TEXT NOT NULL DEFAULT ''      -- v4: the passage's own description (ragChunk.PCtx)
);
CREATE INDEX IF NOT EXISTS chunks_doc ON chunks(doc_id, seq);
CREATE INDEX IF NOT EXISTS chunks_project ON chunks(project_id);
` + ragFTSTable + `
-- v2: the embedding queue (chunks.embedded = 0) by project, and the vectors.
CREATE INDEX IF NOT EXISTS chunks_pending ON chunks(embedded, project_id);
CREATE TABLE IF NOT EXISTS vectors (
	chunk_id   INTEGER PRIMARY KEY,          -- chunks.id; goes in the same transaction as its chunk
	project_id TEXT NOT NULL,
	doc_id     TEXT NOT NULL,
	model      TEXT NOT NULL,                -- the embedder's modelID: vectors of two models are never compared
	vec        BLOB NOT NULL                 -- float32 little-endian, length 1
);
CREATE INDEX IF NOT EXISTS vectors_project ON vectors(project_id, model);
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,                  -- embed_model: whose vectors these are; reembed: chunks when it changed
	value TEXT NOT NULL
);
-- v3: a chunk's new vector while its old one is still searched (embedStaged),
-- until its whole source has new ones (swapVectors).
CREATE TABLE IF NOT EXISTS vectors_next (
	chunk_id   INTEGER PRIMARY KEY,
	project_id TEXT NOT NULL,
	doc_id     TEXT NOT NULL,
	model      TEXT NOT NULL,
	vec        BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS vectors_next_doc ON vectors_next(doc_id);
`

// ragMigrations[v] brings a file of version v-1 to v, after ragSchema has
// added the new tables and indexes. v2 needs nothing more: chunks.embedded
// was there, all 0.
var ragMigrations = map[int]func(*sql.Tx) error{3: migrateRAGv3, 4: migrateRAGv4}

// migrateRAGv4 adds chunks.pctx; no passage has a description yet.
func migrateRAGv4(tx *sql.Tx) error {
	_, err := tx.Exec(`ALTER TABLE chunks ADD COLUMN pctx TEXT NOT NULL DEFAULT ''`)
	return err
}

// migrateRAGv3 adds chunks.ctx and indexed.name and gives the keyword index
// its ctx column. A virtual table can't be altered, so it is made anew and
// filled from the chunks with the heads they had (the name is the last part
// of a v2 sig); the vectors stay.
func migrateRAGv3(tx *sql.Tx) error {
	for _, q := range []string{`ALTER TABLE chunks ADD COLUMN ctx TEXT NOT NULL DEFAULT ''`, `ALTER TABLE indexed ADD COLUMN name TEXT NOT NULL DEFAULT ''`,
		`DROP TABLE chunks_fts`, ragFTSTable} {
		if _, err := tx.Exec(q); err != nil {
			return err
		}
	}
	rows, err := tx.Query(`SELECT doc_id, sig FROM indexed`)
	if err != nil {
		return err
	}
	names := map[string]string{}
	for rows.Next() {
		var id, sig string
		if err := rows.Scan(&id, &sig); err != nil {
			rows.Close()
			return err
		}
		names[id] = SigName(sig)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for id, name := range names {
		if _, err := tx.Exec(`UPDATE indexed SET name = ? WHERE doc_id = ?`, name, id); err != nil {
			return err
		}
	}
	type row struct {
		id                          int64
		doc, project, section, lead string
		text                        string
	}
	n := 0
	for after := int64(-1); ; {
		rows, err := tx.Query(`SELECT id, doc_id, project_id, section, lead, text FROM chunks WHERE id > ? ORDER BY id LIMIT 500`, after)
		if err != nil {
			return err
		}
		var batch []row
		for rows.Next() {
			var r row
			if err := rows.Scan(&r.id, &r.doc, &r.project, &r.section, &r.lead, &r.text); err != nil {
				rows.Close()
				return err
			}
			batch = append(batch, r)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, r := range batch {
			c := RagChunk{Section: r.section, Lead: r.lead, Text: r.text}
			if _, err := tx.Exec(`INSERT INTO chunks_fts (rowid, text, head, ctx, scope) VALUES (?, ?, ?, '', ?)`,
				r.id, ChunkBody(c), ChunkHead(DocTitle(names[r.doc]), r.section), ScopeProject(r.project)+" "+ScopeDoc(r.doc)); err != nil {
				return err
			}
		}
		after, n = batch[len(batch)-1].id, n+len(batch)
	}
	log.Printf("docs: search index: keyword rows of %d passages made again for v3", n)
	return nil
}

// chunks.embedded values. A source whose chunks' inputs change while they
// have vectors (its summary arrived, it was renamed) keeps those vectors in
// search until all of its new ones are made (embedRenew → embedStaged), then
// they are swapped in one transaction: a source is never half old, half new.
const (
	EmbedWaiting = 0
	EmbedDone    = 1
	EmbedSkipped = 2 // the embedder refused it even cut short: keyword search only
	EmbedRenew   = 3 // its vector is of an older input, still searched; a new one is wanted
	EmbedStaged  = 4 // its new vector waits in vectors_next for the rest of its source's
)

// Index states of a source.
const (
	IdxQueued   = "queued"
	idxIndexing = "indexing" // only in memory: the worker is at it
	IdxReady    = "ready"
	IdxError    = "error"
)

// RagIndex is rag.db.
type RagIndex struct {
	Db   *sql.DB
	path string
	// wmu serializes writes: SQLite has one writer, and a read that turns
	// into a write inside a transaction could fail instead of waiting.
	wmu      sync.Mutex
	lastQ    int64
	Progress struct {
		sync.Mutex
		Doc         string
		done, total int
	}
	// Vectors is vector search; nil without an embedder (keyword only).
	Vectors vectorIndex
	// Rerank orders candidates with a cross-encoder; nil: fusion order.
	Rerank Reranker
	// RerankLimit is how long reranking may take in a chat (0:
	// rerankBudget), rerankTop how many candidates it reads (0:
	// ragRerankTop): docs.rerank_seconds and docs.rerank_top.
	RerankLimit time.Duration
	RerankTop   int
}

func RagPath(chatDB string) string { return filepath.Join(filepath.Dir(chatDB), "rag.db") }

// OpenRAG opens rag.db; one it can't use (damaged, another version) is
// deleted and made anew, since all of it can be rebuilt.
func OpenRAG(p string) (*RagIndex, error) {
	x, err := openRAGOnce(p)
	if err == nil {
		return x, nil
	}
	log.Printf("docs: %s: %v; rebuilding the search index", p, err)
	for _, f := range []string{p, p + "-wal", p + "-shm"} {
		if err := os.Remove(f); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
	}
	return openRAGOnce(p)
}

func openRAGOnce(p string) (*RagIndex, error) {
	q := url.Values{}
	for _, pr := range []string{"journal_mode(WAL)", "busy_timeout(10000)", "synchronous(NORMAL)"} {
		q.Add("_pragma", pr)
	}
	db, err := sql.Open("sqlite", "file:"+p+"?"+q.Encode())
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(4)
	var v int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&v); err != nil {
		db.Close()
		return nil, err
	}
	if v > RagSchemaVersion {
		db.Close()
		return nil, fmt.Errorf("schema v%d, this build has v%d", v, RagSchemaVersion)
	}
	if err := migrateRAG(db, v); err != nil {
		db.Close()
		return nil, err
	}
	_ = os.Chmod(p, 0o600)
	return &RagIndex{Db: db, path: p}, nil
}

// migrateRAG brings a file of version from (0: new) to ragSchemaVersion in
// one transaction.
func migrateRAG(db *sql.DB, from int) error {
	if from == RagSchemaVersion {
		_, err := db.Exec(ragSchema)
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(ragSchema); err != nil {
		return err
	}
	if from > 0 {
		for v := from + 1; v <= RagSchemaVersion; v++ {
			if m := ragMigrations[v]; m != nil {
				if err := m(tx); err != nil {
					return fmt.Errorf("migrating to v%d: %w", v, err)
				}
			}
		}
		log.Printf("docs: search index migrated from v%d to v%d", from, RagSchemaVersion)
	}
	if _, err := tx.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, RagSchemaVersion)); err != nil {
		return err
	}
	return tx.Commit()
}

func (x *RagIndex) Close() error { return x.Db.Close() }

func ScopeProject(id string) string { return "p" + id + "0" }
func ScopeDoc(id string) string     { return "d" + id + "0" }

// IndexSig is what a source's index rows were made from: when it changes
// (its text, its name in every chunk's head, the chunker, the context its
// chunks are searched with, its passages' own descriptions: pctx is their
// ctxSig), it is re-indexed. Without either it is what v2 wrote, so an index
// made before contexts isn't redone for nothing.
func IndexSig(doc store.ProjectDoc, ctx, pctx string) string {
	s := fmt.Sprintf("v%d|%d|%s", ChunkerVersion, doc.TextSize, doc.Name)
	if ctx != "" {
		h := sha256.Sum256([]byte(ctx))
		s += sigCtxMark + hex.EncodeToString(h[:8])
	}
	if pctx != "" {
		s += SigPCtxMark + pctx
	}
	return s
}

// sigCtxMark and sigPCtxMark start a sig's context parts; a name can't hold
// a control character (cleanDocName).
const (
	sigCtxMark  = "\x1fctx:"
	SigPCtxMark = "\x1fpctx:"
)

// SigName is the source's name in a sig.
func SigName(sig string) string {
	sig, _, _ = strings.Cut(sig, "\x1f")
	if parts := strings.SplitN(sig, "|", 3); len(parts) == 3 {
		return parts[2]
	}
	return ""
}

// RagCtxTokens caps what a summary adds to each chunk's search inputs
// (summaries run ~120 estimated tokens): the reranker's input stays within
// its MaxTokens, and the chunk's own text, which comes last, is what a cut
// takes.
const RagCtxTokens = 200

// SearchContext is a source's summary as its chunks' search context: one
// paragraph of at most ragCtxTokens. It goes into the keyword index, the
// embedding and the reranker's input, never to the chat model.
func SearchContext(summary string) string {
	s := strings.Join(strings.Fields(summary), " ")
	if c := CutTokens(s, RagCtxTokens); len(c) < len(s) {
		if i := strings.LastIndexByte(c, ' '); i > len(c)/2 {
			c = c[:i]
		}
		s = c
	}
	return s
}

// FtsCtx is what the keyword index's ctx column holds for a chunk: the
// summary and the passage's own description.
func FtsCtx(c RagChunk) string { return JoinInput(c.Ctx, c.PCtx) }

// DocTitle is a source's name as the index's head column has it.
func DocTitle(name string) string {
	if ext := path.Ext(name); ext != "" && len(ext) <= 6 {
		name = strings.TrimSuffix(name, ext)
	}
	return name
}

func (x *RagIndex) Tx(fn func(*sql.Tx) error) error {
	x.wmu.Lock()
	defer x.wmu.Unlock()
	tx, err := x.Db.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		tx.Rollback()
		return err
	}
	return tx.Commit()
}

// Queue puts sources in the queue, after any already in it.
func (x *RagIndex) Queue(docs ...store.ProjectDoc) error {
	if len(docs) == 0 {
		return nil
	}
	return x.Tx(func(tx *sql.Tx) error {
		for _, d := range docs {
			at := max(time.Now().UnixNano(), x.lastQ+1)
			x.lastQ = at
			if _, err := tx.Exec(`INSERT INTO indexed (doc_id, project_id, state, queued_at, updated_at) VALUES (?, ?, ?, ?, ?)
				ON CONFLICT(doc_id) DO UPDATE SET state = excluded.state, error = '', queued_at = excluded.queued_at, updated_at = excluded.updated_at`,
				d.ID, d.ProjectID, IdxQueued, at, store.NowMs()); err != nil {
				return err
			}
		}
		return nil
	})
}

// Next is the oldest source in the queue.
func (x *RagIndex) Next() (id string, queuedAt int64, ok bool) {
	err := x.Db.QueryRow(`SELECT doc_id, queued_at FROM indexed WHERE state = ? ORDER BY queued_at LIMIT 1`, IdxQueued).Scan(&id, &queuedAt)
	return id, queuedAt, err == nil
}

// deleteChunks deletes chunks with their keywords and vectors.
func deleteChunks(tx *sql.Tx, where string, args ...any) error {
	if _, err := tx.Exec(`DELETE FROM chunks_fts WHERE rowid IN (SELECT id FROM chunks WHERE `+where+`)`, args...); err != nil {
		return err
	}
	for _, t := range []string{"vectors", "vectors_next"} {
		if _, err := tx.Exec(`DELETE FROM `+t+` WHERE chunk_id IN (SELECT id FROM chunks WHERE `+where+`)`, args...); err != nil {
			return err
		}
	}
	_, err := tx.Exec(`DELETE FROM chunks WHERE `+where, args...)
	return err
}

// Forget drops sources from the index and the queue.
func (x *RagIndex) Forget(ids ...string) error {
	if len(ids) == 0 {
		return nil
	}
	err := x.Tx(func(tx *sql.Tx) error {
		for _, id := range ids {
			if err := deleteChunks(tx, `doc_id = ?`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(`DELETE FROM indexed WHERE doc_id = ?`, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && x.Vectors != nil {
		err = x.Vectors.Delete(ids)
	}
	return err
}

// Store puts a source's chunks in the index as sig, if it is still in the
// Queue as it was when the worker took it (a source removed or changed
// meanwhile isn't stored). The FTS rows are written in the same
// transaction. When the chunks are the ones stored already and only their
// head or context changed, they are updated in place (updateChunks): their
// Keyword rows at once, their vectors renewed in the background while the
// old ones are still searched. Otherwise they are replaced.
func (x *RagIndex) Store(doc store.ProjectDoc, sig string, queuedAt int64, chunks []RagChunk) (bool, error) {
	stored := false
	err := x.Tx(func(tx *sql.Tx) error {
		var at int64
		var state, oldName string
		err := tx.QueryRow(`SELECT queued_at, state, name FROM indexed WHERE doc_id = ?`, doc.ID).Scan(&at, &state, &oldName)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if at != queuedAt || state != IdxQueued {
			return nil
		}
		old, err := storedChunks(tx, doc.ID)
		if err != nil {
			return err
		}
		if sameChunks(old, chunks) {
			err = x.updateChunks(tx, doc, oldName, old, chunks)
		} else {
			err = x.insertChunks(tx, doc, chunks)
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`UPDATE indexed SET state = ?, sig = ?, name = ?, chunks = ?, error = '', updated_at = ? WHERE doc_id = ?`,
			IdxReady, sig, doc.Name, len(chunks), store.NowMs(), doc.ID); err != nil {
			return err
		}
		stored = true
		return nil
	})
	return stored, err
}

// storedChunk is a chunk as the index has it.
type storedChunk struct {
	id       int64
	embedded int
	c        RagChunk
}

func storedChunks(tx *sql.Tx, docID string) ([]storedChunk, error) {
	rows, err := tx.Query(`SELECT id, embedded, seq, section, lead, page, page_to, char_start, char_end, tokens, text, ctx, pctx FROM chunks WHERE doc_id = ? ORDER BY seq`, docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []storedChunk
	for rows.Next() {
		var s storedChunk
		c := &s.c
		if err := rows.Scan(&s.id, &s.embedded, &c.Seq, &c.Section, &c.Lead, &c.Page, &c.PageTo, &c.Start, &c.End, &c.Tokens, &c.Text, &c.Ctx, &c.PCtx); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// sameChunks: the chunker made what the index holds, context aside.
func sameChunks(old []storedChunk, chunks []RagChunk) bool {
	if len(old) == 0 || len(old) != len(chunks) {
		return false
	}
	for i, o := range old {
		c := chunks[i]
		c.Ctx, c.PCtx = o.c.Ctx, o.c.PCtx
		if o.c != c {
			return false
		}
	}
	return true
}

// insertChunks replaces a source's chunks; they wait for their vectors.
func (x *RagIndex) insertChunks(tx *sql.Tx, doc store.ProjectDoc, chunks []RagChunk) error {
	if err := deleteChunks(tx, `doc_id = ?`, doc.ID); err != nil {
		return err
	}
	ins, err := tx.Prepare(`INSERT INTO chunks (doc_id, project_id, seq, section, lead, page, page_to, char_start, char_end, tokens, text, ctx, pctx) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer ins.Close()
	fts, err := tx.Prepare(`INSERT INTO chunks_fts (rowid, text, head, ctx, scope) VALUES (?, ?, ?, ?, ?)`)
	if err != nil {
		return err
	}
	defer fts.Close()
	scope := ScopeProject(doc.ProjectID) + " " + ScopeDoc(doc.ID)
	title := DocTitle(doc.Name)
	for i, c := range chunks {
		res, err := ins.Exec(doc.ID, doc.ProjectID, c.Seq, c.Section, c.Lead, c.Page, c.PageTo, c.Start, c.End, c.Tokens, c.Text, c.Ctx, c.PCtx)
		if err != nil {
			return err
		}
		id, _ := res.LastInsertId()
		if _, err := fts.Exec(id, ChunkBody(c), ChunkHead(title, c.Section), FtsCtx(c), scope); err != nil {
			return err
		}
		if i%64 == 0 {
			x.SetProgress(doc.ID, i, len(chunks))
		}
	}
	return nil
}

// updateChunks gives a source's chunks a new head or context in place. The
// Keyword rows change now. A chunk whose embedding input changed is
// renewed: its vector stays in search until the source's new ones are all
// made (embedRenew). A source still waiting for its first vectors has all of
// them made with the new input instead, so it never mixes the two.
func (x *RagIndex) updateChunks(tx *sql.Tx, doc store.ProjectDoc, oldName string, old []storedChunk, chunks []RagChunk) error {
	scope := ScopeProject(doc.ProjectID) + " " + ScopeDoc(doc.ID)
	title, oldTitle := DocTitle(doc.Name), DocTitle(oldName)
	waiting := false
	for _, o := range old {
		waiting = waiting || o.embedded == EmbedWaiting
	}
	for i, c := range chunks {
		o := old[i]
		if _, err := tx.Exec(`DELETE FROM chunks_fts WHERE rowid = ?`, o.id); err != nil {
			return err
		}
		head := ChunkHead(title, c.Section)
		if _, err := tx.Exec(`INSERT INTO chunks_fts (rowid, text, head, ctx, scope) VALUES (?, ?, ?, ?, ?)`, o.id, ChunkBody(c), head, FtsCtx(c), scope); err != nil {
			return err
		}
		next := o.embedded
		// A name the index doesn't know (a v2 row) counts as changed.
		if oldName == "" || EmbedInput(ChunkHead(oldTitle, o.c.Section), o.c) != EmbedInput(head, c) {
			switch {
			case o.embedded == EmbedSkipped:
			case waiting:
				next = EmbedWaiting
			default:
				next = EmbedRenew
			}
		}
		if _, err := tx.Exec(`UPDATE chunks SET ctx = ?, pctx = ?, embedded = ? WHERE id = ?`, c.Ctx, c.PCtx, next, o.id); err != nil {
			return err
		}
		if next != o.embedded || next == EmbedRenew {
			if _, err := tx.Exec(`DELETE FROM vectors_next WHERE chunk_id = ?`, o.id); err != nil {
				return err
			}
		}
		if next == EmbedWaiting && o.embedded != EmbedWaiting {
			if _, err := tx.Exec(`DELETE FROM vectors WHERE chunk_id = ?`, o.id); err != nil {
				return err
			}
		}
		if i%64 == 0 {
			x.SetProgress(doc.ID, i, len(chunks))
		}
	}
	return nil
}

// Fail records why a source couldn't be indexed, if it is still the run the
// worker took.
func (x *RagIndex) Fail(id string, queuedAt int64, sig, msg string) error {
	return x.Tx(func(tx *sql.Tx) error {
		_, err := tx.Exec(`UPDATE indexed SET state = ?, error = ?, sig = ?, updated_at = ? WHERE doc_id = ? AND queued_at = ? AND state = ?`,
			IdxError, msg, sig, store.NowMs(), id, queuedAt, IdxQueued)
		return err
	})
}

// Reset empties the index (Rebuild index).
func (x *RagIndex) Reset() error {
	err := x.Tx(func(tx *sql.Tx) error {
		for _, q := range []string{`DELETE FROM chunks_fts`, `DELETE FROM vectors`, `DELETE FROM vectors_next`, `DELETE FROM chunks`, `DELETE FROM indexed`, `DELETE FROM meta WHERE key = 'reembed'`} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		return nil
	})
	if err == nil && x.Vectors != nil {
		err = x.Vectors.Reset()
	}
	return err
}

func (x *RagIndex) SetProgress(doc string, done, total int) {
	x.Progress.Lock()
	x.Progress.Doc, x.Progress.done, x.Progress.total = doc, done, total
	x.Progress.Unlock()
}

// RagDocState is how far the index is with one source.
type RagDocState struct {
	State  string
	Pct    int
	Error  string
	Sig    string
	Chunks int
}

// States are the index states of a project's sources, or of every source
// with project "".
func (x *RagIndex) States(projectID string) (map[string]RagDocState, error) {
	q, args := `SELECT doc_id, state, error, sig, chunks FROM indexed`, []any{}
	if projectID != "" {
		q += ` WHERE project_id = ?`
		args = append(args, projectID)
	}
	rows, err := x.Db.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]RagDocState{}
	for rows.Next() {
		var id string
		var s RagDocState
		if err := rows.Scan(&id, &s.State, &s.Error, &s.Sig, &s.Chunks); err != nil {
			return nil, err
		}
		out[id] = s
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	x.Progress.Lock()
	if s, ok := out[x.Progress.Doc]; ok && s.State == IdxQueued && x.Progress.total > 0 {
		s.State, s.Pct = idxIndexing, x.Progress.done*100/x.Progress.total
		out[x.Progress.Doc] = s
	}
	x.Progress.Unlock()
	return out, nil
}

// RagStats is the index for admins. The embedding counts are over chunks:
// Embedded have a vector of the current model, Waiting are in the queue,
// Skipped the embedder refused; Renewing are embedded and searched while
// their new vectors are made (a summary arrived); Reembed is the chunk
// count when the embedder changed, until the queue is through them.
type RagStats struct {
	Sources  int   `json:"sources"`
	Chunks   int   `json:"chunks"`
	Queued   int   `json:"queued"`
	Errors   int   `json:"errors"`
	Bytes    int64 `json:"bytes"`
	Embedded int   `json:"embedded"`
	Waiting  int   `json:"waiting"`
	Skipped  int   `json:"skipped,omitempty"`
	Renewing int   `json:"renewing,omitempty"`
	Reembed  int   `json:"reembed,omitempty"`
}

func (x *RagIndex) Stats() (RagStats, error) {
	var s RagStats
	err := x.Db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(chunks), 0), COALESCE(SUM(state = 'queued'), 0), COALESCE(SUM(state = 'error'), 0) FROM indexed`).
		Scan(&s.Sources, &s.Chunks, &s.Queued, &s.Errors)
	if err == nil {
		err = x.Db.QueryRow(`SELECT COALESCE(SUM(embedded IN (?, ?, ?)), 0), COALESCE(SUM(embedded = ?), 0), COALESCE(SUM(embedded = ?), 0), COALESCE(SUM(embedded IN (?, ?)), 0) FROM chunks`,
			EmbedDone, EmbedRenew, EmbedStaged, EmbedWaiting, EmbedSkipped, EmbedRenew, EmbedStaged).
			Scan(&s.Embedded, &s.Waiting, &s.Skipped, &s.Renewing)
	}
	if err == nil && s.Waiting > 0 {
		s.Reembed, _ = strconv.Atoi(x.Meta("reembed"))
	}
	for _, f := range []string{x.path, x.path + "-wal"} {
		if fi, err := os.Stat(f); err == nil {
			s.Bytes += fi.Size()
		}
	}
	return s, err
}

// Meta reads a value of the meta table; "" when it isn't set.
func (x *RagIndex) Meta(key string) string {
	var v string
	_ = x.Db.QueryRow(`SELECT value FROM meta WHERE key = ?`, key).Scan(&v)
	return v
}

// RagHit is a chunk found by a search, with its source.
type RagHit struct {
	ID     int64
	DocID  string
	Seq    int
	Score  float64 // higher is better within one list
	Chunk  RagChunk
	Source string // the list it came from: keyword, vector
	Head   string // the source's title and the chunk's heading path, for the reranker
}

// RagScope is what a search may read: sources of one project, all of them
// checked by the chat's user. Every hit is checked against it again.
type RagScope struct {
	ProjectID string
	Docs      []string // the sources searched, in the project's order
	// Others are the project's indexed sources outside Docs (unchecked):
	// a query leaves them out with NOT when that is shorter.
	Others []string
}

func (s RagScope) has(doc string) bool {
	for _, d := range s.Docs {
		if d == doc {
			return true
		}
	}
	return false
}

// maxQueryTerms bounds a keyword query: OR-ing many words scores most rows.
const maxQueryTerms = 16

// stopWords are left out of keyword queries: they match nearly every chunk
// and cost the most time (and words that ask rather than say what about).
var stopWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a about above after again against all also am an and any are as at be because been before being below between both
		but by can could did do does doing done down during each few for from further had has have having he her here hers herself him himself his how
		i if in into is it its itself just me more most my myself no nor not now of off on once only or other our ours ourselves out over own same she
		should so some such than that the their theirs them themselves then there these they this those through to too under until up very was we were
		what when where which while who whom why will with would you your yours yourself yourselves
		please tell explain describe give show say says said know think want like need really could would shall may might must let get got
		document documents doc docs source sources file files text passage passages pdf`) {
		m[w] = true
	}
	return m
}()

// RagTerms are the words of a question a keyword search looks for: letters
// and digits split like FTS5's unicode61 does, lower case, without stop
// words, single letters and repeats; the longest maxQueryTerms when more.
func RagTerms(s string) []string {
	var words []string
	seen := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if seen[w] || stopWords[w] || (len([]rune(w)) < 2 && !unicode.IsDigit([]rune(w)[0])) {
			continue
		}
		seen[w] = true
		words = append(words, w)
	}
	if len(words) <= maxQueryTerms {
		return words
	}
	keep := append([]string(nil), words...)
	sort.SliceStable(keep, func(i, j int) bool { return len([]rune(keep[i])) > len([]rune(keep[j])) })
	in := map[string]bool{}
	for _, w := range keep[:maxQueryTerms] {
		in[w] = true
	}
	out := words[:0]
	for _, w := range words {
		if in[w] {
			out = append(out, w)
		}
	}
	return out
}

// FtsString quotes a word as an FTS5 string, so nothing in it is syntax.
func FtsString(s string) string { return `"` + strings.ReplaceAll(s, `"`, `""`) + `"` }

func ftsOr(words []string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = FtsString(w)
	}
	return "(" + strings.Join(q, " OR ") + ")"
}

// ftsQuery is the MATCH expression for terms within scope, in the text, the
// head and with withCtx the context; "" when there's nothing to look for or
// nowhere to look.
func ftsQuery(terms []string, scope RagScope, withCtx bool) string {
	if len(terms) == 0 || len(scope.Docs) == 0 || scope.ProjectID == "" {
		return ""
	}
	cols := `{text head}`
	if withCtx {
		cols = `{text head ctx}`
	}
	words := cols + ` : ` + ftsOr(terms)
	docTokens := func(ids []string) []string {
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = ScopeDoc(id)
		}
		return out
	}
	switch {
	case len(scope.Others) == 0:
		return `scope : ` + FtsString(ScopeProject(scope.ProjectID)) + ` AND ` + words
	case len(scope.Docs) <= len(scope.Others):
		return `scope : ` + ftsOr(docTokens(scope.Docs)) + ` AND ` + words
	default:
		return `(scope : ` + FtsString(ScopeProject(scope.ProjectID)) + ` AND ` + words + `) NOT scope : ` + ftsOr(docTokens(scope.Others))
	}
}

// Keyword finds the k best chunks for terms within scope (BM25; the head,
// title and heading path, counts twice the text, the context once). Without
// withCtx the context column is neither matched nor scored: the search as it
// was before contexts (the eval's "without added context").
func (x *RagIndex) Keyword(terms []string, scope RagScope, k int, withCtx bool) ([]RagHit, error) {
	q := ftsQuery(terms, scope, withCtx)
	if q == "" {
		return nil, nil
	}
	ctxWeight := 0.0
	if withCtx {
		ctxWeight = 1.0
	}
	rows, err := x.Db.Query(`SELECT c.id, c.doc_id, c.seq, c.section, c.lead, c.page, c.page_to, c.char_start, c.char_end, c.tokens, c.text, c.ctx, c.pctx, s.rank
		FROM (SELECT rowid AS id, bm25(chunks_fts, 1.0, 2.0, ?, 0.0) AS rank FROM chunks_fts WHERE chunks_fts MATCH ? ORDER BY rank LIMIT ?) s
		JOIN chunks c ON c.id = s.id ORDER BY s.rank, c.id`, ctxWeight, q, k)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RagHit
	for rows.Next() {
		var h RagHit
		var rank float64
		c := &h.Chunk
		if err := rows.Scan(&h.ID, &h.DocID, &c.Seq, &c.Section, &c.Lead, &c.Page, &c.PageTo, &c.Start, &c.End, &c.Tokens, &c.Text, &c.Ctx, &c.PCtx, &rank); err != nil {
			return nil, err
		}
		if !scope.has(h.DocID) {
			continue
		}
		h.Seq, h.Score, h.Source = c.Seq, -rank, "keyword"
		out = append(out, h)
	}
	return out, rows.Err()
}

// chunksAt reads a source's chunks by position.
func (x *RagIndex) chunksAt(docID string, seqs []int) (map[int]RagHit, error) {
	out := map[int]RagHit{}
	if len(seqs) == 0 {
		return out, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(seqs)), ",")
	args := []any{docID}
	for _, s := range seqs {
		args = append(args, s)
	}
	rows, err := x.Db.Query(`SELECT id, seq, section, lead, page, page_to, char_start, char_end, tokens, text FROM chunks WHERE doc_id = ? AND seq IN (`+ph+`)`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		h := RagHit{DocID: docID}
		c := &h.Chunk
		if err := rows.Scan(&h.ID, &c.Seq, &c.Section, &c.Lead, &c.Page, &c.PageTo, &c.Start, &c.End, &c.Tokens, &c.Text); err != nil {
			return nil, err
		}
		h.Seq = c.Seq
		out[c.Seq] = h
	}
	return out, rows.Err()
}

// EstimateTokens is a rough token count, the same as the browser's
// (docread.js): about 4 Latin characters, 2.6 other alphabetic ones or one
// CJK character per token, and one per digit. It errs high.
func EstimateTokens(s string) int {
	var a, d, o, c float64
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
			d++
		case r < 0x80:
			a++
		case r < 0x3000:
			o++
		default:
			c++
		}
	}
	return int(a/4 + d + o/2.6 + c*1.1 + 0.999)
}

// ChunkCounts are the chunks of some sources: how many have a vector, a
// search context (their source's summary or their own description), a
// vector made with it, and a new vector on the way; described have their
// own description.
type ChunkCounts struct {
	Chunks, Embedded, WithCtx, VecCtx, Renewing, Described int
}

func (x *RagIndex) ProjectChunks(docs []string) ChunkCounts {
	var out ChunkCounts
	for _, id := range docs {
		var c ChunkCounts
		if x.Db.QueryRow(`SELECT COUNT(*), COALESCE(SUM(embedded IN (?, ?, ?)), 0), COALESCE(SUM(ctx != '' OR pctx != ''), 0), COALESCE(SUM((ctx != '' OR pctx != '') AND embedded = ?), 0),
			COALESCE(SUM(embedded IN (?, ?)), 0), COALESCE(SUM(pctx != ''), 0) FROM chunks WHERE doc_id = ?`, EmbedDone, EmbedRenew, EmbedStaged, EmbedDone, EmbedRenew, EmbedStaged, id).
			Scan(&c.Chunks, &c.Embedded, &c.WithCtx, &c.VecCtx, &c.Renewing, &c.Described) == nil {
			out.Chunks, out.Embedded, out.WithCtx, out.VecCtx, out.Renewing = out.Chunks+c.Chunks, out.Embedded+c.Embedded, out.WithCtx+c.WithCtx, out.VecCtx+c.VecCtx, out.Renewing+c.Renewing
			out.Described += c.Described
		}
	}
	return out
}
