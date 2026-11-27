package store

import (
	"path/filepath"
	"testing"
)

// TestV18KeepsAPIStateForNoKey: a database from before /v1 state had an
// owner opens with every stored response, conversation and completion owned
// by no key, the owner AI Hub without keys uses.
func TestV18KeepsAPIStateForNoKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	s, err := OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// Make it a v17 database with a row in each table.
	for _, q := range []string{
		`ALTER TABLE api_responses DROP COLUMN key_id`,
		`ALTER TABLE api_conversations DROP COLUMN key_id`,
		`ALTER TABLE api_chat_completions DROP COLUMN key_id`,
		`INSERT INTO api_responses (id, created_at, input, response) VALUES ('resp_old', 1, '[]', '{}')`,
		`INSERT INTO api_conversations (id, created_at) VALUES ('conv_old', 1)`,
		`INSERT INTO api_chat_completions (id, created_at, model, messages, completion) VALUES ('chatcmpl-old', 1, 'c', '[]', '{}')`,
		`PRAGMA user_version = 17`,
	} {
		if _, err := s.Db.Exec(q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	s.Close()

	s, err = OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != ChatSchemaVersion || v < 18 {
		t.Errorf("user_version %d", v)
	}
	for _, q := range []string{
		`SELECT key_id FROM api_responses WHERE id = 'resp_old'`,
		`SELECT key_id FROM api_conversations WHERE id = 'conv_old'`,
		`SELECT key_id FROM api_chat_completions WHERE id = 'chatcmpl-old'`,
	} {
		owner := "?"
		if err := s.Db.QueryRow(q).Scan(&owner); err != nil || owner != "" {
			t.Errorf("%s: %q %v", q, owner, err)
		}
	}
}
