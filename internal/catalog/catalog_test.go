package catalog

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

func cat(t *testing.T) *Catalog {
	t.Helper()
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// TestModelsArePinned: every model is an Unsloth repo pinned to a commit
// (Parse checks the commit, every SHA-256 and size); ids are unique; each
// quantization's files add up to its size, go up the ladder in size, and
// split files come in order.
func TestModelsArePinned(t *testing.T) {
	c := cat(t)
	if len(c.Models) < 150 {
		t.Fatalf("%d models", len(c.Models))
	}
	if c.Source.Provider != "Unsloth" || c.Source.URL != "https://huggingface.co/unsloth" || c.Source.Fetched == "" {
		t.Errorf("source header: %+v", c.Source)
	}
	ladder := []string{"1-bit", "2-bit", "3-bit", "4-bit", "5-bit", "6-bit", "8-bit"}
	seen := map[string]bool{}
	for i := range c.Models {
		m := &c.Models[i]
		if seen[m.ID] {
			t.Errorf("%s twice", m.ID)
		}
		seen[m.ID] = true
		if !strings.HasPrefix(m.Repo, "unsloth/") || m.Name == "" || m.Family == "" || m.ContextLength <= 0 || len(m.Variants) == 0 {
			t.Errorf("%s: %s %q %q ctx=%d %d variants", m.ID, m.Repo, m.Name, m.Family, m.ContextLength, len(m.Variants))
		}
		if i > 0 && m.Downloads > c.Models[i-1].Downloads {
			t.Errorf("%s isn't in download order", m.ID)
		}
		last, lastSize := -1, int64(0)
		for _, v := range m.Variants {
			step := slices.Index(ladder, v.Bits)
			if step <= last || v.SizeBytes <= lastSize {
				t.Errorf("%s %s: out of order", m.ID, v.Quant)
			}
			last, lastSize = step, v.SizeBytes
			var total int64
			for j, f := range v.Files {
				if !strings.HasSuffix(f.Path, ".gguf") || strings.Contains(strings.ToLower(f.Path), "mmproj") {
					t.Errorf("%s %s: %s", m.ID, v.Quant, f.Path)
				}
				if j > 0 && f.Path <= v.Files[j-1].Path {
					t.Errorf("%s %s: parts out of order", m.ID, v.Quant)
				}
				total += f.Size
			}
			if total != v.SizeBytes {
				t.Errorf("%s %s: files add up to %d, size_bytes %d", m.ID, v.Quant, total, v.SizeBytes)
			}
			files := m.Files(&v)
			if files[0].Repo != m.Repo || files[0].Rev != m.Rev {
				t.Errorf("%s: %+v", m.ID, files[0])
			}
		}
		if m.Vision != (m.Projector != nil) {
			t.Errorf("%s: vision %v, projector %v", m.ID, m.Vision, m.Projector)
		}
		if m.Projector != nil && !strings.HasPrefix(strings.ToLower(m.Projector.Path), "mmproj") {
			t.Errorf("%s: projector %s", m.ID, m.Projector.Path)
		}
	}
}

// TestNoUncensoredModels: AI Hub's defaults are family-safe (decision D3).
func TestNoUncensoredModels(t *testing.T) {
	for _, m := range cat(t).Models {
		s := strings.ToLower(m.ID + " " + m.Name + " " + m.Repo)
		for _, bad := range []string{"heretic", "abliterat", "uncensored"} {
			if strings.Contains(s, bad) {
				t.Errorf("%s is %s", m.ID, bad)
			}
		}
	}
}

// TestParseRefusesUnpinned: a file without its SHA-256, or a model not
// pinned to a commit, stops the list from loading.
func TestParseRefusesUnpinned(t *testing.T) {
	good := testModel("a", "A", 4, 0, "2026-10-01", 100000)
	for name, change := range map[string]func(map[string]any){
		"no commit": func(m map[string]any) { m["rev"] = "main" },
		"no sha": func(m map[string]any) {
			m["variants"].([]any)[0].(map[string]any)["files"].([]any)[0].(map[string]any)["sha256"] = ""
		},
		"no size": func(m map[string]any) {
			m["variants"].([]any)[0].(map[string]any)["files"].([]any)[0].(map[string]any)["size"] = 0
		},
	} {
		m := testModel("a", "A", 4, 0, "2026-10-01", 100000)
		change(m)
		if _, err := Parse(testCatalog(m)); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	if _, err := Parse(testCatalog(good)); err != nil {
		t.Error(err)
	}
}

// testModel is a plain transformer of params billions with 2-, 4- and
// 8-bit files sized like real ones (about 0.6 GB per billion at 4-bit).
func testModel(id, maker string, params, active float64, created string, downloads int) map[string]any {
	sha := strings.Repeat("ab", 32)
	v := func(bits, quant string, gbPerB float64) map[string]any {
		size := int64(params * gbPerB * (1 << 30))
		return map[string]any{"bits": bits, "quant": quant, "size_bytes": size,
			"files": []any{map[string]any{"path": id + "-" + quant + ".gguf", "sha256": sha, "size": size}}}
	}
	return map[string]any{
		"id": id, "repo": "unsloth/" + id + "-GGUF", "rev": strings.Repeat("0", 40), "name": id, "family": id, "maker": maker,
		"downloads": downloads, "created": created, "params_b": params, "active_params_b": active, "context_length": 131072,
		"block_count": 32, "attention_head_count_kv": 8, "attention_key_length": 128, "attention_value_length": 128, "recurrent_state_bytes": 0,
		"variants": []any{v("2-bit", "UD-Q2_K_XL", 0.35), v("4-bit", "UD-Q4_K_XL", 0.6), v("8-bit", "Q8_0", 1.06)},
	}
}

func testCatalog(models ...map[string]any) []byte {
	b, _ := json.Marshal(map[string]any{"source": map[string]any{"provider": "Unsloth", "fetched": "2026-11-30"}, "models": models})
	return b
}

func parse(t *testing.T, models ...map[string]any) *Catalog {
	t.Helper()
	c, err := Parse(testCatalog(models...))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func card(gb int64) Hardware {
	return Hardware{Backend: "cuda", GPUs: []GPU{{0, "NVIDIA GeForce RTX", gb << 10}}, RAMMB: 64 << 10, Arch: "amd64"}
}

func ids(cs []Choice) []string {
	var out []string
	for _, c := range cs {
		out = append(out, c.Model.ID)
	}
	return out
}

// TestPickRules: of the recommendable models whose 4-bit file fits
// comfortably, those at least half as strong as the strongest come first,
// most downloaded first, then the rest by strength; coding, old, little-used
// and unknown makers' models are never recommended; the first three come
// from different makers.
func TestPickRules(t *testing.T) {
	coder := testModel("coder-30b", "Qwen", 30, 0, "2026-10-01", 900000)
	coder["code"] = true
	c := parse(t,
		testModel("big-70b", "Meta", 70, 0, "2026-10-01", 500000),        // 4-bit 42 GB: too big for 24 GB
		testModel("mid-27b", "Qwen", 27, 0, "2026-10-01", 500000),        // 16 GB + 4 GB for 32K
		testModel("mid-24b", "Qwen", 24, 0, "2026-10-01", 900000),        // same maker as 27b
		testModel("moe-30b", "Google", 30, 3, "2026-10-01", 900000),      // counts as sqrt(90) ~ 9.5
		testModel("small-8b", "Mistral AI", 8, 0, "2026-10-01", 900000),  // 5 GB
		testModel("half-yr-14b", "Meta", 14, 0, "2026-04-01", 900000),    // eight months old: still recent
		testModel("old-30b", "Microsoft", 30, 0, "2025-06-01", 900000),   // over a year old
		testModel("rare-20b", "IBM", 20, 0, "2026-10-01", 500),           // too few downloads
		testModel("unknown-26b", "Someone", 26, 0, "2026-10-01", 900000), // not a known lab
		testModel("tiny-ocr-2b", "Google", 2, 0, "2026-10-01", 900000),   // made for one job
		coder,
	)
	got := ids(c.Pick(card(24)))
	// mid-24b and mid-27b are the strong ones, 24b the more downloaded.
	want := []string{"mid-24b", "half-yr-14b", "moe-30b", "mid-27b", "small-8b"}
	if !slices.Equal(got, want) {
		t.Errorf("24 GB card: %v, want %v", got, want)
	}
	// A card that fits nothing comfortably at 4-bit recommends nothing.
	if got := c.Pick(card(4)); len(got) != 0 {
		t.Errorf("4 GB card: %v", ids(got))
	}
	// On a Mac a dense 24B or 27B reads too much per token to answer at a
	// good pace: they aren't picked, the mixture of experts is.
	mac := Hardware{Backend: "metal", GPUs: []GPU{{0, "Apple M4", 64 << 10}}, RAMMB: 64 << 10, Arch: "arm64"}
	if got := ids(c.Pick(mac)); !slices.Equal(got, []string{"half-yr-14b", "moe-30b", "small-8b"}) {
		t.Errorf("Mac: %v", got)
	}
}

// TestBest: the quantization offered first is 4-bit when it fits
// comfortably, else a smaller one that does, else the best that fits at a
// shorter context; nothing when none fits. (The test model: 12 GB at
// 4-bit, 7 GB at 2-bit, and 1 GB of cache per 8K of context.)
func TestBest(t *testing.T) {
	c := parse(t, testModel("m", "Qwen", 20, 0, "2026-10-01", 900000))
	m := &c.Models[0]
	for _, tc := range []struct {
		gb    int64
		quant string
		ctx   int
	}{
		{48, "UD-Q4_K_XL", 65536}, // room to spare
		{18, "UD-Q4_K_XL", 32768}, // 4-bit with a 32K context
		{14, "UD-Q2_K_XL", 32768}, // 4-bit only at 8K: 2-bit with 32K instead
		{10, "UD-Q2_K_XL", 16384}, // nothing comfortable: 2-bit at 16K
		{8, "", 0},
	} {
		ch, ok := c.Best(m, card(tc.gb))
		if tc.quant == "" {
			if ok {
				t.Errorf("%d GB: %s", tc.gb, ch.Variant.Quant)
			}
			continue
		}
		if !ok || ch.Variant.Quant != tc.quant || ch.Context != tc.ctx {
			q := ""
			if ok {
				q = ch.Variant.Quant
			}
			t.Errorf("%d GB: %s at %d, want %s at %d", tc.gb, q, ch.Context, tc.quant, tc.ctx)
		}
	}
}

// TestPickIsStable: the same machine always gets the same answer.
func TestPickIsStable(t *testing.T) {
	c := cat(t)
	h := card(12)
	first := ids(c.Pick(h))
	if len(first) == 0 {
		t.Fatal("nothing for a 12 GB card")
	}
	for range 5 {
		if again := ids(c.Pick(h)); !slices.Equal(again, first) {
			t.Fatalf("order changed: %v, then %v", first, again)
		}
	}
}

// TestNothingFits: a machine too small for anything gets an empty list.
func TestNothingFits(t *testing.T) {
	h := Hardware{Backend: "cuda", GPUs: []GPU{{0, "NVIDIA", 1 << 10}}, RAMMB: 2 << 10, Arch: "amd64"}
	if got := cat(t).Pick(h); len(got) != 0 {
		t.Errorf("a 1 GB card got %s", got[0].Model.ID)
	}
}

// TestBiggestCardAndReason: with two cards the bigger one is used, and the
// reason names it.
func TestBiggestCardAndReason(t *testing.T) {
	h := Hardware{Backend: "cuda", GPUs: []GPU{{0, "NVIDIA RTX 3060", 12 << 10}, {1, "NVIDIA RTX 4090", 24 << 10}}, RAMMB: 64 << 10, Arch: "amd64"}
	got := cat(t).Pick(h)
	if len(got) == 0 || got[0].GPU != 1 || !strings.Contains(got[0].Reason, "24 GB graphics card (NVIDIA RTX 4090)") {
		t.Errorf("%+v", got)
	}
}

// TestReadmeTable: README's Quick start table says what Pick picks.
func TestReadmeTable(t *testing.T) {
	b, err := os.ReadFile("../../README.md")
	if err != nil {
		t.Fatal(err)
	}
	c := cat(t)
	mac := func(gb int64) Hardware {
		return Hardware{Backend: "metal", GPUs: []GPU{{0, "Apple M4", gb << 10}}, RAMMB: gb << 10, Arch: "arm64"}
	}
	cpu := func(gb int64) Hardware { return Hardware{Backend: "vulkan", RAMMB: gb << 10, Arch: "amd64"} }
	rows := map[string][]Hardware{
		"Graphics card with 4 GB":                {card(4)},
		"Graphics card with 6–8 GB":              {card(6), card(8)},
		"Graphics card with 10–16 GB":            {card(10), card(12), card(16)},
		"Graphics card with 24 GB or more":       {card(24), card(32), card(48), card(80)},
		"Mac with 8 GB":                          {mac(8)},
		"Mac with 16–32 GB":                      {mac(16), mac(24), mac(32)},
		"Mac with 48–128 GB":                     {mac(48), mac(64), mac(128)},
		"Mac with 192 GB or more":                {mac(192), mac(512)},
		"No graphics card, 8 GB of RAM":          {cpu(8)},
		"No graphics card, 16 GB of RAM":         {cpu(16)},
		"No graphics card, 24 GB of RAM or more": {cpu(24), cpu(32), cpu(64)},
	}
	found := 0
	for _, line := range strings.Split(string(b), "\n") {
		cells := strings.Split(line, "|")
		if len(cells) < 4 {
			continue
		}
		row, want := strings.TrimSpace(cells[1]), strings.TrimSpace(cells[2])
		hws, ok := rows[row]
		if !ok {
			continue
		}
		found++
		for _, h := range hws {
			got := c.Pick(h)
			name := "nothing"
			if len(got) > 0 {
				name = got[0].Model.Name
			}
			if name != want {
				t.Errorf("README says %q gets %s; Pick gives %s for %+v", row, want, name, h)
			}
		}
	}
	if found != len(rows) {
		t.Errorf("README has %d of the %d rows", found, len(rows))
	}
}
