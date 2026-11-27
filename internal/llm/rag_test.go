package llm

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func TestChatStoreMigratesSchemaV13(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{v13Schema(t), `PRAGMA user_version = 13`,
		`INSERT INTO chats (id, title, created_at, updated_at) VALUES ('c1', 'old', 1, 1)`,
		`INSERT INTO messages (id, chat_id, seq, role, content, created_at) VALUES ('m1', 'c1', 0, 'user', 'hello', 1)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	db.Close()
	s, err := store.OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != store.ChatSchemaVersion || v < 14 {
		t.Errorf("user_version %d", v)
	}
	md := &store.MsgDocs{Text: "<passages>x</passages>", Given: []store.DocRef{{N: 1, ID: "d", Name: "a.md", Start: 3, End: 9}}}
	if err := s.SetMessageDocs("m1", md); err != nil {
		t.Fatal(err)
	}
	h, err := s.History("c1", 1)
	if err != nil || len(h) != 1 || h[0].Docs == nil || !reflect.DeepEqual(*h[0].Docs, *md) || h[0].MessageID != "m1" {
		t.Fatalf("history: %+v %v", h, err)
	}
	msgs := PromptMessages(h, "", true)
	if msgs[0]["content"] != "<passages>x</passages>\n\nhello" {
		t.Errorf("prompt: %q", msgs[0]["content"])
	}
}
