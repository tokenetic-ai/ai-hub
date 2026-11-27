package config

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

const DocEmbedderName = "doc-embedder"

const DocRerankerName = "doc-reranker"

const RoleDocEmbed = "doc_embedder"

const RoleDocRerank = "doc_reranker"

const defaultEmbedderPort = 9130

const defaultRerankerPort = 9131

// defaultDocsGPU is the first GPU, like the other add-ons' default: the one a
// one-GPU machine (or a Mac) has.
const defaultDocsGPU = 0

const KindEmbed = "embed"

const KindRerank = "rerank"

// DocModelPreset is one embedding or reranking model AI Hub can run.
type DocModelPreset struct {
	Kind    string
	Label   string
	Ref     string // shown as the instance's model
	License string
	File    ImageFile
	// Ctx is -c: the slots (-np in Args) share it, so each slot holds
	// Ctx/slots tokens, more than the longest input (MaxTokens).
	Ctx  int
	Args []string
	// Embedders: the vector's length, and what goes before a question and a
	// passage (instruction-aware models want the question's task).
	Dims  int
	Query string
	Doc   string
	// MaxTokens is the longest input sent, in estimated tokens (the
	// estimate errs high); longer text is cut. A reranker's counts the
	// question and the passage together.
	MaxTokens int
	// VRAMMB is the fit check's figure until a run has been measured: what
	// the process held on an older 32 GB AMD GPU after work (KFD, at these
	// flags), rounded up.
	VRAMMB int
	// RerankTokPerSec is how many tokens a second a reranker is expected to
	// get through before it has finished a request (then it learns its own
	// rate): it decides how many candidates the first searches send.
	RerankTokPerSec int
	// Logits: the reranker's scores are raw logits, made 0-1 with a
	// sigmoid so every reranker's scores are on one scale.
	Logits bool
	// ScoreFloor and ScoreGap are a reranker's scale for adaptive depth
	// (depthRule, on the 0-1 scores): a passage under the floor isn't a
	// close match, and a drop of at least the gap between two passages past
	// the third cuts the list there. Low on purpose: the eval's score tables
	// and its depth line are there to raise them.
	ScoreFloor, ScoreGap float64
	// NoJinja passes --no-jinja: llama-server enables jinja by default and
	// exits at start on a chat template it can't parse, even for a model
	// that never chats.
	NoJinja bool
}

const qwenQueryTask = "Instruct: Given a question, retrieve passages that answer the question\nQuery:"

// Expected reranking rates until a request has finished, in estimated
// tokens a second: about 70% of what an older 32 GB AMD GPU did when idle
// (40 candidates in 2.60 s and 0.70 s, ~5,700 and ~21,000), room for a busy
// one.
const (
	QwenRerankTokPerSec = 4000
	gteRerankTokPerSec  = 15000
)

