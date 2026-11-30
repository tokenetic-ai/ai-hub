package catalog

import (
	"encoding/json"
	"math"
	"slices"
	"strings"
)

// The memory a model needs at a context, the way ODS estimates it before
// anything is downloaded (ODS extensions/services/dashboard-api/
// model_memory.py, rewritten in Go): weights, the KV cache for the context,
// recurrent state, and compute overhead. Models whose whole layout is known
// get this "architecture" estimate; the others ODS's legacy one: weights
// plus a KV cache guessed from the attention heads, or from the size.

const (
	gib                  = 1024.0 * 1024 * 1024
	mib                  = 1024.0 * 1024
	overheadBaseGiB      = 0.35
	overheadPerWeightGiB = 0.015
	defaultCheckpoints   = 32
	swaUbatchCells       = 512
	swaCellPadding       = 256
	discreteMarginMinGiB = 0.25
	discreteMarginFrac   = 0.03
	minimumContext       = 8192
)

var contextSteps = []int{8192, 16384, 32768, 65536}

// defaultContext is the context a model is set up with when it fits:
// plenty for a long chat or a document; comfortableContext the least a
// recommended model gets.
const (
	defaultContext     = 65536
	comfortableContext = 32768
)

// cacheElementBytes is bytes per cached element for --cache-type-k/-v.
var cacheElementBytes = map[string]float64{
	"f32": 4, "f16": 2, "bf16": 2,
	"q8_0": 34.0 / 32, "q5_1": 24.0 / 32, "q5_0": 22.0 / 32,
	"q4_1": 20.0 / 32, "q4_0": 18.0 / 32, "iq4_nl": 18.0 / 32,
}

func elementBytes(t string) float64 {
	if b, ok := cacheElementBytes[strings.ToLower(strings.TrimSpace(t))]; ok {
		return b
	}
	return 2
}

// Estimate is one model at one context.
type Estimate struct {
	Context   int     `json:"context"`
	DeviceGiB float64 `json:"device_gib"` // must fit in VRAM (or RAM without a GPU)
	TotalGiB  float64 `json:"total_gib"`  // plus host-side context checkpoints
	Method    string  `json:"method"`     // "architecture" or "legacy"
}

// round2 rounds like Python's round(x, 2) for the values here.
func round2(x float64) float64 { return math.RoundToEven(x*100) / 100 }

// headsKV is attention_head_count_kv: one number, or one per layer.
func (e *Model) headsKV() (one float64, perLayer []float64) {
	if len(e.AttentionHeadCountKV) == 0 {
		return 0, nil
	}
	if json.Unmarshal(e.AttentionHeadCountKV, &perLayer) == nil {
		return 0, perLayer
	}
	_ = json.Unmarshal(e.AttentionHeadCountKV, &one)
	return one, nil
}

// completePerLayer is the per-layer list when it covers every layer.
func (e *Model) completePerLayer() []float64 {
	_, per := e.headsKV()
	if per != nil && e.BlockCount > 0 && len(per) == int(e.BlockCount) {
		return per
	}
	return nil
}

func (e *Model) kvLayerCount() int {
	blocks := int(e.BlockCount)
	if blocks <= 0 {
		return 0
	}
	if n := int(e.AttentionLayerCount); n > 0 {
		return min(n, blocks)
	}
	if per := e.completePerLayer(); per != nil {
		n := 0
		for _, h := range per {
			if h > 0 {
				n++
			}
		}
		return n
	}
	if _, per := e.headsKV(); per != nil {
		return 0
	}
	if iv := int(e.FullAttentionInterval); iv > 1 {
		return blocks / iv
	}
	return blocks
}

func (e *Model) kvHeadLayers() float64 {
	if per := e.completePerLayer(); per != nil {
		var s float64
		for _, h := range per {
			if h > 0 {
				s += h
			}
		}
		return s
	}
	one, per := e.headsKV()
	if per != nil || one <= 0 {
		return 0
	}
	return one * float64(e.kvLayerCount())
}

func (e *Model) kvDimensions() (k, v float64) {
	var derived float64
	if e.EmbeddingLength > 0 && e.AttentionHeadCount > 0 {
		derived = e.EmbeddingLength / e.AttentionHeadCount
	}
	k = firstPositive(e.AttentionKeyLength, derived)
	v = firstPositive(e.AttentionValueLength, derived)
	return
}

func firstPositive(xs ...float64) float64 {
	for _, x := range xs {
		if x > 0 {
			return x
		}
	}
	return 0
}

// kvBytesPerToken is KV-cache bytes per context token; 0 when the layout
// isn't known.
func (e *Model) kvBytesPerToken(cacheK, cacheV string) float64 {
	hl := e.kvHeadLayers()
	k, v := e.kvDimensions()
	if hl <= 0 || k <= 0 || v <= 0 {
		return 0
	}
	return hl * (k*elementBytes(cacheK) + v*elementBytes(cacheV))
}

