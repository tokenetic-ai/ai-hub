package openaiapi

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func TestAPIStoreOpensInChatDB(t *testing.T) {
	s, err := store.OpenChatStore(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st := &apiStore{Db: s.Db}
	if err := st.putResponse("resp_old", time.Now().Add(-31*24*time.Hour).Unix(), nil, map[string]any{"id": "resp_old"}); err != nil {
		t.Fatal(err)
	}
	st.putResponse("resp_new", time.Now().Unix(), nil, map[string]any{"id": "resp_new"})
	st.Prune(time.Now())
	if _, _, err := st.GetResponse("resp_old"); err != errAPINotFound {
		t.Error("a 31-day-old response must be pruned")
	}
	if _, _, err := st.GetResponse("resp_new"); err != nil {
		t.Error("a new response must stay")
	}
}
