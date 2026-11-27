package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// A database written before documents existed opens and keeps its files.
func TestChatStoreMigratesSchemaV1(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	v1 := strings.Replace(ChatSchema, "	data       BLOB NOT NULL,\n", "	data       BLOB NOT NULL\n", 1)
	v1 = v1[:strings.Index(v1, "	text       TEXT")] + v1[strings.Index(v1, ");\nCREATE INDEX IF NOT EXISTS attachments_message"):]
	v1 = strings.Replace(v1, "CREATE INDEX IF NOT EXISTS attachments_variant ON attachments(variant_id);\n", "", 1)
	for _, q := range []string{v1, `PRAGMA user_version = 1`,
		`INSERT INTO chats (id, title, created_at, updated_at) VALUES ('c1', 'old', 1, 1)`,
		`INSERT INTO messages (id, chat_id, seq, role, content, created_at) VALUES ('m1', 'c1', 0, 'user', 'hi', 1)`,
		`INSERT INTO attachments (id, message_id, kind, name, mime, size, data) VALUES ('a1', 'm1', 'file', 'notes.txt', 'text/plain', 5, 'hello')`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()

	s, err := OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	hist, err := s.History("c1", 5)
	if err != nil || len(hist) != 1 || string(hist[0].Attachments[0].Data) != "hello" || hist[0].Attachments[0].IsDoc() {
		t.Fatalf("old attachment after upgrade: %+v %v", hist, err)
	}
	if _, err := s.AppendTurn("c1", "now a pdf", "i", []Attachment{{AttachmentMeta: AttachmentMeta{Kind: "file", Name: "a.pdf", Mime: "application/pdf", Extract: "tika"}, Data: []byte("%PDF"), Text: "the text"}}); err != nil {
		t.Fatal(err)
	}
	var v int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != ChatSchemaVersion {
		t.Errorf("user_version = %d", v)
	}
}
