package docs

import (
	"reflect"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func TestParseSummaryAndOutline(t *testing.T) {
	sum, qs, err := parseSummary("<think>hm</think>\n```json\n{\"summary\": \"  A report\\u0007 on wind.  \", \"questions\": [\"- Who wrote it?\", \"\", 7, \"When?\", \"Why?\", \"How?\"]}\n```")
	if err != nil || sum != "A report on wind." || !reflect.DeepEqual(qs, []string{"Who wrote it?", "When?", "Why?"}) {
		t.Errorf("parse: %q %q %v", sum, qs, err)
	}
	for _, bad := range []string{"plain words", `{"summary": ""}`, `{"summary": 3}`} {
		if _, _, err := parseSummary(bad); err == nil {
			t.Errorf("%q parsed", bad)
		}
	}
	var b strings.Builder
	for i := range 40 {
		b.WriteString("# Chapter " + strings.Repeat("x", i%5) + "\n\n## Section with a rather long heading title number\n\ntext\n\n")
	}
	out := docOutline(b.String(), store.ProjectDoc{Name: "a.md"}, 100)
	if out == "" || strings.Contains(out, "  - Section") || rag.EstimateTokens(out) > 100 {
		t.Errorf("outline over budget keeps top levels:\n%s", out)
	}
	if docOutline("no headings here", store.ProjectDoc{Name: "a.md"}, 100) != "" {
		t.Error("an outline without headings")
	}
	long := strings.Repeat("A sentence of the long document. ", 2000)
	p := summaryPrompt(store.ProjectDoc{Name: "long.txt", Pages: 3}, long)
	if !strings.Contains(p, `pages="3"`) || !strings.Contains(p, "the rest is left out") || rag.EstimateTokens(p) > summaryTextTokens+400 {
		t.Errorf("long prompt: %d tokens", rag.EstimateTokens(p))
	}
}