// DocModelPresets are pinned to the commits and files checked on
// 2026-11-09 and 2026-11-10. f16 KV cache (never quantised for these
// Models), slots of 2048 tokens (chunks are ~450). The decoders get two:
// on an older AMD GPU more slots indexed no faster and cost 448 MiB each pair.
var DocModelPresets = map[string]DocModelPreset{
	"qwen3-embedding-0.6b": {
		Kind: KindEmbed, Label: "Qwen3-Embedding 0.6B", Ref: "Qwen/Qwen3-Embedding-0.6B-GGUF:Q8_0", License: "Apache-2.0",
		File: ImageFile{Repo: "Qwen/Qwen3-Embedding-0.6B-GGUF", Rev: "370f27d7550e0def9b39c1f16d3fbaa13aa67728",
			Path: "Qwen3-Embedding-0.6B-Q8_0.gguf", Size: 639150592, SHA256: "06507c7b42688469c4e7298b0a1e16deff06caf291cf0a5b278c308249c3e439"},
		Ctx: 4096, Args: []string{"--embeddings", "--pooling", "last", "-np", "2", "-b", "2048", "-ub", "2048"},
		Dims: 1024, Query: qwenQueryTask, MaxTokens: 1500, VRAMMB: 1600,
	},
	"qwen3-embedding-4b": {
		Kind: KindEmbed, Label: "Qwen3-Embedding 4B", Ref: "Qwen/Qwen3-Embedding-4B-GGUF:Q4_K_M", License: "Apache-2.0",
		File: ImageFile{Repo: "Qwen/Qwen3-Embedding-4B-GGUF", Rev: "f4602530db1d980e16da9d7d3a70294cf5c190be",
			Path: "Qwen3-Embedding-4B-Q4_K_M.gguf", Size: 2496703776, SHA256: "2b0cf8f17b4c723c27303015383c27ec4bf2d8314bb677d05e920dd70bb0f16b"},
		Ctx: 4096, Args: []string{"--embeddings", "--pooling", "last", "-np", "2", "-b", "2048", "-ub", "2048"},
		Dims: 2560, Query: qwenQueryTask, MaxTokens: 1500, VRAMMB: 4000,
	},
	// Microsoft's harrier (a Qwen3 0.6B), a community conversion: to A/B
	// against the Qwen embedder. Its card asks for a space after "Query:".
	"harrier-0.6b": {
		Kind: KindEmbed, Label: "harrier-oss-v1 0.6B", Ref: "mradermacher/harrier-oss-v1-0.6b-GGUF:Q8_0", License: "MIT",
		File: ImageFile{Repo: "mradermacher/harrier-oss-v1-0.6b-GGUF", Rev: "d79decec1ab9442e969e79804515b9c31683d30e",
			Path: "harrier-oss-v1-0.6b.Q8_0.gguf", Size: 639448320, SHA256: "ba2c9408f82cfdb73aaf70aaea9f125f3fb24c5e76ce0efb469e1530e5ec53e4"},
		Ctx: 4096, Args: []string{"--embeddings", "--pooling", "last", "-np", "2", "-b", "2048", "-ub", "2048"},
		Dims: 1024, Query: qwenQueryTask + " ", MaxTokens: 1500, VRAMMB: 1600,
	},
	// Only ggml-org's conversion: most community Qwen3-Reranker GGUFs lack
	// the rank head and score near zero. Its scores are probabilities, far
	// apart (Mac benchmark: expected passages median 0.995, others median
	// 0.0001, p90 0.007), so the floor sits just over the others' p90.
	"qwen3-reranker-0.6b": {
		Kind: KindRerank, Label: "Qwen3-Reranker 0.6B", Ref: "ggml-org/Qwen3-Reranker-0.6B-Q8_0-GGUF:Q8_0", License: "Apache-2.0",
		File: ImageFile{Repo: "ggml-org/Qwen3-Reranker-0.6B-Q8_0-GGUF", Rev: "a02f48bb4f057028298c21fa033da2b30d7742d5",
			Path: "qwen3-reranker-0.6b-q8_0.gguf", Size: 639153184, SHA256: "22c9979ce4fbcdc5acdc310c6641c32797eff1aa980b8f7a2db8a8ea23429a48"},
		Ctx: 4096, Args: []string{"--reranking", "-np", "2", "-b", "2048", "-ub", "2048"},
		MaxTokens: 1500, VRAMMB: 1600, RerankTokPerSec: QwenRerankTokPerSec, ScoreFloor: 0.002, ScoreGap: 0.5,
	},
	// Alibaba's ModernBERT cross-encoder (English): about 3.7 times as fast
	// as the Qwen reranker and a third of its gain lost. An encoder, so no
	// KV cache (more slots cost nothing), and question and passage must fit
	// one micro-batch (-ub). Its scores are logits, close together after
	// the sigmoid (0.93 for a match, 0.62 for an unrelated passage in the
	// benchmark's check), so its floor only catches the clearly unrelated.
	"gte-reranker-modernbert-base": {
		Kind: KindRerank, Label: "gte-reranker-modernbert-base", Ref: "jolleyboy/gte-reranker-modernbert-base-GGUF:Q8_0", License: "Apache-2.0",
		File: ImageFile{Repo: "jolleyboy/gte-reranker-modernbert-base-GGUF", Rev: "574c2d4ed7565a72b965d491cc70f284292de864",
			Path: "gte-reranker-modernbert-base-Q8_0.gguf", Size: 160839552, SHA256: "a07b83e10287a8896bfdfaaf2a5a68381cf8a61c7007875563b3112c9d50206a"},
		Ctx: 8192, Args: []string{"--reranking", "--pooling", "rank", "-np", "4", "-b", "2048", "-ub", "2048"},
		MaxTokens: 1500, VRAMMB: 600, RerankTokPerSec: gteRerankTokPerSec, Logits: true, ScoreFloor: 0.1, ScoreGap: 0.3,
	},
}

