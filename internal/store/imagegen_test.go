package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

func TestChatStoreMigratesSchemaV2(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	v2 := ChatSchema
	for _, cut := range [][2]string{
		{"DEFAULT '',   -- who read it", "DEFAULT ''    -- who read it"},
		{"\tvariant_id TEXT NOT NULL DEFAULT ''    -- set for a picture an image model made: the reply version it belongs to\n", ""},
		{"CREATE INDEX IF NOT EXISTS attachments_variant ON attachments(variant_id);\n", ""},
	} {
		if !strings.Contains(v2, cut[0]) {
			t.Fatalf("schema no longer has %q", cut[0])
		}
		v2 = strings.Replace(v2, cut[0], cut[1], 1)
	}
	for _, q := range []string{v2, `PRAGMA user_version = 2`,
		`INSERT INTO chats (id, title, created_at, updated_at) VALUES ('c1', 'old', 1, 1)`,
		`INSERT INTO messages (id, chat_id, seq, role, content, created_at) VALUES ('m1', 'c1', 0, 'user', 'a boat', 1)`,
		`INSERT INTO messages (id, chat_id, seq, role, instance, vi, created_at) VALUES ('m2', 'c1', 1, 'assistant', 'image-gen', 0, 1)`,
		`INSERT INTO variants (id, message_id, idx, status, created_at) VALUES ('v1', 'm2', 0, 'done', 1)`} {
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
	if _, err := s.AddReplyImage(Turn{ChatID: "c1", MessageID: "m2", VariantID: "v1"}, "boat.png", "image/png", tinyPNG()); err != nil {
		t.Fatal(err)
	}
	msgs, err := s.Messages("c1")
	if err != nil || len(msgs[1].Variants[0].Images) != 1 || len(msgs[1].Attachments) != 0 {
		t.Fatalf("messages after upgrade: %+v %v", msgs, err)
	}
	hist, _ := s.History("c1", 5)
	if len(hist) != 2 || hist[1].Content != ImageReplyNote || len(hist[1].Attachments) != 0 {
		t.Errorf("history: %+v", hist)
	}
	var v int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != ChatSchemaVersion {
		t.Errorf("user_version = %d", v)
	}
}
