package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// v10Schema is chatSchema as it was at v10: no variants.steps.
func v10Schema(t *testing.T) string {
	t.Helper()
	cut := "\tsteps        TEXT NOT NULL DEFAULT '[]',  -- the tool calls before the answer, per round (v11)\n"
	if !strings.Contains(ChatSchema, cut) {
		t.Fatalf("schema no longer has %q", cut)
	}
	return strings.Replace(ChatSchema, cut, "", 1)
}

func TestChatStoreMigratesSchemaV10(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{v10Schema(t), `PRAGMA user_version = 10`,
		`INSERT INTO chats (id, title, created_at, updated_at) VALUES ('c1', 'old', 1, 1)`,
		`INSERT INTO messages (id, chat_id, seq, role, content, created_at) VALUES ('m0', 'c1', 0, 'user', 'q', 1)`,
		`INSERT INTO messages (id, chat_id, seq, role, created_at) VALUES ('m1', 'c1', 1, 'assistant', 1)`,
		`INSERT INTO variants (id, message_id, idx, content, created_at) VALUES ('v1', 'm1', 0, 'old answer', 1)`} {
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
	var ver int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&ver)
	if ver != ChatSchemaVersion || ChatSchemaVersion < 11 {
		t.Errorf("user_version %d, chatSchemaVersion %d", ver, ChatSchemaVersion)
	}
	msgs, err := s.Messages("c1")
	if err != nil || len(msgs) != 2 || msgs[1].Variants[0].Content != "old answer" || msgs[1].Variants[0].Steps != nil {
		t.Fatalf("old reply: %+v %v", msgs, err)
	}
	hist, err := s.History("c1", 2)
	if err != nil || len(hist) != 2 || hist[1].Content != "old answer" || hist[1].ToolCalls != nil {
		t.Fatalf("old history: %+v %v", hist, err)
	}
}
