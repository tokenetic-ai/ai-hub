package app

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

// TestAttachmentsHaveAPerPersonCap: what each person's chats keep in files
// adds up to at most chat.max_files_mb; past it a message with files is
// refused, saying what to do. Others aren't affected, and deleting a chat
// with files makes room.
func TestAttachmentsHaveAPerPersonCap(t *testing.T) {
	rig := newUsersRig(t)
	admin, bob, _ := withAdminAndUser(t, rig)
	rig.ws.Cfg.Mu.Lock()
	rig.ws.Cfg.Chat.MaxFilesMB = 1
	rig.ws.Cfg.Mu.Unlock()
	file := func(kb int) map[string]any {
		return map[string]any{"content": "look", "attachments": []map[string]string{
			{"kind": "file", "name": "notes.txt", "data": base64.StdEncoding.EncodeToString([]byte(strings.Repeat("a", kb<<10)))}}}
	}
	send := func(b *browser, chatID string, body map[string]any) (int, string) {
		code, out := b.do("POST", "/api/chats/"+chatID+"/messages", body)
		if code == http.StatusCreated {
			fakes.WaitFor(t, 5*time.Second, "reply", func() bool { return !rig.ws.Chats.Active(chatID) })
		}
		return code, string(out)
	}

	c := bob.newChat()
	if code, out := send(bob, c.ID, file(600)); code != http.StatusCreated {
		t.Fatalf("first file: %d %s", code, out)
	}
	code, out := send(bob, c.ID, file(600))
	if code != http.StatusRequestEntityTooLarge || !strings.Contains(out, "1 MB") || !strings.Contains(out, "Delete chats") {
		t.Fatalf("over the cap: %d %s", code, out)
	}
	if code, out := send(bob, c.ID, map[string]any{"content": "no files"}); code != http.StatusCreated {
		t.Errorf("a message without files: %d %s", code, out)
	}
	if code, out := send(admin, admin.newChat().ID, file(600)); code != http.StatusCreated {
		t.Errorf("another person: %d %s", code, out)
	}
	if code, out := bob.do("DELETE", "/api/chats/"+c.ID, nil); code != http.StatusOK {
		t.Fatalf("delete: %d %s", code, out)
	}
	if code, out := send(bob, bob.newChat().ID, file(600)); code != http.StatusCreated {
		t.Errorf("after deleting the chat: %d %s", code, out)
	}
	if code, out := send(bob, bob.newChat().ID, file(1100)); code != http.StatusRequestEntityTooLarge || !strings.Contains(out, "These files take") {
		t.Errorf("one file over the whole cap: %d %s", code, out)
	}
}
