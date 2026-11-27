package app

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// folderAPI is one client of the folder API: rig.do (open mode) or a browser.
type folderAPI func(method, path string, body any) (int, []byte)

func (do folderAPI) folders(t *testing.T) []store.Folder {
	t.Helper()
	code, out := do("GET", "/api/folders", nil)
	if code != http.StatusOK {
		t.Fatalf("list folders: %d %s", code, out)
	}
	var list []store.Folder
	json.Unmarshal(out, &list)
	return list
}

func (do folderAPI) mkFolder(t *testing.T, name string) store.Folder {
	t.Helper()
	code, out := do("POST", "/api/folders", map[string]string{"name": name})
	if code != http.StatusCreated {
		t.Fatalf("create folder %q: %d %s", name, code, out)
	}
	var f store.Folder
	json.Unmarshal(out, &f)
	return f
}

func (do folderAPI) chats(t *testing.T) map[string]store.Chat {
	t.Helper()
	code, out := do("GET", "/api/chats", nil)
	if code != http.StatusOK {
		t.Fatalf("list chats: %d %s", code, out)
	}
	var list []store.Chat
	json.Unmarshal(out, &list)
	m := map[string]store.Chat{}
	for _, c := range list {
		m[c.ID] = c
	}
	return m
}

func TestFolderAPIOpenMode(t *testing.T) {
	rig := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {})
	do := folderAPI(func(method, path string, body any) (int, []byte) {
		resp, out := rig.do(t, method, path, body)
		return resp.StatusCode, out
	})
	if l := do.folders(t); l == nil || len(l) != 0 {
		t.Fatalf("no folders yet: %+v", l)
	}
	work := do.mkFolder(t, "Work")
	ideas := do.mkFolder(t, "Ideas")
	for _, bad := range []map[string]any{{"name": ""}, {"name": strings.Repeat("x", 81)}, {"name": "a\u0007b"}} {
		if code, out := do("POST", "/api/folders", bad); code != http.StatusBadRequest {
			t.Errorf("create %v: %d %s", bad, code, out)
		}
	}
	if code, _ := do("POST", "/api/folders", map[string]string{"name": "work"}); code != http.StatusConflict {
		t.Errorf("a second work: %d", code)
	}

	code, out := do("POST", "/api/chats", map[string]any{"instance": "c", "folder_id": work.ID})
	var in store.Chat
	json.Unmarshal(out, &in)
	if code != http.StatusCreated || in.FolderID != work.ID {
		t.Fatalf("new chat in a folder: %d %s", code, out)
	}
	if code, out := do("POST", "/api/chats", map[string]any{"instance": "c", "folder_id": "0123456789abcdef01"}); code != http.StatusNotFound {
		t.Errorf("new chat in a missing folder: %d %s", code, out)
	}
	top := rig.newChat(t, `{}`)
	if top.FolderID != "" {
		t.Errorf("a chat made without a folder: %+v", top)
	}
	if code, out := do("PATCH", "/api/chats/"+top.ID, map[string]any{"folder_id": ideas.ID}); code != http.StatusOK || !strings.Contains(string(out), ideas.ID) {
		t.Fatalf("move into Ideas: %d %s", code, out)
	}
	if code, out := do("PATCH", "/api/chats/"+top.ID, map[string]any{"folder_id": "0123456789abcdef01"}); code != http.StatusNotFound {
		t.Errorf("move into a missing folder: %d %s", code, out)
	}
	if c := do.chats(t); c[top.ID].FolderID != ideas.ID || c[in.ID].FolderID != work.ID {
		t.Errorf("chat list: %+v", c)
	}
	if code, out := do("PATCH", "/api/chats/"+top.ID, map[string]any{"title": "renamed"}); code != http.StatusOK || !strings.Contains(string(out), ideas.ID) {
		t.Errorf("a rename keeps the folder: %d %s", code, out)
	}
	if code, _ := do("PATCH", "/api/chats/"+top.ID, map[string]any{"folder_id": ""}); code != http.StatusOK {
		t.Errorf("take out: %d", code)
	}
	if c := do.chats(t); c[top.ID].FolderID != "" {
		t.Errorf("taken out, still in %q", c[top.ID].FolderID)
	}

	if code, out := do("PATCH", "/api/folders/"+ideas.ID, map[string]any{"sort": 0}); code != http.StatusOK {
		t.Fatalf("move Ideas up: %d %s", code, out)
	}
	if code, out := do("PATCH", "/api/folders/"+work.ID, map[string]any{"name": "Job"}); code != http.StatusOK || !strings.Contains(string(out), `"Job"`) {
		t.Fatalf("rename: %d %s", code, out)
	}
	if code, _ := do("PATCH", "/api/folders/"+work.ID, map[string]any{"name": " "}); code != http.StatusBadRequest {
		t.Errorf("rename to blank: %d", code)
	}
	l := do.folders(t)
	if len(l) != 2 || l[0].ID != ideas.ID || l[1].Name != "Job" || l[1].Chats != 1 || l[0].Chats != 0 {
		t.Errorf("folders: %+v", l)
	}

	for _, c := range []struct{ method, path string }{
		{"PATCH", "/api/folders/0123456789abcdef01"}, {"DELETE", "/api/folders/0123456789abcdef01"}, {"PATCH", "/api/folders/nope"},
	} {
		if code, _ := do(c.method, c.path, map[string]string{"name": "x"}); code != http.StatusNotFound {
			t.Errorf("%s %s: %d", c.method, c.path, code)
		}
	}
	if code, _ := do("GET", "/api/folders/"+work.ID, nil); code != http.StatusMethodNotAllowed {
		t.Errorf("GET one folder: %d", code)
	}
	if code, _ := do("DELETE", "/api/folders/"+work.ID+"?chats=burn", nil); code != http.StatusBadRequest {
		t.Errorf("delete with a bad mode: %d", code)
	}
	if code, out := do("DELETE", "/api/folders/"+work.ID, nil); code != http.StatusOK || !strings.Contains(string(out), `"chats":1`) {
		t.Fatalf("delete (move by default): %d %s", code, out)
	}
	if c := do.chats(t); c[in.ID].FolderID != "" {
		t.Errorf("the deleted folder's chat: %+v", c[in.ID])
	}
	do("PATCH", "/api/chats/"+in.ID, map[string]any{"folder_id": ideas.ID})
	if code, out := do("DELETE", "/api/folders/"+ideas.ID+"?chats=delete", nil); code != http.StatusOK || !strings.Contains(string(out), `"chats":1`) {
		t.Fatalf("delete with chats: %d %s", code, out)
	}
	c := do.chats(t)
	if _, ok := c[in.ID]; ok || len(c) != 1 {
		t.Errorf("after deleting Ideas with its chats: %+v", c)
	}
	if l := do.folders(t); len(l) != 0 {
		t.Errorf("folders left: %+v", l)
	}
}

