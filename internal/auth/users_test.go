package auth

import (
	"bytes"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func TestSetPasswordFromTheCommandLine(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	s, err := store.OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	early, _ := s.CreateChat("", "before accounts", "c", nil, "")
	s.Close()

	var out bytes.Buffer
	if err := SetPasswordCLI(path, "root", strings.NewReader("short\n"), &out); err == nil {
		t.Error("a short password was taken")
	}
	if err := SetPasswordCLI(path, "root", strings.NewReader("first-password\n"), &out); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Admin account root created") {
		t.Errorf("output: %s", out.String())
	}
	if err := SetPasswordCLI(path, "ROOT", strings.NewReader("second-password\r\n"), &out); err != nil {
		t.Fatal(err)
	}

	s, err = store.OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	us := NewUserStore(s.Db)
	if _, err := us.Login("root", "first-password"); err == nil {
		t.Error("the old password still works")
	}
	u, err := us.Login("root", "second-password")
	if err != nil || u.Role != AccountAdmin {
		t.Fatalf("login: %+v %v", u, err)
	}
	if owner, _ := s.ChatOwner(early.ID); owner != u.ID {
		t.Errorf("the chat from before belongs to %q, want root", owner)
	}
}

func TestChatStoreMigratesSchemaV7(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	v7 := store.ChatSchema
	for _, cut := range [][2]string{
		{"\tupdated_at INTEGER NOT NULL,\n\tuser_id    TEXT NOT NULL DEFAULT '',  -- the owner (v8); '' while there are no accounts\n\tfolder_id  TEXT NOT NULL DEFAULT '',  -- the folder it's in (v9); '' for none\n" + v13ChatsLine, "\tupdated_at INTEGER NOT NULL\n"},
		{"CREATE INDEX IF NOT EXISTS chats_user ON chats(user_id, updated_at DESC);\n", ""},
	} {
		if !strings.Contains(v7, cut[0]) {
			t.Fatalf("schema no longer has %q", cut[0])
		}
		v7 = strings.Replace(v7, cut[0], cut[1], 1)
	}
	v7 = v7[:strings.Index(v7, "-- Accounts (v8)")]
	for _, q := range []string{v7, `PRAGMA user_version = 7`, `INSERT INTO chats (id, title, created_at, updated_at) VALUES ('c1', 'old', 1, 1)`} {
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
	if list, err := s.ListChats("", "", 0); err != nil || len(list) != 1 {
		t.Fatalf("chats after upgrade: %v %v", list, err)
	}
	us := NewUserStore(s.Db)
	if us.Enabled() {
		t.Error("an upgraded database has accounts")
	}
	if _, _, err := us.Create("root", "root-password", AccountAdmin); err != nil {
		t.Fatal(err)
	}
	if list, _ := s.ListChats("", "", 0); len(list) != 0 {
		t.Error("the old chat wasn't handed to the first admin")
	}
	var v int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != store.ChatSchemaVersion {
		t.Errorf("user_version = %d", v)
	}
}

func TestUserMay(t *testing.T) {
	for _, c := range []struct {
		method, path string
		ok           bool
	}{
		{"GET", "/api/chats", true}, {"POST", "/api/chats", true}, {"DELETE", "/api/chats/x", true},
		{"GET", "/api/attachments/x", true}, {"DELETE", "/api/attachments/x", false},
		{"POST", "/api/describe", true}, {"POST", "/api/enhance", true}, {"POST", "/api/extract", true},
		{"GET", "/api/instances/c", true}, {"GET", "/api/instances/c/props", true}, {"POST", "/api/instances/c/chat", true},
		{"POST", "/api/instances/c/start", false}, {"GET", "/api/instances/c/logs", false}, {"POST", "/api/instances/c/props", false},
		{"GET", "/api/instances/all/", false}, {"GET", "/api/instances/", false},
		{"PUT", "/api/settings", false}, {"GET", "/api/settings", true}, {"GET", "/api/dashboard", false}, {"GET", "/api/gpus", false},
		{"GET", "/api/users", false}, {"POST", "/api/auth/password", true}, {"POST", "/api/auth/logout", true},
		{"GET", "/api/folders", true}, {"POST", "/api/folders", true}, {"PUT", "/api/folders", false}, {"DELETE", "/api/folders", false},
		{"PATCH", "/api/folders/x", true}, {"DELETE", "/api/folders/x", true}, {"POST", "/api/folders/x", false},
		{"PATCH", "/api/folders/../users/x", false},
		{"GET", "/api/chats/../models", false}, {"GET", "/api/chats/./x", false}, {"GET", "/api//chats", false}, {"GET", "/api/chats/..", false},
	} {
		if got := UserMay(c.method, c.path); got != c.ok {
			t.Errorf("userMay(%s %s) = %v, want %v", c.method, c.path, got, c.ok)
		}
	}
}
