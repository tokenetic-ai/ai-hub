package docs

import (
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
)

func TestCheckContext(t *testing.T) {
	chunk := "The tram number 0 is here. The tram number 1 is here. The tram number 2 is here. The tram number 3 is here."
	for _, c := range []struct{ in, finish, want, why string }{
		{"<think>hm</think>\nThis passage is the Trams section of the city notes.", "stop", "This passage is the Trams section of the city notes.", ""},
		{"Context: The trams\tof the city\x00 notes.", "stop", "The trams of the city notes.", ""},
		{"The Trams section of the notes, which", "length", "", "cut at the token limit"},
		{"  \n ", "stop", "", "empty"},
		{"The tram number 0 is here. The tram number 1 is here. The tram number 2 is here.", "stop", "", "a copy of the passage"},
		{"This section lists the tram number 0 is here among the stops of the city.", "stop", "This section lists the tram number 0 is here among the stops of the city.", ""},
	} {
		got, why := checkContext(c.in, c.finish, chunk)
		if got != c.want || why != c.why {
			t.Errorf("checkContext(%q) = %q, %q", c.in, got, why)
		}
	}
	long, _ := checkContext(strings.Repeat("The harbour section describes the moorings. ", 40), "stop", chunk)
	if n := rag.EstimateTokens(long); n > ctxMaxTokens || n < ctxMaxTokens/2 || strings.HasSuffix(long, " ") {
		t.Errorf("cut to %d tokens: %q", n, long)
	}
	// The reranker reads the description in place of the summary; a passage
	// without one keeps the summary. The embedder reads both.
	c := rag.RagChunk{Text: "Tram 28 climbs.", Ctx: "Notes on Lisbon.", PCtx: "The Trams section of the Lisbon notes."}
	if got := RerankInput("doc › Trams", c); got != "doc › Trams\n\nThe Trams section of the Lisbon notes.\n\nTram 28 climbs." {
		t.Errorf("rerank input: %q", got)
	}
	if got := rag.EmbedInput("doc › Trams", c); got != "doc › Trams\n\nNotes on Lisbon.\n\nThe Trams section of the Lisbon notes.\n\nTram 28 climbs." {
		t.Errorf("embed input: %q", got)
	}
	c.PCtx = ""
	if got := RerankInput("doc", c); got != "doc\n\nNotes on Lisbon.\n\nTram 28 climbs." {
		t.Errorf("rerank input without a description: %q", got)
	}
	if rag.FtsCtx(rag.RagChunk{Ctx: "S.", PCtx: "D."}) != "S.\n\nD." {
		t.Error("keyword context")
	}
}

func TestContextsGainNote(t *testing.T) {
	stage := func(key string, ran int, mrr, hit1 float64) EvalStage {
		return EvalStage{Key: key, Ran: ran, MRR: mrr, Hit: []float64{hit1, 1, 1}}
	}
	on := evalSetup{Contexts: true, Described: 40}
	if n := contextsGainNote([]EvalStage{stage(StRerank, 20, 0.70, 0.6), stage(StRerankNoSum, 20, 0.72, 0.6)}, on); !strings.Contains(n, "Describe each passage for search") || !strings.Contains(n, "MRR 0.700 vs 0.720") {
		t.Errorf("no gain: %q", n)
	}
	// Without a reranker, the keyword rows decide.
	if n := contextsGainNote([]EvalStage{stage(StKeyword, 20, 0.50, 0.4), stage(StKeywordNoSum, 20, 0.55, 0.4), stage(StRerank, 0, 0, 0)}, on); !strings.Contains(n, "keyword search was no better") {
		t.Errorf("keyword only: %q", n)
	}
	for _, c := range []struct {
		st []EvalStage
		s  evalSetup
	}{
		{[]EvalStage{stage(StRerank, 20, 0.80, 0.7), stage(StRerankNoSum, 20, 0.72, 0.6)}, on},
		{[]EvalStage{stage(StRerank, 20, 0.70, 0.7), stage(StRerankNoSum, 20, 0.72, 0.6)}, on},
		{[]EvalStage{stage(StRerank, 5, 0.70, 0.6), stage(StRerankNoSum, 5, 0.72, 0.6)}, on},
		{[]EvalStage{stage(StRerank, 20, 0.70, 0.6), stage(StRerankNoSum, 20, 0.72, 0.6)}, evalSetup{Contexts: false, Described: 40}},
		{[]EvalStage{stage(StRerank, 20, 0.70, 0.6)}, on},
		{[]EvalStage{stage(StKeyword, 20, 0.70, 0.7), stage(StKeywordNoSum, 20, 0.60, 0.6)}, on},
	} {
		if n := contextsGainNote(c.st, c.s); n != "" {
			t.Errorf("%+v: %q", c, n)
		}
	}
}
