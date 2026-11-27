package rag

import (
	"testing"
)

// ragSchemaV3 is rag.db's schema as v3 had it (12B), for the migration
// test to v4.
const ragSchemaV3 = `
CREATE TABLE IF NOT EXISTS indexed (
	doc_id     TEXT PRIMARY KEY,
	project_id TEXT NOT NULL,
	state      TEXT NOT NULL,
	sig        TEXT NOT NULL DEFAULT '',
	chunks     INTEGER NOT NULL DEFAULT 0,
	error      TEXT NOT NULL DEFAULT '',
	queued_at  INTEGER NOT NULL DEFAULT 0,
	updated_at INTEGER NOT NULL,
	name       TEXT NOT NULL DEFAULT ''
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
	embedded   INTEGER NOT NULL DEFAULT 0,
	ctx        TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS chunks_doc ON chunks(doc_id, seq);
CREATE INDEX IF NOT EXISTS chunks_project ON chunks(project_id);
CREATE VIRTUAL TABLE IF NOT EXISTS chunks_fts USING fts5(
	text, head, ctx, scope,
	content='', contentless_delete=1,
	tokenize='porter unicode61 remove_diacritics 2'
);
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
CREATE TABLE IF NOT EXISTS vectors_next (
	chunk_id   INTEGER PRIMARY KEY,
	project_id TEXT NOT NULL,
	doc_id     TEXT NOT NULL,
	model      TEXT NOT NULL,
	vec        BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS vectors_next_doc ON vectors_next(doc_id);
`

func TestRAGMigratesFromV3(t *testing.T) {
	const p, d1 = "p10000000000000001", "d10000000000000001"
	text, sum := "Moorings are free for one night.", "A harbour guide."
	path := makeRAGFile(t, ragSchemaV3, `PRAGMA user_version = 3`, `INSERT INTO meta (key, value) VALUES ('embed_model', 'm')`,
		`INSERT INTO indexed (doc_id, project_id, state, sig, chunks, updated_at, name) VALUES ('`+d1+`', '`+p+`', 'ready', 'v1|32|guide.md', 1, 1, 'guide.md')`,
		`INSERT INTO chunks (id, doc_id, project_id, seq, section, char_start, char_end, tokens, text, embedded, ctx) VALUES (1, '`+d1+`', '`+p+`', 0, 'Moorings', 0, 32, 8, '`+text+`', 1, '`+sum+`')`,
		`INSERT INTO chunks_fts (rowid, text, head, ctx, scope) VALUES (1, '`+text+`', 'guide › Moorings', '`+sum+`', '`+ScopeProject(p)+" "+ScopeDoc(d1)+`')`,
		`INSERT INTO vectors (chunk_id, project_id, doc_id, model, vec) VALUES (1, '`+p+`', '`+d1+`', 'm', X'0000803f')`)
	x, err := OpenRAG(path)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	var v, n int
	x.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	x.Db.QueryRow(`SELECT COUNT(*) FROM vectors`).Scan(&n)
	if v != RagSchemaVersion || n != 1 {
		t.Fatalf("version %d, %d vectors", v, n)
	}
	hits, err := x.Keyword(RagTerms("harbour"), RagScope{ProjectID: p, Docs: []string{d1}}, 5, true)
	if err != nil || len(hits) != 1 || hits[0].Chunk.Ctx != sum || hits[0].Chunk.PCtx != "" {
		t.Fatalf("after the migration: %+v %v", hits, err)
	}
}