func (e *Model) swaBytesPerCell(cacheK, cacheV string) float64 {
	if e.SlidingWindow <= 0 || e.SlidingWindowLayerCount <= 0 || e.SlidingWindowHeadCountKV <= 0 || e.SlidingWindowKeyLength <= 0 {
		return 0
	}
	vd := firstPositive(e.SlidingWindowValueLength, e.SlidingWindowKeyLength)
	return e.SlidingWindowLayerCount * e.SlidingWindowHeadCountKV * (e.SlidingWindowKeyLength*elementBytes(cacheK) + vd*elementBytes(cacheV))
}

func (e *Model) swaCells(context, parallel int) int {
	w := int(e.SlidingWindow)
	if w <= 0 {
		return 0
	}
	cells := w*max(parallel, 1) + swaUbatchCells
	padded := (cells + swaCellPadding - 1) / swaCellPadding * swaCellPadding
	return min(context, padded)
}

func (e *Model) architectureComplete() bool {
	return e.kvBytesPerToken("f16", "f16") > 0 && e.RecurrentStateBytes != nil && *e.RecurrentStateBytes >= 0
}

// paramBillions is the model's size in billions of parameters: the
// catalog's, or a guess from the 4-bit file's size.
func (e *Model) paramBillions(weights float64) float64 {
	if e.ParamsB > 0 {
		return e.ParamsB
	}
	return max(weights/mib/600, 1)
}

// cacheSettings are the KV cache types and sequences of the estimate:
// llama.cpp's defaults, which the instances AI Hub sets up keep.
type cacheSettings struct {
	k, v        string
	checkpoints int // -1: llama.cpp's default
	parallel    int
}

func defaultCache() cacheSettings { return cacheSettings{"f16", "f16", -1, 1} }

// estimate is the memory the model needs at context with these caches,
// with weightBytes of weights (the quantization's files and the vision
// projector).
func (e *Model) estimate(weightBytes float64, context int, c cacheSettings) Estimate {
	ctx := max(context, minimumContext)
	if e.architectureComplete() {
		perToken := e.kvBytesPerToken(c.k, c.v)
		weights := weightBytes / gib
		seqs := max(c.parallel, 1)
		swaPerCell := e.swaBytesPerCell(c.k, c.v)
		swaKV := swaPerCell * float64(e.swaCells(ctx, seqs)) / gib
		kv := perToken*float64(ctx)/gib + swaKV
		state := *e.RecurrentStateBytes
		recurrent := state * float64(seqs) / gib
		overhead := overheadBaseGiB + overheadPerWeightGiB*weights
		cps := defaultCheckpoints
		if c.checkpoints >= 0 {
			cps = c.checkpoints
		}
		swaState := swaPerCell * float64(e.swaCells(ctx, 1))
		host := float64(cps) * (state + swaState) * float64(seqs) / gib
		device := weights + kv + recurrent + overhead
		return Estimate{Context: ctx, DeviceGiB: round2(device), TotalGiB: round2(device + host), Method: "architecture"}
	}
	// Legacy: weights, the KV cache as if every layer held one, and
	// ODS's overhead.
	weights := weightBytes / gib
	device := round2(weights + e.legacyKV(weightBytes, ctx) + overheadBaseGiB + overheadPerWeightGiB*weights)
	return Estimate{Context: ctx, DeviceGiB: device, TotalGiB: device, Method: "legacy"}
}

func (e *Model) legacyKV(weightBytes float64, ctx int) float64 {
	if per := e.kvBytesPerToken("f16", "f16"); per > 0 {
		return round2(per * float64(ctx) / gib)
	}
	perK := min(max(e.paramBillions(weightBytes)*0.12, 0.35), 3.5)
	return round2(perK * float64(ctx) / 32768)
}

// fitMargin is what an estimate must leave free: on a graphics
// card, max(0.25 GiB, 3%) for the display and other programs.
func fitMargin(capacity float64, class string) float64 {
	if class != classDiscrete || capacity <= 0 {
		return 0
	}
	return round2(max(discreteMarginMinGiB, discreteMarginFrac*capacity))
}

func memoryFits(required, capacity float64, class string) bool {
	return required <= capacity-fitMargin(capacity, class)+1e-9
}

// contexts are the contexts to try, longest first: the model's own (at
// most defaultContext), then the shorter steps down to 8K.
func (e *Model) contexts() []int {
	top := defaultContext
	if e.ContextLength > 0 {
		top = min(e.ContextLength, defaultContext)
	}
	out := []int{top}
	for _, s := range contextSteps {
		if s < top && s >= minimumContext {
			out = append(out, s)
		}
	}
	slices.SortFunc(out, func(a, b int) int { return b - a })
	return slices.Compact(out)
}