// removedDocPresets are presets that are gone, with why: a config that
// still names one fails with that.
var removedDocPresets = map[string]string{
	"bge-reranker-v2-m3": "was removed: gte-reranker-modernbert-base is smaller, faster and ranks better",
}

func DocPresetNames(kind string) []string {
	var out []string
	for k, p := range DocModelPresets {
		if p.Kind == kind {
			out = append(out, k)
		}
	}
	sort.Strings(out)
	return out
}

// ModelID names an embedder's vectors: two files never share it, so vectors
// of two models are never compared.
func (p DocModelPreset) ModelID(key string) string {
	return key + "@" + p.File.SHA256[:16] + "/" + strconv.Itoa(p.Dims)
}

// DocModelEntry is one configured Docs model as it runs.
type DocModelEntry struct {
	Name   string
	Key    string
	Role   string
	Preset DocModelPreset
	Port   int
	GPU    int
	Extra  []string
}

func (c DocsConf) gpu() int {
	if c.GPU != nil {
		return *c.GPU
	}
	return defaultDocsGPU
}

func (c DocsConf) embedderPort() int {
	if c.EmbedderPort > 0 {
		return c.EmbedderPort
	}
	return defaultEmbedderPort
}

func (c DocsConf) rerankerPort() int {
	if c.RerankerPort > 0 {
		return c.RerankerPort
	}
	return defaultRerankerPort
}

// Models are the Docs models that run: none while Docs is off.
func (c DocsConf) Models() []DocModelEntry {
	if !c.Enabled {
		return nil
	}
	var out []DocModelEntry
	if k := strings.ToLower(strings.TrimSpace(c.Embedder)); k != "" {
		if p, ok := DocModelPresets[k]; ok && p.Kind == KindEmbed {
			out = append(out, DocModelEntry{Name: DocEmbedderName, Key: k, Role: RoleDocEmbed, Preset: p, Port: c.embedderPort(), GPU: c.gpu(), Extra: c.EmbedderArgs})
		}
	}
	if k := strings.ToLower(strings.TrimSpace(c.Reranker)); k != "" {
		if p, ok := DocModelPresets[k]; ok && p.Kind == KindRerank {
			out = append(out, DocModelEntry{Name: DocRerankerName, Key: k, Role: RoleDocRerank, Preset: p, Port: c.rerankerPort(), GPU: c.gpu(), Extra: c.RerankerArgs})
		}
	}
	return out
}

func (c DocsConf) Model(name string) (DocModelEntry, bool) {
	for _, e := range c.Models() {
		if e.Name == name {
			return e, true
		}
	}
	return DocModelEntry{}, false
}

// InstanceConf is the model's instance: its own context, slots and f16 KV
// cache; the global extra_args don't reach it. It starts once its file is
// in (docModels.Boot), not with the others.
func (e DocModelEntry) InstanceConf() InstanceConf {
	extra, ctx := e.LaunchArgs()
	jinja, f16 := false, "f16"
	return InstanceConf{Name: e.Name, Model: e.Preset.Ref, Port: e.Port, GPUIDs: []int{e.GPU}, ContextLength: &ctx, Jinja: &jinja,
		CacheTypeK: &f16, CacheTypeV: &f16, ExtraArgs: &extra, Role: e.Role}
}

