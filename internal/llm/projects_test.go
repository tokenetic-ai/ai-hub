package llm

import (
	"strings"
	"testing"
)

// v14MessagesLine is messages.docs as chatSchema declares it (v14).
const v14MessagesLine = "\tdocs       TEXT NOT NULL DEFAULT '',  -- a project chat's passages sent with this message, JSON (v14)\n"

// v15Lines are the columns v15 added: the projects' two settings and the
// sources' summaries.
var v15Lines = []string{
	"\tsummaries    INTEGER NOT NULL DEFAULT 1,  -- 0: no summaries or suggested questions for its sources (v15)\n",
	"\tstrict       INTEGER NOT NULL DEFAULT 0,  -- 1: answers only from the sources (v15)\n",
	"\tsummary     TEXT NOT NULL DEFAULT '',    -- a chat model's short summary of it (v15)\n",
	"\tquestions   TEXT NOT NULL DEFAULT '[]',  -- and three questions it answers, JSON (v15)\n",
	"\tsummary_by  TEXT NOT NULL DEFAULT '',    -- the instance that wrote them (v15)\n",
	"\tsummary_at  INTEGER NOT NULL DEFAULT 0,  -- when; 0 while there is none (v15)\n",
}

// v14Schema is chatSchema as it was at v14: no project settings, no
// summaries.
func v14Schema(t *testing.T) string {
	t.Helper()
	s := v15Schema(t)
	for _, l := range v15Lines {
		if !strings.Contains(s, l) {
			t.Fatalf("schema no longer has %q", l)
		}
		s = strings.Replace(s, l, "", 1)
	}
	return s
}

// v13Schema is chatSchema as it was at v13: no messages.docs.
func v13Schema(t *testing.T) string {
	t.Helper()
	s := v14Schema(t)
	if !strings.Contains(s, v14MessagesLine) {
		t.Fatalf("schema no longer has %q", v14MessagesLine)
	}
	return strings.Replace(s, v14MessagesLine, "", 1)
}
