package store

import (
	"path/filepath"
	"testing"
	"time"
)

// TestModelChecksUpgrade: a v18 database (before the capability check) gets
// model_checks on its next start; results are kept, replaced and pruned.
func TestModelChecksUpgrade(t *testing.T) {
	p := filepath.Join(t.TempDir(), "chats.db")
	s, err := OpenChatDB(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Db.Exec(`DROP TABLE model_checks; PRAGMA user_version = 18`); err != nil {
		t.Fatal(err)
	}
	s.Db.Close()
	if s, err = OpenChatDB(p); err != nil {
		t.Fatal(err)
	}
	defer s.Db.Close()
	var v int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != ChatSchemaVersion || v < 19 {
		t.Fatalf("version %d", v)
	}
	old := time.Now().Add(-time.Hour)
	if err := s.SaveModelCheck("h1", "m", []byte(`{"a":1}`), "v0.2.0", old); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveModelCheck("h1", "m", []byte(`{"a":2}`), "v0.2.0", old); err != nil {
		t.Fatal(err)
	}
	if b, ok, err := s.ModelCheck("h1"); !ok || err != nil || string(b) != `{"a":2}` {
		t.Errorf("got %s %v %v", b, ok, err)
	}
	if _, ok, _ := s.ModelCheck("none"); ok {
		t.Error("found a check that was never made")
	}
	s.PruneModelChecks(time.Now())
	if _, ok, _ := s.ModelCheck("h1"); ok {
		t.Error("not pruned")
	}
}
