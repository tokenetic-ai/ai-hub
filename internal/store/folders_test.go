package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

// v8Schema is chatSchema as it was at v8: no chats.folder_id, no folders.
func v8Schema(t *testing.T) string {
	t.Helper()
	cut := "',  -- the owner (v8); '' while there are no accounts\n\tfolder_id  TEXT NOT NULL DEFAULT '',  -- the folder it's in (v9); '' for none\n" + v13ChatsLine
	if !strings.Contains(ChatSchema, cut) {
		t.Fatalf("schema no longer has %q", cut)
	}
	s := strings.Replace(ChatSchema, cut, "'   -- the owner (v8); '' while there are no accounts\n", 1)
	i := strings.Index(s, "-- Chat folders (v9)")
	if i < 0 {
		t.Fatal("schema has no folders section")
	}
	return s[:i]
}

func TestChatStoreMigratesSchemaV8(t *testing.T) {
	for _, half := range []bool{false, true} {
		t.Run(fmt.Sprintf("column already added %v", half), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chats.db")
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			qs := []string{v8Schema(t), `PRAGMA user_version = 8`, `INSERT INTO chats (id, title, created_at, updated_at, user_id) VALUES ('c1', 'old', 1, 1, 'u1')`}
			if half {
				// A crash after the column was added but before the version was written.
				qs = append(qs, `ALTER TABLE chats ADD COLUMN folder_id TEXT NOT NULL DEFAULT ''`)
			}
			for _, q := range qs {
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
			list, err := s.ListChats("u1", "", 0)
			if err != nil || len(list) != 1 || list[0].FolderID != "" {
				t.Fatalf("chats after upgrade: %+v %v", list, err)
			}
			var v int
			s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
			if v != ChatSchemaVersion {
				t.Errorf("user_version = %d, chatSchemaVersion = %d", v, ChatSchemaVersion)
			}
			f, err := s.CreateFolder("u1", "Work")
			if err != nil {
				t.Fatal(err)
			}
			fid := f.ID
			if _, err := s.UpdateChat("c1", ChatPatch{FolderID: &fid}); err != nil {
				t.Fatal(err)
			}
			if c, _ := s.GetChat("c1"); c.FolderID != f.ID {
				t.Errorf("the old chat didn't move into the folder: %+v", c)
			}
		})
	}
}

