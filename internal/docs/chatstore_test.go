package docs

import (
	"path/filepath"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func newTestStore(t *testing.T) (*store.ChatStore, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "chats.db")
	s, err := store.OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s, path
}