// DocArgFlags are the flags with a value that the model's own args
// (embedder_args, reranker_args) may set again over the preset's or the
// launch's: each is passed once, the own args' (llama-server warns about a
// flag given twice and a later build may refuse it).
var DocArgFlags = [][]string{{"-c", "--ctx-size"}, {"-np", "--parallel"}, {"-b", "--batch-size"}, {"-ub", "--ubatch-size"}, {"--pooling"},
	{"-ngl", "--gpu-layers", "--n-gpu-layers"}, {"-ctk", "--cache-type-k"}, {"-ctv", "--cache-type-v"}, {"-mg", "--main-gpu"},
	{"-lv", "--verbosity", "--log-verbosity"}, {"-fit", "--fit"}}

// LaunchArgs are the model's flags after -c: the preset's, without those
// its own args set again, then its own; ctx is -c, its own args' when they
// give one.
func (e DocModelEntry) LaunchArgs() ([]string, int) {
	ctx := e.Preset.Ctx
	own := append([]string(nil), e.Extra...)
	if v := ArgValue(own, "-c", "--ctx-size"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			ctx, own = n, dropArg(own, "-c", "--ctx-size")
		}
	}
	preset := append([]string(nil), e.Preset.Args...)
	for _, names := range DocArgFlags {
		if ArgValue(own, names...) != "" {
			preset = dropArg(preset, names...)
		}
	}
	args := append(preset, own...)
	if e.Preset.NoJinja && !HasArg(args, "--jinja", "--no-jinja") {
		args = append(args, "--no-jinja")
	}
	return args, ctx
}

// dropArg is args without the flags names and their values.
func dropArg(args []string, names ...string) []string {
	var out []string
	for i := 0; i < len(args); i++ {
		a, hit := args[i], false
		for _, n := range names {
			if a == n {
				hit = true
				i++ // its value
			} else if strings.HasPrefix(a, n+"=") {
				hit = true
			}
		}
		if !hit {
			out = append(out, a)
		}
	}
	return out
}

// SlotCheck says what's wrong when the model's slots (-c over -np) or its
// micro-batch (-ub) are too small for its longest input.
func (e DocModelEntry) SlotCheck() error {
	args, ctx := e.LaunchArgs()
	np, _ := strconv.Atoi(ArgValue(args, "-np", "--parallel"))
	ub, _ := strconv.Atoi(ArgValue(args, "-ub", "--ubatch-size"))
	need := e.Preset.MaxTokens * 5 / 4
	key := "embedder_args"
	if e.Role == RoleDocRerank {
		key = "reranker_args"
	}
	switch {
	case np > 0 && ctx/np < need:
		return fmt.Errorf("docs.%s: -c %d over -np %d gives each slot %d tokens; %s's inputs need %d: raise -c to %d or more", key, ctx, np, ctx/np, e.Key, need, np*need)
	case ub > 0 && ub < need:
		return fmt.Errorf("docs.%s: -ub %d is under %s's longest input (%d tokens)", key, ub, e.Key, need)
	}
	return nil
}

