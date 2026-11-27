package store

import (
	"database/sql"
)

// CtxKey is a passage across chunkings: its byte range and its text's hash.
type CtxKey struct {
	Start, End int
	SHA        string
}

// ChunkContext is one stored description; Context "" is a passage that got
// none (the answer failed the checks), which isn't asked for again.
type ChunkContext struct {
	CtxKey
	Context string
	Model   string
	Ver     int
	At      int64
}

// DocContexts are a source's stored descriptions.
func (s *ChatStore) DocContexts(docID string) (map[CtxKey]ChunkContext, error) {
	rows, err := s.Db.Query(`SELECT char_start, char_end, text_sha, context, model, prompt_ver, at FROM chunk_contexts WHERE doc_id = ?`, docID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[CtxKey]ChunkContext{}
	for rows.Next() {
		var c ChunkContext
		if err := rows.Scan(&c.Start, &c.End, &c.SHA, &c.Context, &c.Model, &c.Ver, &c.At); err != nil {
			return nil, err
		}
		out[c.CtxKey] = c
	}
	return out, rows.Err()
}

// AddChunkContext keeps one description, if its source is still read with
// the same text (errDocNotFound otherwise).
func (s *ChatStore) AddChunkContext(docID string, textSize int64, c ChunkContext) error {
	res, err := s.Db.Exec(`INSERT INTO chunk_contexts (doc_id, char_start, char_end, text_sha, context, model, prompt_ver, at)
		SELECT ?, ?, ?, ?, ?, ?, ?, ? WHERE EXISTS (SELECT 1 FROM project_docs WHERE id = ? AND status = ? AND text_size = ?)
		ON CONFLICT (doc_id, char_start, char_end, text_sha) DO UPDATE SET context = excluded.context, model = excluded.model, prompt_ver = excluded.prompt_ver, at = excluded.at`,
		docID, c.Start, c.End, c.SHA, c.Context, c.Model, c.Ver, c.At, docID, DocReady, textSize)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrDocNotFound
	}
	return nil
}

// SetDocContexts marks a source's descriptions complete (sig) and drops the
// ones of passages it no longer has.
func (s *ChatStore) SetDocContexts(docID string, textSize int64, sig string, keep []CtxKey) error {
	return s.tx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE project_docs SET contexts_sig = ? WHERE id = ? AND status = ? AND text_size = ?`, sig, docID, DocReady, textSize)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrDocNotFound
		}
		want := make(map[CtxKey]bool, len(keep))
		for _, k := range keep {
			want[k] = true
		}
		rows, err := tx.Query(`SELECT char_start, char_end, text_sha FROM chunk_contexts WHERE doc_id = ?`, docID)
		if err != nil {
			return err
		}
		var drop []CtxKey
		for rows.Next() {
			var k CtxKey
			if err := rows.Scan(&k.Start, &k.End, &k.SHA); err != nil {
				rows.Close()
				return err
			}
			if !want[k] {
				drop = append(drop, k)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		for _, k := range drop {
			if _, err := tx.Exec(`DELETE FROM chunk_contexts WHERE doc_id = ? AND char_start = ? AND char_end = ? AND text_sha = ?`, docID, k.Start, k.End, k.SHA); err != nil {
				return err
			}
		}
		return nil
	})
}

// ClearDocContexts takes back a source's mark (still sig) when its
// descriptions turned out incomplete: the worker writes the missing ones.
func (s *ChatStore) ClearDocContexts(docID, sig string) error {
	_, err := s.Db.Exec(`UPDATE project_docs SET contexts_sig = '' WHERE id = ? AND contexts_sig = ?`, docID, sig)
	return err
}

// DocsToDescribe lists read sources whose passages wait for descriptions
// (in projects that want them; prefix is ctxChunker), the oldest first.
func (s *ChatStore) DocsToDescribe(prefix string, limit, offset int) ([]ProjectDoc, error) {
	rows, err := s.Db.Query(`SELECT `+docCols+` FROM project_docs WHERE status = ? AND contexts_sig NOT LIKE (? || text_size || '|%')
		AND project_id IN (SELECT id FROM projects WHERE contexts = 1) ORDER BY created_at, rowid LIMIT ? OFFSET ?`, DocReady, prefix, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectDoc
	for rows.Next() {
		d, err := scanDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ctxCount is a source's descriptions as stored: rows, those with text, and
// who wrote them.
type ctxCount struct {
	Rows, Described int
	Models          map[string]int
}

// ContextCounts are a project's sources' descriptions, by source.
func (s *ChatStore) ContextCounts(projectID string) (map[string]ctxCount, error) {
	rows, err := s.Db.Query(`SELECT c.doc_id, c.model, COUNT(*), SUM(c.context != '') FROM chunk_contexts c JOIN project_docs d ON d.id = c.doc_id
		WHERE d.project_id = ? GROUP BY c.doc_id, c.model`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ctxCount{}
	for rows.Next() {
		var doc, model string
		var n, desc int
		if err := rows.Scan(&doc, &model, &n, &desc); err != nil {
			return nil, err
		}
		c := out[doc]
		c.Rows += n
		c.Described += desc
		if c.Models == nil {
			c.Models = map[string]int{}
		}
		c.Models[model] += n
		out[doc] = c
	}
	return out, rows.Err()
}
