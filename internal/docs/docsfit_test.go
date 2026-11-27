package docs

import (
	"context"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// fitTurn is an earlier user turn with n estimated tokens of passages
// (estimateTokens counts four ASCII letters as one), then its reply.
func fitTurns(t *testing.T, sizes ...int) []store.HistoryTurn {
	t.Helper()
	var out []store.HistoryTurn
	for i, n := range sizes {
		u := store.HistoryTurn{Role: "user", Content: "q", MessageID: "m" + string(rune('a'+i))}
		if n > 0 {
			u.Docs = &store.MsgDocs{Text: strings.Repeat("abcd", n), Given: []store.DocRef{{N: 1, ID: "d1", Name: "a.md"}, {N: 2, ID: "d2", Name: "b.md"}}}
		}
		out = append(out, u, store.HistoryTurn{Role: "assistant", Content: "ok"})
	}
	return append(out, store.HistoryTurn{Role: "user", Content: "now"})
}

func stubs(turns []store.HistoryTurn) []bool {
	var out []bool
	for _, h := range turns {
		if h.Docs != nil {
			out = append(out, h.Docs.Stub != "")
		}
	}
	return out
}

func TestFitPassagesInSteps(t *testing.T) {
	cs, err := store.OpenChatStore(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer cs.Close()
	d := &DocService{Store: cs}
	// 4,000 tokens, 500 kept for the answer: 3,500 of room, 2,100 after a
	// step.
	fit := func(turns []store.HistoryTurn, extra int) int {
		return d.FitPassages(context.Background(), PassageFit{NCtx: 4000, Reply: 500, System: "Be brief.", Turns: turns, Extra: extra})
	}
	turns := fitTurns(t, 800, 800, 800)
	if n := fit(turns, 0); n != 0 || !reflect.DeepEqual(stubs(turns), []bool{false, false, false}) {
		t.Fatalf("it fits, yet %d were left out", n)
	}
	// The next message's passages won't fit: the oldest go, down to 60% of
	// the room; the latest earlier passages stay.
	if n := fit(turns, 1200); n != 2 || !reflect.DeepEqual(stubs(turns), []bool{true, true, false}) {
		t.Fatalf("%d left out: %v", n, stubs(turns))
	}
	if s := turns[0].Docs.Stub; s != `(Passages [1]–[2] from "a.md", "b.md" came with this message. They were left out here to keep the conversation within the model's context.)` {
		t.Errorf("stub: %s", s)
	}
	if turns[0].Docs.Text == "" || len(turns[0].Docs.Given) != 2 {
		t.Error("the passages themselves must stay stored")
	}
	// Asked again with the same conversation: nothing more changes.
	if n := fit(turns, 1200); n != 0 {
		t.Errorf("a second fit left out %d more", n)
	}
	// The latest goes only when nothing else will do.
	turns = fitTurns(t, 2000, 2000)
	if n := fit(turns, 0); n != 1 || !reflect.DeepEqual(stubs(turns), []bool{true, false}) {
		t.Fatalf("%d left out: %v", n, stubs(turns))
	}
	turns = fitTurns(t, 3000)
	if n := fit(turns, 1000); n != 1 || !stubs(turns)[0] {
		t.Fatalf("the only earlier passages: %d left out", n)
	}
	// A message that needed no search keeps its short note.
	turns = fitTurns(t, 2000, 0, 2000)
	turns[2].Docs = &store.MsgDocs{Text: "(No search…)", NoSearch: true, Given: []store.DocRef{{N: 1, ID: "d1", Name: "a.md"}}}
	fit(turns, 0)
	if turns[2].Docs.Stub != "" {
		t.Error("a no-search note was left out")
	}
	if md := noSearchMsg(turns[0].Docs); len(md.Given) != 0 || strings.Contains(md.Text, "keep their numbers") {
		t.Errorf("a message that needs no search after its passages were left out: %+v", md)
	}
	if r := ReplyReserve(8192, nil); r != 1024 {
		t.Errorf("reserve at 8k: %d", r)
	}
	if r := ReplyReserve(65536, map[string]any{"max_tokens": 600}); r != 600 {
		t.Errorf("reserve with a reply limit: %d", r)
	}
}