func TestFoldersArePrivate(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	adm, bb := folderAPI(admin.do), folderAPI(bob.do)
	rootF := adm.mkFolder(t, "Root's")
	rootChat := admin.newChat()
	admin.do("PATCH", "/api/chats/"+rootChat.ID, map[string]any{"folder_id": rootF.ID})

	bobF := bb.mkFolder(t, "Root's") // names are per account
	bobChat := bob.newChat()
	if l := bb.folders(t); len(l) != 1 || l[0].ID != bobF.ID {
		t.Errorf("bob's folders: %+v", l)
	}
	if l := adm.folders(t); len(l) != 1 || l[0].ID != rootF.ID || l[0].Chats != 1 {
		t.Errorf("root's folders: %+v", l)
	}
	for _, c := range []struct {
		method, path string
		body         any
	}{
		{"PATCH", "/api/folders/" + rootF.ID, map[string]any{"name": "mine now"}},
		{"PATCH", "/api/folders/" + rootF.ID, map[string]any{"sort": 0}},
		{"DELETE", "/api/folders/" + rootF.ID + "?chats=delete", nil},
		{"DELETE", "/api/folders/" + rootF.ID, nil},
		{"PATCH", "/api/chats/" + bobChat.ID, map[string]any{"folder_id": rootF.ID}},
		{"POST", "/api/chats", map[string]any{"instance": "c", "folder_id": rootF.ID}},
		{"PATCH", "/api/chats/" + rootChat.ID, map[string]any{"folder_id": bobF.ID}},
	} {
		if code, out := bob.do(c.method, c.path, c.body); code != http.StatusNotFound {
			t.Errorf("bob %s %s: %d %s", c.method, c.path, code, out)
		}
	}
	if code, out := admin.do("PATCH", "/api/folders/"+bobF.ID, map[string]any{"name": "x"}); code != http.StatusNotFound {
		t.Errorf("an admin renames bob's folder: %d %s", code, out)
	}
	if code, out := admin.do("PATCH", "/api/chats/"+rootChat.ID, map[string]any{"folder_id": bobF.ID}); code != http.StatusNotFound {
		t.Errorf("an admin moves a chat into bob's folder: %d %s", code, out)
	}
	if l := adm.folders(t); len(l) != 1 || l[0].Name != "Root's" || l[0].Chats != 1 {
		t.Errorf("root's folder after bob's tries: %+v", l)
	}
	if c, _ := rig.ws.Chats.Store.GetChat(rootChat.ID); c.FolderID != rootF.ID {
		t.Errorf("root's chat after bob's tries: %+v", c)
	}
	if code, out := bob.do("PATCH", "/api/chats/"+bobChat.ID, map[string]any{"folder_id": bobF.ID}); code != http.StatusOK {
		t.Errorf("bob files his own chat: %d %s", code, out)
	}
	if code, out := bob.do("DELETE", "/api/folders/"+bobF.ID+"?chats=delete", nil); code != http.StatusOK {
		t.Errorf("bob deletes his folder: %d %s", code, out)
	}
	if ids := admin.chatIDs(); len(ids) != 1 || ids[0] != rootChat.ID {
		t.Errorf("root's chats after bob deleted his folder: %v", ids)
	}
}
