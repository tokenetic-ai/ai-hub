package rag

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// wordSize counts tokens as words, so the fixtures' sizes are easy to see.
var wordSize = ChunkSize{Target: 40, Min: 10, Count: func(s string) int { return len(strings.Fields(s)) }}

func repeatWord(n int, w string) string { return strings.TrimSpace(strings.Repeat(w+" ", n)) }

func openTestRAG(t *testing.T) *RagIndex {
	t.Helper()
	x, err := OpenRAG(filepath.Join(t.TempDir(), "rag.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	return x
}

// indexText puts a source's text in the index as the worker would.
func indexText(t *testing.T, x *RagIndex, doc store.ProjectDoc, text string, size ChunkSize) []RagChunk {
	t.Helper()
	if err := x.Queue(doc); err != nil {
		t.Fatal(err)
	}
	var at int64
	if err := x.Db.QueryRow(`SELECT queued_at FROM indexed WHERE doc_id = ?`, doc.ID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	chunks := ChunkText(text, doc.PageStarts, ChunkOpts{}, size)
	if ok, err := x.Store(doc, IndexSig(doc, "", ""), at, chunks); err != nil || !ok {
		t.Fatalf("store %s: %v %v", doc.ID, ok, err)
	}
	return chunks
}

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
