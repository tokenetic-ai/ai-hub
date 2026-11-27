package rag

import (
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestCutDepth(t *testing.T) {
	hits := func(scores ...float64) []RagHit {
		out := make([]RagHit, len(scores))
		for i, s := range scores {
			out[i] = RagHit{ID: int64(i), Score: s}
		}
		return out
	}
	qwen := DepthRule{Floor: 0.01, Gap: 0.5}
	for _, c := range []struct {
		name         string
		hits         []RagHit
		scored, best int
		rule         DepthRule
		keep         int
		weak         bool
	}{
		{"no rule", hits(0.9, 0.001, 0.001, 0.001, 0.001), 5, 8, DepthRule{}, 5, false},
		{"a cliff after the fourth", hits(0.99, 0.98, 0.97, 0.96, 0.02, 0.015, 0.012, 0.011, 0.011, 0.011), 10, 8, qwen, 4, false},
		{"all close", hits(0.99, 0.99, 0.98, 0.98, 0.97, 0.97, 0.96, 0.96, 0.95, 0.95), 10, 8, qwen, 8, false},
		{"the biggest drop is after the eighth", hits(0.99, 0.98, 0.97, 0.7, 0.65, 0.6, 0.55, 0.5, 0.001), 9, 8, DepthRule{Gap: 0.3}, 8, false},
		{"a drop under the gap", hits(0.99, 0.98, 0.97, 0.6, 0.55, 0.5, 0.45, 0.4, 0.35), 9, 8, qwen, 8, false},
		{"never under three", hits(0.99, 0.98, 0.02, 0.019, 0.018, 0.017), 6, 8, qwen, 6, false},
		{"the floor past the third", hits(0.9, 0.8, 0.7, 0.6, 0.005, 0.004, 0.003), 7, 8, DepthRule{Floor: 0.01}, 4, false},
		{"under the floor from the third on", hits(0.9, 0.005, 0.004, 0.003, 0.002), 5, 8, DepthRule{Floor: 0.01}, 3, false},
		{"no close match", hits(0.005, 0.004, 0.003, 0.002, 0.001), 5, 8, qwen, 3, true},
		{"no close match, two hits", hits(0.005, 0.004), 2, 8, qwen, 2, true},
		{"only the first four scored", hits(0.99, 0.98, 0.97, 0.96, 0.03, 0.02, 0.01, 0.009), 4, 8, qwen, 8, false},
		{"best caps it", hits(0.99, 0.98, 0.97, 0.96, 0.95), 5, 2, qwen, 2, false},
		{"nothing scored", hits(0.001, 0.001, 0.001, 0.001), 0, 8, qwen, 4, false},
	} {
		keep, weak := cutDepth(c.hits, c.scored, c.best, c.rule)
		if keep != c.keep || weak != c.weak {
			t.Errorf("%s: keep %d weak %v, want %d %v", c.name, keep, weak, c.keep, c.weak)
		}
	}
	si := SearchInfo{Vector: true, Rerank: true, Kept: 4}
	if si.Text() != "keyword and meaning search, reranked, the best 4 kept" {
		t.Errorf("text: %q", si.Text())
	}
	si.Weak = true
	if si.Text() != "keyword and meaning search, reranked" {
		t.Errorf("weak text: %q", si.Text())
	}
	// Every reranker preset has its scale, low enough to keep what matches.
	for k, p := range config.DocModelPresets {
		if p.Kind == config.KindRerank && (p.ScoreFloor <= 0 || p.ScoreFloor > 0.2 || p.ScoreGap < 0.2 || p.ScoreGap > 0.8) {
			t.Errorf("%s: floor %v gap %v", k, p.ScoreFloor, p.ScoreGap)
		}
	}
}
