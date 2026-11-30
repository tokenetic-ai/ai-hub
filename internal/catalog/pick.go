package catalog

import (
	"cmp"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strings"
	"time"
)

// Fitting a model to a machine, and picking the models to recommend. The
// memory class and the share of memory a model may use are ODS's (its
// installer's select-model.py); the choice is AI Hub's own: among popular,
// recent, general chat models whose 4-bit file fits with a 32K context or
// more and answers at a comfortable pace here, the most downloaded of the
// strongest.

const (
	classDiscrete = "discrete"
	classUnified  = "unified"
	classCPU      = "cpu"

	// recommendBits is the quantization a recommended model uses: Unsloth's
	// default, the usual balance of quality and size.
	recommendBits = "4-bit"
	// minDownloads and maxAgeDays: a recommended model is one many people
	// use now (downloads in the 30 days before the list was fetched), from
	// the last year.
	minDownloads = 50000
	maxAgeDays   = 365
)

// recommendMakers are the labs a recommended model comes from: those whose
// open models most people run at home. The library shows every model; this
// only keeps the three picks to well-known names.
var recommendMakers = []string{"Qwen", "Google", "Meta", "Mistral AI", "Microsoft", "OpenAI", "NVIDIA", "IBM",
	"DeepSeek", "Z.ai", "Moonshot AI", "MiniMax", "Liquid AI", "Ai2", "Hugging Face", "Tencent", "Baidu", "Thinking Machines"}

// special are names of models made for one job (reading text in images,
// safety filters, translation, writing image prompts) or a variant of
// another (with prediction heads for speculative decoding): never picked.
var special = regexp.MustCompile(`(?i)ocr|guard|translat|-mt\b|-pup\b|-mtp\b|embed|rerank`)

// speedBudgetGiB is the most weights one token may read on each kind of
// machine for the answer to come at a comfortable pace (about ten words a
// second or more): a Mac's memory and a PC's RAM are much slower than a
// graphics card's. A mixture-of-experts model reads only its active part.
var speedBudgetGiB = map[string]float64{classUnified: 14, classCPU: 5}

// GPU is a graphics card and its memory.
type GPU struct {
	Index int    `json:"index"`
	Name  string `json:"name"`
	MemMB int64  `json:"mem_mb"`
}

// Hardware is the machine a model is picked for.
type Hardware struct {
	// Backend is AI Hub's gpu_backend: metal, cuda, rocm, rocm_rocr, vulkan.
	Backend string `json:"backend"`
	GPUs    []GPU  `json:"gpus"`
	RAMMB   int64  `json:"ram_mb"`
	// Arch is the processor (Go's GOARCH: amd64, arm64).
	Arch string `json:"arch"`
}

// vendor is ODS's backend name: nvidia, amd, apple, intel, or cpu.
func (h Hardware) vendor() string {
	switch h.Backend {
	case "metal":
		return "apple"
	case "cuda":
		return "nvidia"
	case "rocm", "rocm_rocr":
		return "amd"
	}
	if len(h.GPUs) == 0 {
		return "cpu"
	}
	name := strings.ToLower(h.GPUs[0].Name)
	switch {
	case strings.Contains(name, "nvidia") || strings.Contains(name, "geforce") || strings.Contains(name, "rtx"):
		return "nvidia"
	case strings.Contains(name, "amd") || strings.Contains(name, "radeon") || strings.Contains(name, "instinct"):
		return "amd"
	case strings.Contains(name, "intel") || strings.Contains(name, "arc"):
		return "intel"
	}
	return "unknown"
}

// Class is the memory class: unified (a Mac), cpu (no graphics card), or
// discrete.
func (h Hardware) Class() string {
	switch {
	case h.vendor() == "apple":
		return classUnified
	case len(h.GPUs) == 0 || h.biggestGPU().MemMB <= 0:
		return classCPU
	}
	return classDiscrete
}

func (h Hardware) biggestGPU() GPU {
	best := GPU{Index: -1}
	for _, g := range h.GPUs {
		if g.MemMB > best.MemMB {
			best = g
		}
	}
	return best
}

// ramGB is the RAM in whole GB, as ODS's installer passes it.
func (h Hardware) ramGB() float64 { return math.Round(float64(h.RAMMB) / 1024) }

