package store

import (
	"database/sql"
	"path/filepath"
	"testing"
)

// Chats from before v7 hold every default the UI used to save; the upgrade
// drops those (and only those), so the chats follow the general settings.
func TestChatStoreV7DropsOldDefaultParams(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{ChatSchema, `PRAGMA user_version = 6`,
		`INSERT INTO chats (id, title, params, created_at, updated_at) VALUES ('a', 'a', '{"temp":0.7,"top_p":0.95,"min_p":0.05,"top_k":40,"rep":1,"max":"","seed":"","think":true,"sys":"","size":"1024x1024"}', 1, 1)`,
		`INSERT INTO chats (id, title, params, created_at, updated_at) VALUES ('b', 'b', '{"temp":0.3,"top_p":0.95,"max":0,"seed":1234567890123456789,"sys":"Be brief.","loras":{"img":[{"id":"x","w":0.5}]}}', 1, 1)`,
		`INSERT INTO chats (id, title, params, created_at, updated_at) VALUES ('c', 'c', 'not json', 1, 1)`} {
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
	for id, want := range map[string]string{
		"a": `{"size":"1024x1024","think":true}`,
		"b": `{"loras":{"img":[{"id":"x","w":0.5}]},"seed":1234567890123456789,"sys":"Be brief.","temp":0.3}`,
		"c": `not json`,
	} {
		var got string
		s.Db.QueryRow(`SELECT params FROM chats WHERE id = ?`, id).Scan(&got)
		if got != want {
			t.Errorf("chat %s params = %s, want %s", id, got, want)
		}
	}
	var v int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != ChatSchemaVersion {
		t.Errorf("user_version = %d", v)
	}
}
