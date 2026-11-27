package rag

import (
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestDocModelPresetsAreWellFormed(t *testing.T) {
	hex := regexp.MustCompile(`^[0-9a-f]+$`)
	kinds := map[string]int{}
	for key, p := range config.DocModelPresets {
		kinds[p.Kind]++
		f := p.File
		if err := config.ValidateRepo(f.Repo); err != nil || len(f.Rev) != 40 || !hex.MatchString(f.Rev) || len(f.SHA256) != 64 || !hex.MatchString(f.SHA256) ||
			f.Size < 100<<20 || !strings.HasSuffix(f.Path, ".gguf") || strings.Contains(f.Path, "..") {
			t.Errorf("%s: file %+v", key, f)
		}
		if err := config.ValidateModelRef(p.Ref); err != nil || !strings.HasPrefix(p.Ref, f.Repo+":") {
			t.Errorf("%s: ref %q", key, p.Ref)
		}
		if p.Label == "" || p.License == "" || p.VRAMMB < 500 || p.MaxTokens < 500 {
			t.Errorf("%s: %+v", key, p)
		}
		np, _ := strconv.Atoi(config.ArgValue(p.Args, "-np"))
		ub, _ := strconv.Atoi(config.ArgValue(p.Args, "-ub"))
		if np < 1 || p.Ctx%np != 0 || p.Ctx/np < p.MaxTokens*5/4 || ub < p.MaxTokens*5/4 {
			t.Errorf("%s: a slot of %d tokens (-c %d, -np %d, -ub %d) for inputs up to %d", key, p.Ctx/max(np, 1), p.Ctx, np, ub, p.MaxTokens)
		}
		switch p.Kind {
		case config.KindEmbed:
			if !slices.Contains(p.Args, "--embeddings") || config.ArgValue(p.Args, "--pooling") != "last" || p.Dims < 256 || !strings.HasPrefix(p.Query, "Instruct: ") || p.Doc != "" {
				t.Errorf("%s: embedder %+v", key, p)
			}
			if m := p.ModelID(key); modelDims(m) != p.Dims || !strings.HasPrefix(m, key+"@") {
				t.Errorf("%s: model id %s", key, m)
			}
		case config.KindRerank:
			if !slices.Contains(p.Args, "--reranking") || slices.Contains(p.Args, "--embeddings") || p.Dims != 0 || p.Query != "" {
				t.Errorf("%s: reranker %+v", key, p)
			}
		default:
			t.Errorf("%s: kind %q", key, p.Kind)
		}
	}
	if kinds[config.KindEmbed] != 3 || kinds[config.KindRerank] != 2 {
		t.Errorf("presets: %v", kinds)
	}
	if !reflect.DeepEqual(config.DocPresetNames(config.KindRerank), []string{"gte-reranker-modernbert-base", "qwen3-reranker-0.6b"}) {
		t.Errorf("reranker names: %v", config.DocPresetNames(config.KindRerank))
	}
	// Scores on one scale, a start rate for every reranker, slots big
	// enough with the preset's own flags.
	if !config.DocModelPresets["gte-reranker-modernbert-base"].Logits || config.DocModelPresets["qwen3-reranker-0.6b"].Logits {
		t.Error("logit presets")
	}
	for key, p := range config.DocModelPresets {
		if (p.Kind == config.KindRerank) != (p.RerankTokPerSec > 0) || p.NoJinja {
			t.Errorf("%s: rate %d, no-jinja %v", key, p.RerankTokPerSec, p.NoJinja)
		}
		role := config.RoleDocEmbed
		if p.Kind == config.KindRerank {
			role = config.RoleDocRerank
		}
		if err := (config.DocModelEntry{Key: key, Role: role, Preset: p}).SlotCheck(); err != nil {
			t.Errorf("%s: %v", key, err)
		}
	}
	if CutTokens(strings.Repeat("word ", 1000), 100) == "" || EstimateTokens(CutTokens(strings.Repeat("word ", 1000), 100)) > 100 {
		t.Error("cutTokens")
	}
}

func TestRAGMigratesFromV1(t *testing.T) {
	cut := strings.Index(ragSchemaV2, "-- v2:")
	if cut < 0 {
		t.Fatal("ragSchemaV2 has no v2 part")
	}
	path := makeRAGFile(t, ragSchemaV2[:cut], `PRAGMA user_version = 1`,
		`INSERT INTO indexed (doc_id, project_id, state, sig, chunks, updated_at) VALUES ('d10000000000000001', 'p10000000000000001', 'ready', 'v1|9|a.md', 1, 1)`,
		`INSERT INTO chunks (id, doc_id, project_id, seq, char_start, char_end, tokens, text) VALUES (7, 'd10000000000000001', 'p10000000000000001', 0, 0, 9, 3, 'mangroves')`,
		`INSERT INTO chunks_fts (rowid, text, head, scope) VALUES (7, 'mangroves', 'a', 'pp100000000000000010 dd100000000000000010')`)
	x, err := OpenRAG(path)
	if err != nil {
		t.Fatal(err)
	}
	defer x.Close()
	var v, n int
	x.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	x.Db.QueryRow(`SELECT COUNT(*) FROM chunks`).Scan(&n)
	if v != RagSchemaVersion || n != 1 {
		t.Fatalf("version %d, %d chunks", v, n)
	}
	hits, err := x.Keyword([]string{"mangroves"}, RagScope{ProjectID: "p10000000000000001", Docs: []string{"d10000000000000001"}}, 5, true)
	if err != nil || len(hits) != 1 || hits[0].ID != 7 {
		t.Fatalf("keyword search after the migration: %+v %v", hits, err)
	}
	if _, err := x.UseEmbedModel("m@0/4"); err != nil {
		t.Fatal(err)
	}
	batch, _ := x.Pending(10)
	if _, err := x.StoreVectors(batch, [][]float32{{1, 0, 0, 0}}, "m@0/4"); len(batch) != 1 || err != nil {
		t.Fatalf("the queue after the migration: %+v", batch)
	}
	x.Close()
	// Opened again at the same version, nothing is lost.
	x2, err := OpenRAG(path)
	if err != nil {
		t.Fatal(err)
	}
	defer x2.Close()
	x2.Db.QueryRow(`SELECT COUNT(*) FROM vectors`).Scan(&n)
	if n != 1 {
		t.Errorf("%d vectors after reopening", n)
	}
}
