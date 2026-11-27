package docs

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
)

func TestFindQuote(t *testing.T) {
	text := "# Tides\n\nThe Moon\n   pulls  the water. It’s strong.\n\nThe moon pulls the water again."
	spans := findQuote(text, "the moon pulls the water")
	if len(spans) != 2 {
		t.Fatalf("spans: %v", spans)
	}
	if got := text[spans[0][0]:spans[0][1]]; got != "The Moon\n   pulls  the water" {
		t.Errorf("first: %q", got)
	}
	if got := text[spans[1][0]:spans[1][1]]; got != "The moon pulls the water" {
		t.Errorf("second: %q", got)
	}
	if s := findQuote(text, "  it's   STRONG "); len(s) != 1 || text[s[0][0]:s[0][1]] != "It’s strong" {
		t.Errorf("typographic apostrophe, case, spaces: %v", s)
	}
	if findQuote(text, "the sun pulls") != nil || findQuote(text, "   ") != nil {
		t.Error("found what isn't there")
	}
	// A quote over a chunk boundary counts for both chunks.
	tg := evalTarget{Doc: "d", Spans: findQuote(text, "water. It’s strong")}
	cut := strings.Index(text, " It’s")
	if len(tg.Spans) != 1 || !tg.has("d", 0, cut) || !tg.has("d", cut, len(text)) || tg.has("d", tg.Spans[0][1], len(text)) || tg.has("x", 0, len(text)) {
		t.Errorf("overlap: %v", tg.Spans)
	}
	if !(evalTarget{Doc: "d"}).has("d", 5, 9) {
		t.Error("a source without a quote matches anywhere in it")
	}
}

func TestEvalFileAndMetrics(t *testing.T) {
	f, err := ParseEvalFile([]byte("\xef\xbb\xbf" + `{"name": "set 1", "questions": [
		{"question": " What pulls? ", "source": "tides.md", "quote": "the moon"},
		{"id": "two", "question": "Both?", "expect": [{"source": "a"}, {"source": "b", "quote": "x"}]},
		{"question": "Not there?", "note": "unanswerable"}]}`))
	if err != nil || f.Name != "set 1" || len(f.Questions) != 3 || f.Questions[0].Question != "What pulls?" ||
		!reflect.DeepEqual(f.Questions[0].Expect, []evalExpect{{"tides.md", "the moon"}}) || len(f.Questions[1].Expect) != 2 || len(f.Questions[2].Expect) != 0 {
		t.Fatalf("parse: %+v %v", f, err)
	}
	if f, err := ParseEvalFile([]byte(`[{"question": "q", "source": "s"}]`)); err != nil || len(f.Questions) != 1 {
		t.Errorf("a bare list: %+v %v", f, err)
	}
	for _, bad := range []string{`{"questions": []}`, `{"questions": [{"question": "q", "qoute": "x"}]}`, `{"questions": [{"question": ""}]}`,
		`{"questions": [{"question": "q", "quote": "x"}]}`, `{"questions": [{"question": "q", "expect": [{"quote": "x"}]}]}`, `not json`} {
		if _, err := ParseEvalFile([]byte(bad)); err == nil {
			t.Errorf("%s parsed", bad)
		}
	}

	// Ranks, hit and recall at k, MRR's rank, the passages' cover.
	ts := []evalTarget{{Doc: "a", Spans: [][2]int{{100, 120}}}, {Doc: "b"}}
	hit := func(doc string, s, e int) rag.RagHit {
		return rag.RagHit{DocID: doc, Chunk: rag.RagChunk{Start: s, End: e}}
	}
	list := []rag.RagHit{hit("c", 0, 50), hit("a", 0, 90), hit("a", 90, 200), hit("c", 50, 90), hit("b", 0, 10)}
	ranks := ranksOf(list, ts)
	if !reflect.DeepEqual(ranks, []int{3, 5}) || firstRank(ranks) != 3 || recallAt(ranks, 1) != 0 || recallAt(ranks, 3) != 0.5 || recallAt(ranks, 8) != 1 {
		t.Errorf("ranks %v", ranks)
	}
	if firstRank([]int{0, 0}) != 0 {
		t.Error("no rank")
	}
	ps := []rag.Passage{{DocID: "a", Start: 110, End: 300}, {DocID: "c", Start: 0, End: 10}}
	if coveredBy(ps, ts) != 0.5 || coveredBy(nil, ts) != 0 {
		t.Errorf("covered %v", coveredBy(ps, ts))
	}

	// Score distributions and floors.
	var c scoreCollect
	sc := func(doc string, s float64) rag.RagHit { h := hit(doc, 0, 500); h.Score = s; return h }
	c.add([]rag.RagHit{sc("a", 0.9), sc("c", 0.5), sc("b", 0.4)}, ts, true)
	c.add([]rag.RagHit{sc("c", 0.3)}, nil, false)
	set := c.set(1)
	if set.Expected.N != 2 || set.Other.N != 1 || set.BestExpected.Max != 0.9 || set.BestOther.Max != 0.5 || set.NoAnswerTop.N != 1 || set.NoAnswerTop.Max != 0.3 || len(set.Floors) == 0 {
		t.Fatalf("scores: %+v", set)
	}
	for _, fl := range set.Floors {
		if fl.At > 0.3 && (fl.SilencesNoAnswer != 1 || fl.KeepsAnswerable != 1 && fl.At <= 0.9) {
			t.Errorf("floor %+v", fl)
		}
	}
	if d := dist([]float64{1, 2, 3, 4}); d.Median != 2.5 || d.Min != 1 || d.Max != 4 || d.Mean != 2.5 {
		t.Errorf("dist %+v", d)
	}
}

func TestRerankTallyNotes(t *testing.T) {
	var all, over rerankTally
	for _, n := range []int{40, 40, 22, 30, 0, 25} {
		all.add(n, 40)
	}
	all.add(0, 0) // the reranker didn't get a list: not counted
	over.add(22, 40)
	over.add(0, 40)
	if got := all.note(10*time.Second, map[string]int{"it would take over 10s": 1}); got != "within a chat's 10s the reranker read every candidate for 2 questions, only the first 25 (median) for 3 questions and none for 1 question (it would take over 10s): the fused order stood" {
		t.Errorf("note: %q", got)
	}
	if got := over.then(); got != "reranked only the first 22 (median) for 1 of them and kept the fused order for 1" {
		t.Errorf("then: %q", got)
	}
	if got := sourceRanksOf([]rag.RagHit{{DocID: "c"}, {DocID: "a"}, {DocID: "b"}}, []evalTarget{{Doc: "b", Spans: [][2]int{{0, 1}}}, {Doc: "x"}}); !reflect.DeepEqual(got, []int{3, 0}) {
		t.Errorf("source ranks: %v", got)
	}
}
