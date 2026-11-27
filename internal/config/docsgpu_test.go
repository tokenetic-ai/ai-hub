package config

import "testing"

// TestDocsModelsDefaultToTheFirstGPU: like the other add-ons, the Docs
// search models run on GPU 0 unless docs.gpu says otherwise, so they work on
// a machine with one GPU (or a Mac).
func TestDocsModelsDefaultToTheFirstGPU(t *testing.T) {
	c := DocsConf{Enabled: true, Embedder: "qwen3-embedding-0.6b", Reranker: "qwen3-reranker-0.6b"}
	ms := c.Models()
	if len(ms) != 2 {
		t.Fatalf("models: %+v", ms)
	}
	for _, m := range ms {
		if m.GPU != 0 {
			t.Errorf("%s on GPU %d", m.Name, m.GPU)
		}
	}
	two := 2
	c.GPU = &two
	for _, m := range c.Models() {
		if m.GPU != 2 {
			t.Errorf("%s with docs.gpu 2: GPU %d", m.Name, m.GPU)
		}
	}
}
