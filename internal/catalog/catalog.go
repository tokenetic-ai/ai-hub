// Package catalog is AI Hub's model list: every chat model Unsloth publishes
// as GGUF on Hugging Face (huggingface.co/unsloth), with a ladder of
// quantizations for each. A dev tool builds catalog.json from the Hugging
// Face API: each file is pinned to its repo's commit with its SHA-256 and
// size, and each model's attention layout is read from its GGUF header, or
// taken from ODS's hand-reviewed list (github.com/Osmantic/ODS, Apache 2.0)
// where ODS has the same model. memory.go is ODS's memory estimate; pick.go
// fits the models to this machine and picks the ones to recommend.
//
// The file is rebuilt by the tool, never edited by hand.
package catalog

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"regexp"
	"sync"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

//go:embed catalog.json
var raw []byte

// Source says where the list comes from and when it was fetched.
type Source struct {
	Provider string   `json:"provider"`
	URL      string   `json:"url"`
	Fetched  string   `json:"fetched"`
	Notes    []string `json:"notes"`
}

// File is one pinned file of a repo.
type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Variant is one quantization of a model: its files (one, or every part of
// a split model in order) and their total size.
type Variant struct {
	// Bits is the plain-words quality step: "1-bit" to "8-bit".
	Bits      string `json:"bits"`
	Quant     string `json:"quant"`
	Files     []File `json:"files"`
	SizeBytes int64  `json:"size_bytes"`
}

// Model is one Unsloth GGUF repo.
type Model struct {
	ID           string  `json:"id"`
	Repo         string  `json:"repo"`
	Rev          string  `json:"rev"`
	Name         string  `json:"name"`
	Family       string  `json:"family"`
	SizeLabel    string  `json:"size_label"`
	Maker        string  `json:"maker"`
	BaseModel    string  `json:"base_model"`
	License      string  `json:"license"`
	Downloads    int     `json:"downloads"`
	Likes        int     `json:"likes"`
	Created      string  `json:"created"`
	Architecture string  `json:"architecture"`
	ParamsB      float64 `json:"params_b"`
	// ActiveParamsB is a mixture-of-experts model's parameters used per
	// token (0: all of them).
	ActiveParamsB float64 `json:"active_params_b"`
	// ContextLength is the longest context the model takes.
	ContextLength int  `json:"context_length"`
	Vision        bool `json:"vision"`
	Thinking      bool `json:"thinking"`
	Tools         bool `json:"tools"`
	Code          bool `json:"code"`
	MoE           bool `json:"moe"`
	// LayoutSource is where the layout below comes from: "gguf" (the file's
	// header) or "ods" (ODS's reviewed one).
	LayoutSource string `json:"layout_source"`

	Variants  []Variant `json:"variants"`
	Projector *File     `json:"projector,omitempty"`

	// Architecture, for the memory estimate (memory.go). RecurrentStateBytes
	// is set only when the whole layout is known.
	BlockCount               float64         `json:"block_count"`
	AttentionLayerCount      float64         `json:"attention_layer_count"`
	AttentionHeadCountKV     json.RawMessage `json:"attention_head_count_kv"`
	AttentionKeyLength       float64         `json:"attention_key_length"`
	AttentionValueLength     float64         `json:"attention_value_length"`
	AttentionHeadCount       float64         `json:"attention_head_count"`
	EmbeddingLength          float64         `json:"embedding_length"`
	FullAttentionInterval    float64         `json:"full_attention_interval"`
	RecurrentStateBytes      *float64        `json:"recurrent_state_bytes"`
	SlidingWindow            float64         `json:"sliding_window"`
	SlidingWindowLayerCount  float64         `json:"sliding_window_layer_count"`
	SlidingWindowHeadCountKV float64         `json:"sliding_window_head_count_kv"`
	SlidingWindowKeyLength   float64         `json:"sliding_window_key_length"`
	SlidingWindowValueLength float64         `json:"sliding_window_value_length"`
}

// Catalog is the whole list, most downloaded first.
type Catalog struct {
	Source Source  `json:"source"`
	Models []Model `json:"models"`
}

var load = sync.OnceValues(func() (*Catalog, error) { return Parse(raw) })

// Load is the embedded catalog.
func Load() (*Catalog, error) { return load() }

var (
	revRE = regexp.MustCompile(`^[0-9a-f]{40}$`)
	shaRE = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// Parse reads a catalog file and checks every file is pinned.
func Parse(b []byte) (*Catalog, error) {
	var c Catalog
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("catalog: %w", err)
	}
	for i := range c.Models {
		m := &c.Models[i]
		if !revRE.MatchString(m.Rev) {
			return nil, fmt.Errorf("catalog: %s isn't pinned to a commit", m.ID)
		}
		var files []File
		for _, v := range m.Variants {
			files = append(files, v.Files...)
		}
		if m.Projector != nil {
			files = append(files, *m.Projector)
		}
		for _, f := range files {
			if !shaRE.MatchString(f.SHA256) || f.Size <= 0 || f.Path == "" {
				return nil, fmt.Errorf("catalog: %s: %q has no SHA-256 or size", m.ID, f.Path)
			}
		}
	}
	return &c, nil
}

// Get is the model with this id.
func (c *Catalog) Get(id string) (*Model, bool) {
	for i := range c.Models {
		if c.Models[i].ID == id {
			return &c.Models[i], true
		}
	}
	return nil, false
}

// Variant is the model's quantization with this name.
func (m *Model) Variant(quant string) (*Variant, bool) {
	for i := range m.Variants {
		if m.Variants[i].Quant == quant {
			return &m.Variants[i], true
		}
	}
	return nil, false
}

func (m *Model) pinned(f File) config.ImageFile {
	return config.ImageFile{Repo: m.Repo, Rev: m.Rev, Path: f.Path, Size: f.Size, SHA256: f.SHA256}
}

// Files are the files to download for a quantization: the model (every
// part, the first first), then the vision projector if the model has one.
func (m *Model) Files(v *Variant) []config.ImageFile {
	out := make([]config.ImageFile, 0, len(v.Files)+1)
	for _, f := range v.Files {
		out = append(out, m.pinned(f))
	}
	if m.Projector != nil {
		out = append(out, m.pinned(*m.Projector))
	}
	return out
}

// ProjectorFile is the vision projector, pinned; false without one.
func (m *Model) ProjectorFile() (config.ImageFile, bool) {
	if m.Projector == nil {
		return config.ImageFile{}, false
	}
	return m.pinned(*m.Projector), true
}

// URL is the repo's page on Hugging Face.
func (m *Model) URL() string { return "https://huggingface.co/" + m.Repo }