// Capacity is the memory a model may use, in GiB: a Mac's 55% of RAM; a
// third of RAM (3 to 8 GiB) without a graphics card; else the biggest card.
func (h Hardware) Capacity() float64 {
	switch h.Class() {
	case classUnified:
		return max(h.ramGB()*0.55, 2)
	case classCPU:
		return min(max(h.ramGB()*0.35, 3), 8)
	}
	return float64(h.biggestGPU().MemMB) / 1024
}

// Choice is a model, in one quantization, fitted to a machine.
type Choice struct {
	Model   *Model   `json:"-"`
	Variant *Variant `json:"-"`
	// Context is the context it runs at here: the model's own up to 64K, or
	// a shorter one so it fits.
	Context    int     `json:"context"`
	RequiredGB float64 `json:"required_gb"`
	CapacityGB float64 `json:"capacity_gb"`
	Class      string  `json:"class"`
	// GPU is the card it goes on (-1: none, or a Mac's).
	GPU int `json:"gpu"`
	// Comfortable: it fits with a 32K context or more (or its own longest).
	Comfortable bool `json:"comfortable"`
	// Fast: it answers at a comfortable pace here.
	Fast   bool   `json:"fast"`
	Reason string `json:"reason"`
}

// weightBytes is what a quantization loads: its files and the projector.
func (m *Model) weightBytes(v *Variant) float64 {
	b := float64(v.SizeBytes)
	if m.Projector != nil {
		b += float64(m.Projector.Size)
	}
	return b
}

// FitVariant fits one quantization to h at the longest context that fits;
// false when it doesn't fit even at 8K.
func (c *Catalog) FitVariant(m *Model, v *Variant, h Hardware) (Choice, bool) {
	class, capacity := h.Class(), h.Capacity()
	ch := Choice{Model: m, Variant: v, CapacityGB: capacity, Class: class, GPU: -1}
	if class == classDiscrete {
		ch.GPU = h.biggestGPU().Index
	}
	w := m.weightBytes(v)
	for _, ctx := range m.contexts() {
		est := m.estimate(w, ctx, defaultCache())
		req := est.DeviceGiB
		if class == classCPU {
			req = est.TotalGiB
		}
		if !memoryFits(req, capacity, class) {
			continue
		}
		ch.Context, ch.RequiredGB = ctx, req
		want := comfortableContext
		if m.ContextLength > 0 {
			want = min(want, m.ContextLength)
		}
		ch.Comfortable = ctx >= want
		ch.Fast = m.fast(v, class)
		ch.Reason = reason(h, ch)
		return ch, true
	}
	return Choice{}, false
}

// fast: one token reads no more than the machine's speed budget.
func (m *Model) fast(v *Variant, class string) bool {
	budget, ok := speedBudgetGiB[class]
	if !ok {
		return true
	}
	active := float64(v.SizeBytes) / gib
	if m.ActiveParamsB > 0 && m.ParamsB > m.ActiveParamsB {
		active *= m.ActiveParamsB / m.ParamsB
	}
	return active <= budget
}

// Best is the quantization to offer first for m on h: 4-bit when it fits
// comfortably, else the best smaller one that does; failing that, the best
// that fits at a shorter context. False when none fits.
func (c *Catalog) Best(m *Model, h Hardware) (Choice, bool) {
	at := slices.IndexFunc(m.Variants, func(v Variant) bool { return v.Bits == recommendBits })
	if at < 0 {
		at = len(m.Variants) - 1
	}
	// 4-bit, then down the ladder; then up it (a model with no 4-bit).
	order := []int{}
	for i := at; i >= 0; i-- {
		order = append(order, i)
	}
	for i := at + 1; i < len(m.Variants); i++ {
		order = append(order, i)
	}
	var fallback *Choice
	for _, i := range order {
		ch, ok := c.FitVariant(m, &m.Variants[i], h)
		if !ok {
			continue
		}
		if ch.Comfortable {
			return ch, true
		}
		if fallback == nil {
			fallback = &ch
		}
	}
	if fallback != nil {
		return *fallback, true
	}
	return Choice{}, false
}