func TestFolderStore(t *testing.T) {
	s, _ := newTestStore(t)
	work, err := s.CreateFolder("u1", "  Work  ")
	if err != nil || work.Name != "Work" || work.Sort != 0 {
		t.Fatalf("create: %+v %v", work, err)
	}
	home, _ := s.CreateFolder("u1", "Home")
	if home.Sort != 1 {
		t.Errorf("a new folder goes last: sort %d", home.Sort)
	}
	theirs, _ := s.CreateFolder("u2", "Work")

	for _, bad := range []string{"", "   ", strings.Repeat("я", 81), "a\nb", "tab\there", "nul\x00"} {
		if _, err := s.CreateFolder("u1", bad); err == nil {
			t.Errorf("folder name %q was taken", bad)
		}
	}
	if _, err := s.CreateFolder("u1", strings.Repeat("я", 80)); err != nil {
		t.Errorf("an 80-character name: %v", err)
	}
	if _, err := s.CreateFolder("u1", "WORK"); !errors.Is(err, errFolderNameTaken) {
		t.Errorf("a second Work: %v", err)
	}

	a, _ := s.CreateChat("u1", "a", "i", nil, work.ID)
	b, _ := s.CreateChat("u1", "b", "i", nil, "")
	if a.FolderID != work.ID {
		t.Errorf("chat made in a folder: %+v", a)
	}
	if _, err := s.CreateChat("u1", "x", "i", nil, theirs.ID); !errors.Is(err, ErrFolderNotFound) {
		t.Errorf("a chat in someone else's folder: %v", err)
	}
	if _, err := s.CreateChat("u1", "x", "i", nil, "0123456789abcdef01"); !errors.Is(err, ErrFolderNotFound) {
		t.Errorf("a chat in a missing folder: %v", err)
	}
	fid := home.ID
	if c, err := s.UpdateChat(b.ID, ChatPatch{FolderID: &fid}); err != nil || c.FolderID != home.ID {
		t.Fatalf("move into a folder: %+v %v", c, err)
	}
	other := theirs.ID
	if _, err := s.UpdateChat(b.ID, ChatPatch{FolderID: &other}); !errors.Is(err, ErrFolderNotFound) {
		t.Errorf("move into someone else's folder: %v", err)
	}
	if c, _ := s.GetChat(b.ID); c.FolderID != home.ID {
		t.Errorf("a refused move changed the chat: %+v", c)
	}
	list, _ := s.ListChats("u1", "", 0)
	for _, c := range list {
		if want := map[string]string{a.ID: work.ID, b.ID: home.ID}[c.ID]; c.FolderID != want {
			t.Errorf("list: chat %s in %q, want %q", c.Title, c.FolderID, want)
		}
	}

	folders, _ := s.ListFolders("u1")
	if len(folders) != 3 || folders[0].ID != work.ID || folders[0].Chats != 1 || folders[1].Chats != 1 || folders[2].Chats != 0 {
		t.Fatalf("folders: %+v", folders)
	}
	if mine, _ := s.ListFolders("u2"); len(mine) != 1 || mine[0].ID != theirs.ID || mine[0].Chats != 0 {
		t.Errorf("u2's folders: %+v", mine)
	}
	if owner, err := s.FolderOwner(theirs.ID); err != nil || owner != "u2" {
		t.Errorf("owner: %q %v", owner, err)
	}
	if _, err := s.FolderOwner("0123456789abcdef01"); !errors.Is(err, ErrFolderNotFound) {
		t.Errorf("owner of a missing folder: %v", err)
	}

	// Moving the first folder to the end shifts the others up.
	last := 99
	if f, err := s.UpdateFolder(work.ID, FolderPatch{Sort: &last}); err != nil || f.Sort != 2 || f.Chats != 1 {
		t.Fatalf("move: %+v %v", f, err)
	}
	folders, _ = s.ListFolders("u1")
	for i, want := range []string{home.ID, folders[1].ID, work.ID} {
		if folders[i].ID != want || folders[i].Sort != i {
			t.Errorf("after the move, folder %d is %+v", i, folders[i])
		}
	}
	first := -3
	s.UpdateFolder(work.ID, FolderPatch{Sort: &first})
	if folders, _ = s.ListFolders("u1"); folders[0].ID != work.ID {
		t.Errorf("move to the top: %+v", folders)
	}
	name := " Office "
	if f, err := s.UpdateFolder(work.ID, FolderPatch{Name: &name}); err != nil || f.Name != "Office" {
		t.Errorf("rename: %+v %v", f, err)
	}
	same := "office"
	if _, err := s.UpdateFolder(work.ID, FolderPatch{Name: &same}); err != nil {
		t.Errorf("changing a name's case: %v", err)
	}
	taken := "home"
	if _, err := s.UpdateFolder(work.ID, FolderPatch{Name: &taken}); !errors.Is(err, errFolderNameTaken) {
		t.Errorf("rename to another folder's name: %v", err)
	}
	if _, err := s.UpdateFolder(theirs.ID, FolderPatch{Name: &taken}); err != nil {
		t.Errorf("another account may use the same name: %v", err)
	}

	// Taking a chat out of a folder.
	none := ""
	if c, err := s.UpdateChat(a.ID, ChatPatch{FolderID: &none}); err != nil || c.FolderID != "" {
		t.Fatalf("take out: %+v %v", c, err)
	}
	s.UpdateChat(a.ID, ChatPatch{FolderID: &fid})

	// Deleting home with move keeps its chats at the top level.
	if n, err := s.DeleteFolder(home.ID, false); err != nil || n != 2 {
		t.Fatalf("delete with move: %d %v", n, err)
	}
	for _, id := range []string{a.ID, b.ID} {
		if c, err := s.GetChat(id); err != nil || c.FolderID != "" {
			t.Errorf("chat after its folder went: %+v %v", c, err)
		}
	}
	if _, err := s.DeleteFolder(home.ID, false); !errors.Is(err, ErrFolderNotFound) {
		t.Errorf("deleting twice: %v", err)
	}
	// Deleting with chats removes them and nothing else.
	wid := work.ID
	s.UpdateChat(a.ID, ChatPatch{FolderID: &wid})
	tr, _ := s.AppendTurn(a.ID, "q", "i", nil)
	if ids, _ := s.FolderChatIDs(work.ID); len(ids) != 1 || ids[0] != a.ID {
		t.Errorf("chats in the folder: %v", ids)
	}
	if n, err := s.DeleteFolder(work.ID, true); err != nil || n != 1 {
		t.Fatalf("delete with chats: %d %v", n, err)
	}
	if _, err := s.GetChat(a.ID); !errors.Is(err, ErrChatNotFound) {
		t.Errorf("the folder's chat outlives it: %v", err)
	}
	var n int
	s.Db.QueryRow(`SELECT COUNT(*) FROM variants WHERE id = ?`, tr.VariantID).Scan(&n)
	if n != 0 {
		t.Error("the deleted chat's replies are still there")
	}
	if _, err := s.GetChat(b.ID); err != nil {
		t.Errorf("a chat outside the folder was deleted: %v", err)
	}
	if mine, _ := s.ListFolders("u2"); len(mine) != 1 {
		t.Errorf("u2's folder after u1's deletes: %+v", mine)
	}
}

func TestFolderLimit(t *testing.T) {
	s, _ := newTestStore(t)
	for i := range maxFolders {
		if _, err := s.CreateFolder("u1", fmt.Sprintf("f%d", i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.CreateFolder("u1", "one more"); !errors.Is(err, errTooManyFolders) {
		t.Errorf("folder %d: %v", maxFolders+1, err)
	}
	if _, err := s.CreateFolder("u2", "mine"); err != nil {
		t.Errorf("the limit is per account: %v", err)
	}
}
