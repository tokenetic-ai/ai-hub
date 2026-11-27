package llm

import (
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// v16Lines are the columns v16 added: the projects' switch for passage
// descriptions and the sources' mark that theirs are complete.
var v16Lines = []string{
	"\tcontexts     INTEGER NOT NULL DEFAULT 0,  -- 1: each passage gets its own description for search (v16)\n",
	"\tcontexts_sig TEXT NOT NULL DEFAULT '',   -- its passages' descriptions, once every passage has one: chunker|text size|hash (v16)\n",
}

// v15Schema is chatSchema as it was at v15: no passage descriptions.
func v15Schema(t *testing.T) string {
	t.Helper()
	s := store.ChatSchema
	for _, l := range v16Lines {
		if !strings.Contains(s, l) {
			t.Fatalf("schema no longer has %q", l)
		}
		s = strings.Replace(s, l, "", 1)
	}
	i := strings.Index(s, "-- Passage descriptions (v16)")
	if i < 0 {
		t.Fatal("schema has no passage descriptions section")
	}
	return s[:i]
}