// Recommendable: a popular, recent, general chat model (not a coding one)
// from a well-known lab, with a 4-bit file.
func (c *Catalog) Recommendable(m *Model) bool {
	if m.Code || m.Downloads < minDownloads || !slices.Contains(recommendMakers, m.Maker) || special.MatchString(m.ID) {
		return false
	}
	if age, ok := c.ageDays(m); !ok || age > maxAgeDays {
		return false
	}
	_, ok := m.bits(recommendBits)
	return ok
}

func (m *Model) bits(b string) (*Variant, bool) {
	for i := range m.Variants {
		if m.Variants[i].Bits == b {
			return &m.Variants[i], true
		}
	}
	return nil, false
}

// ageDays is how old the model was when the list was fetched.
func (c *Catalog) ageDays(m *Model) (int, bool) {
	made, err := time.Parse(time.DateOnly, m.Created)
	if err != nil {
		return 0, false
	}
	at, err := time.Parse(time.DateOnly, c.Source.Fetched)
	if err != nil {
		return 0, false
	}
	return int(at.Sub(made).Hours() / 24), true
}

// strength ranks models by what they can do: their parameters, a
// mixture-of-experts model counting as the geometric mean of its total and
// active ones.
func (c *Catalog) strength(m *Model) float64 {
	p := m.ParamsB
	if m.ActiveParamsB > 0 && m.ParamsB > m.ActiveParamsB {
		p = math.Sqrt(m.ParamsB * m.ActiveParamsB)
	}
	return math.Round(p*100) / 100
}

// Pick ranks the models to recommend for h: the recommendable ones whose
// 4-bit file fits comfortably and is fast enough here. Those at least half
// as strong as the strongest of them come first, the most downloaded first
// (what most people with such a machine run); then the rest, strongest
// first. The first three come from three different makers when the list
// allows, so the admin has a real choice.
func (c *Catalog) Pick(h Hardware) []Choice {
	type ranked struct {
		Choice
		score float64
		top   bool
	}
	var all []ranked
	best := 0.0
	for i := range c.Models {
		m := &c.Models[i]
		if !c.Recommendable(m) {
			continue
		}
		v, _ := m.bits(recommendBits)
		ch, ok := c.FitVariant(m, v, h)
		if !ok || !ch.Comfortable || !ch.Fast {
			continue
		}
		r := ranked{Choice: ch, score: c.strength(m)}
		best = max(best, r.score)
		all = append(all, r)
	}
	for i := range all {
		all[i].top = all[i].score >= best/2
	}
	slices.SortStableFunc(all, func(a, b ranked) int {
		if a.top != b.top {
			if a.top {
				return -1
			}
			return 1
		}
		if a.top && a.Model.Downloads != b.Model.Downloads {
			return b.Model.Downloads - a.Model.Downloads
		}
		if a.score != b.score {
			return cmp.Compare(b.score, a.score)
		}
		if a.Model.Created != b.Model.Created {
			return strings.Compare(b.Model.Created, a.Model.Created)
		}
		return strings.Compare(a.Model.ID, b.Model.ID)
	})
	var top, rest []Choice
	makers := map[string]bool{}
	for _, r := range all {
		if len(top) < 3 && !makers[r.Model.Maker] {
			makers[r.Model.Maker] = true
			top = append(top, r.Choice)
			continue
		}
		rest = append(rest, r.Choice)
	}
	return append(top, rest...)
}

// reason says in plain words why the model fits.
func reason(h Hardware, c Choice) string {
	need := fmt.Sprintf("about %.0f GB", math.Ceil(c.RequiredGB))
	switch c.Class {
	case classUnified:
		return fmt.Sprintf("Fits this Mac's %.0f GB of memory (a model may use about %.0f GB of it): needs %s at a %s context", h.ramGB(), c.CapacityGB, need, kctx(c.Context))
	case classCPU:
		return fmt.Sprintf("Runs on the processor, as no graphics card was found: needs %s of this computer's %.0f GB at a %s context", need, h.ramGB(), kctx(c.Context))
	}
	g := h.biggestGPU()
	return fmt.Sprintf("Fits your %.0f GB graphics card (%s): needs %s at a %s context", float64(g.MemMB)/1024, g.Name, need, kctx(c.Context))
}

func kctx(n int) string {
	if n >= 1024 {
		return fmt.Sprintf("%dK", n/1024)
	}
	return fmt.Sprint(n)
}
