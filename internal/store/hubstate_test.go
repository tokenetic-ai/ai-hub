package store

import (
	"path/filepath"
	"testing"
)

// TestHubStateUpgrade: a v19 database gets hub_state on its next start.
func TestHubStateUpgrade(t *testing.T) {
	p := filepath.Join(t.TempDir(), "chats.db")
	s, err := OpenChatDB(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Db.Exec(`DROP TABLE hub_state; PRAGMA user_version = 19`); err != nil {
		t.Fatal(err)
	}
	s.Db.Close()
	if s, err = OpenChatDB(p); err != nil {
		t.Fatal(err)
	}
	defer s.Db.Close()
	if _, ok, err := s.HubState("wizard"); ok || err != nil {
		t.Errorf("fresh table: %v %v", ok, err)
	}
	s.SetHubState("wizard", "pending")
	s.SetHubState("wizard", "done")
	if v, ok, _ := s.HubState("wizard"); !ok || v != "done" {
		t.Errorf("got %q %v", v, ok)
	}
}