// checkModels checks the model keys of the docs section.
func (c DocsConf) checkModels() []error {
	var errs []error
	pick := func(key, val, kind string) {
		k := strings.ToLower(strings.TrimSpace(val))
		if k == "" {
			return
		}
		if p, ok := DocModelPresets[k]; !ok || p.Kind != kind {
			names := DocPresetNames(kind)
			use := names[len(names)-1]
			if len(names) > 1 {
				use = strings.Join(names[:len(names)-1], ", ") + " or " + use
			}
			if why, gone := removedDocPresets[k]; gone {
				errs = append(errs, fmt.Errorf("docs.%s %q %s; use %s, or leave it out", key, val, why, use))
				return
			}
			errs = append(errs, fmt.Errorf("docs.%s %q is unknown; use %s, or leave it out", key, val, use))
		}
	}
	pick("embedder", c.Embedder, KindEmbed)
	pick("reranker", c.Reranker, KindRerank)
	for _, e := range c.Models() {
		if err := e.SlotCheck(); err != nil {
			errs = append(errs, err)
		}
	}
	if c.RerankTop != 0 && (c.RerankTop < minRerankTop || c.RerankTop > maxRerankTop) {
		errs = append(errs, fmt.Errorf("docs.rerank_top must be from %d to %d (0 means %d)", minRerankTop, maxRerankTop, RagRerankTop))
	}
	if c.RerankSeconds != 0 && (c.RerankSeconds < minRerankSeconds || c.RerankSeconds > maxRerankSeconds) {
		errs = append(errs, fmt.Errorf("docs.rerank_seconds must be from %d to %d (0 means %d)", minRerankSeconds, maxRerankSeconds, int(RerankBudget/time.Second)))
	}
	if c.GPU != nil && *c.GPU < 0 {
		errs = append(errs, fmt.Errorf("docs.gpu must be >= 0"))
	}
	for key, p := range map[string]int{"embedder_port": c.EmbedderPort, "reranker_port": c.RerankerPort} {
		if p != 0 && !validPort(p) {
			errs = append(errs, fmt.Errorf("docs.%s must be 1-65535", key))
		}
	}
	if c.embedderPort() == c.rerankerPort() && strings.TrimSpace(c.Embedder) != "" && strings.TrimSpace(c.Reranker) != "" {
		errs = append(errs, fmt.Errorf("docs.embedder_port and docs.reranker_port are both %d", c.embedderPort()))
	}
	return errs
}

// checkAgainst reports Docs models whose port or name another part of the
// config uses.
func (c DocsConf) checkAgainst(cfg *Config) []error {
	var errs []error
	for _, e := range c.Models() {
		if e.Port == cfg.ManagerPort {
			errs = append(errs, fmt.Errorf("docs: %s's port %d is AI Hub's own port", e.Name, e.Port))
		}
		if r := cfg.ImageRecognition; r.Enabled && r.port() == e.Port {
			errs = append(errs, fmt.Errorf("docs: %s's port %d is the image reader's port", e.Name, e.Port))
		}
		if p := cfg.PromptEnhancer; p.ownInstance() && p.port() == e.Port {
			errs = append(errs, fmt.Errorf("docs: %s's port %d is the prompt enhancer's port", e.Name, e.Port))
		}
		var others []InstanceConf
		if cfg.ImageGeneration.Enabled {
			for _, ie := range cfg.ImageGeneration.Entries() {
				others = append(others, ie.InstanceConf())
			}
		}
		if cfg.TextToSpeech.Enabled {
			for _, se := range cfg.TextToSpeech.Entries() {
				others = append(others, se.InstanceConf())
			}
		}
		for _, o := range others {
			if o.Port == e.Port {
				errs = append(errs, fmt.Errorf("docs: %s's port %d is %s's port", e.Name, e.Port, o.Name))
			}
			if o.Name == e.Name {
				errs = append(errs, fmt.Errorf("%s: the name belongs to Docs search (Settings, Add-ons, Documents)", o.Name))
			}
		}
	}
	return errs
}

// clash reports an instance that would collide with a Docs model.
func (c DocsConf) clash(ic InstanceConf) error {
	for _, e := range c.Models() {
		if ic.Name == e.Name {
			return fmt.Errorf("the name %q belongs to Docs search (Settings, Add-ons, Documents); pick another name", e.Name)
		}
		if ic.Port == e.Port {
			return fmt.Errorf("port %d is used by Docs search's %s (Settings, Add-ons, Documents); pick another port", ic.Port, e.Name)
		}
	}
	return nil
}
