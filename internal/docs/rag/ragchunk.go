package rag

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// The chunker cuts a source's text into passages for the search index:
// first at headings, then at paragraphs, up to a size budget. A table or a
// code block stays whole when it fits; a table that doesn't is cut between
// rows, and each later piece repeats the header rows (Lead). Every chunk is
// exactly text[Start:End] of the stored text, so a citation can point at
// it, and knows its page and heading path.

// ChunkerVersion goes into each source's index signature: changing how text
// is cut re-indexes every source at the next start.
const ChunkerVersion = 1

// ChunkSize is the chunker's budget in tokens as Count measures them.
// Blocks are packed up to Target; a piece smaller than Min joins the next.
type ChunkSize struct {
	Target int
	Min    int
	Count  func(string) int // nil: estimateTokens
}

// DefaultChunkSize is ~450 tokens (the size the research found best for
// passages), merging pieces under ~100.
var DefaultChunkSize = ChunkSize{Target: 450, Min: 100}

func (s ChunkSize) count(t string) int {
	if s.Count != nil {
		return s.Count(t)
	}
	return EstimateTokens(t)
}

// RagChunk is one passage of a source.
type RagChunk struct {
	Seq     int
	Section string // the heading path, "Install › ROCm"
	Lead    string // a cut table's header rows, for a piece after the first
	Page    int    // 1-based page of Start; 0 when the pages aren't known
	PageTo  int    // page of the last byte
	Start   int    // byte offsets in the source's text
	End     int
	Tokens  int // Lead and Text
	Text    string
	// Ctx is what search reads with the chunk besides its text (the
	// source's summary: searchContext); PCtx is the passage's own
	// description (docctx.go), once all of its source's passages have one.
	// The chat model gets neither.
	Ctx  string
	PCtx string
}

// ChunkOpts says what kind of text it is.
type ChunkOpts struct {
	// Table: every run of lines is a table whose first line is the header
	// (CSV and TSV files).
	Table bool
}

const (
	blkPara = iota
	BlkHeading
	blkFence
	blkTable
)

type chunkBlock struct {
	Kind       int
	start, end int // end excludes the last line's newline
	Level      int // heading level
	Title      string
	headEnd    int // table: where the rows after the header start
}

var (
	atxRe     = regexp.MustCompile(`^ {0,3}(#{1,6})(?:[ \t]+(.*?))?[ \t#]*$`)
	fenceRe   = regexp.MustCompile("^ {0,3}(`{3,}|~{3,})")
	setextRe  = regexp.MustCompile(`^ {0,3}(=+|-+)[ \t]*$`)
	tableSep  = regexp.MustCompile(`^\s*\|?\s*:?-{2,}`)
	sentEndRe = regexp.MustCompile(`[.!?…]["'”’)\]]*\s+`)
)

type textLine struct{ start, end int }

func splitLines(text string) []textLine {
	var out []textLine
	for i := 0; i < len(text); {
		j := strings.IndexByte(text[i:], '\n')
		if j < 0 {
			out = append(out, textLine{i, len(text)})
			break
		}
		out = append(out, textLine{i, i + j})
		i += j + 1
	}
	return out
}

// ChunkBlocks splits a text into headings, paragraphs, code blocks and
// tables. A block never spans a page start.
func ChunkBlocks(text string, starts []int, opts ChunkOpts) []chunkBlock {
	lines := splitLines(text)
	pageAt := map[int]bool{}
	for _, s := range starts {
		pageAt[s] = true
	}
	var out []chunkBlock
	var cur *chunkBlock
	curLines := 0
	closeCur := func() {
		if cur != nil {
			out = append(out, *cur)
			cur, curLines = nil, 0
		}
	}
	isTableLine := func(s string) bool { return strings.HasPrefix(strings.TrimSpace(s), "|") }
	for i := 0; i < len(lines); i++ {
		ln := lines[i]
		s := text[ln.start:ln.end]
		if pageAt[ln.start] {
			closeCur()
		}
		if strings.TrimSpace(s) == "" {
			closeCur()
			continue
		}
		if m := fenceRe.FindStringSubmatch(s); m != nil && !opts.Table {
			closeCur()
			mark := m[1]
			end := ln.end
			for j := i + 1; j < len(lines); j++ {
				t := strings.TrimSpace(text[lines[j].start:lines[j].end])
				end, i = lines[j].end, j
				if strings.HasPrefix(t, mark[:3]) && strings.Trim(t, mark[:1]) == "" && len(t) >= len(mark) {
					break
				}
			}
			out = append(out, chunkBlock{Kind: blkFence, start: ln.start, end: end})
			continue
		}
		if m := atxRe.FindStringSubmatch(s); m != nil && !opts.Table && strings.TrimSpace(m[2]) != "" {
			closeCur()
			out = append(out, chunkBlock{Kind: BlkHeading, start: ln.start, end: ln.end, Level: len(m[1]), Title: headingTitle(m[2])})
			continue
		}
		if cur != nil && cur.Kind == blkPara && curLines == 1 && setextRe.MatchString(s) && !opts.Table {
			lvl := 1
			if strings.Contains(s, "-") {
				lvl = 2
			}
			title := headingTitle(strings.TrimSpace(text[cur.start:cur.end]))
			out = append(out, chunkBlock{Kind: BlkHeading, start: cur.start, end: ln.end, Level: lvl, Title: title})
			cur, curLines = nil, 0
			continue
		}
		if opts.Table || isTableLine(s) {
			if cur == nil || cur.Kind != blkTable {
				closeCur()
				cur = &chunkBlock{Kind: blkTable, start: ln.start, end: ln.end, headEnd: -1}
				curLines = 1
				continue
			}
			if curLines == 1 {
				cur.headEnd = ln.start // the header is the first line, with a separator line also the second
				if !opts.Table && tableSep.MatchString(s) {
					cur.headEnd = -2
				}
			} else if curLines == 2 && cur.headEnd == -2 {
				cur.headEnd = ln.start
			}
			cur.end = ln.end
			curLines++
			continue
		}
		if cur == nil || cur.Kind != blkPara {
			closeCur()
			cur = &chunkBlock{Kind: blkPara, start: ln.start, end: ln.end}
			curLines = 1
			continue
		}
		cur.end = ln.end
		curLines++
	}
	closeCur()
	for i := range out {
		if out[i].Kind == blkTable && out[i].headEnd < 0 {
			out[i].headEnd = out[i].end // a table of only a header
		}
	}
	return out
}

func headingTitle(s string) string {
	return textx.CutRunes(strings.Join(strings.Fields(s), " "), 120)
}

// ChunkText cuts a source's text into chunks; starts are its page starts
// (byte offsets), nil without pages.
func ChunkText(text string, starts []int, opts ChunkOpts, size ChunkSize) []RagChunk {
	if size.Target <= 0 {
		size = DefaultChunkSize
	}
	if size.Min <= 0 || size.Min > size.Target {
		size.Min = size.Target / 4
	}
	if !SortedWithin(starts, len(text)) {
		starts = nil
	}
	p := &packer{text: text, starts: starts, size: size}
	for _, b := range ChunkBlocks(text, starts, opts) {
		p.add(b)
	}
	p.flush()
	p.mergeLast()
	for i := range p.out {
		p.out[i].Seq = i
	}
	return p.out
}

type heading struct {
	level int
	title string
}

type packer struct {
	text   string
	starts []int
	size   ChunkSize
	out    []RagChunk

	stack []heading
	// the chunk being filled
	open       bool
	start, end int
	tokens     int
	lead       string
	// shares are the chunk's content tokens per heading path: its section is
	// the path most of it is under; heads is the path after its headings
	// while it has no content.
	shares map[string]int
	order  []string
	heads  string
	// The headings the chunk ends with belong to what follows them: tailAt
	// is where they start (-1: none), tailEnd the chunk's end before them.
	tailAt, tailEnd, tailTokens int
}

// section is the heading path most of the open chunk's content is under,
// the earliest on a tie.
func (p *packer) section() string {
	best, n := p.heads, 0
	for _, s := range p.order {
		if p.shares[s] > n {
			best, n = s, p.shares[s]
		}
	}
	return best
}

func (p *packer) path() string {
	parts := make([]string, len(p.stack))
	for i, h := range p.stack {
		parts[i] = h.title
	}
	return strings.Join(parts, " › ")
}

func (p *packer) reopen(start int) {
	p.open, p.start, p.tokens, p.lead, p.tailAt = true, start, 0, "", -1
	p.shares, p.order, p.heads = map[string]int{}, nil, p.path()
}

func (p *packer) take(start, end, tokens int, head bool) {
	if !p.open {
		p.reopen(start)
	}
	if head {
		if p.tailAt < 0 {
			p.tailAt, p.tailEnd, p.tailTokens = start, p.end, 0
		}
		p.tailTokens += tokens
		if len(p.order) == 0 {
			p.heads = p.path()
		}
	} else {
		path := p.path()
		if _, ok := p.shares[path]; !ok {
			p.order = append(p.order, path)
		}
		p.shares[path] += tokens
		p.tailAt = -1
	}
	p.end = end
	p.tokens += tokens
}

// body is the chunk's size without the headings it ends with.
func (p *packer) body() int {
	if p.tailAt >= 0 {
		return p.tokens - p.tailTokens
	}
	return p.tokens
}

// cut ends the chunk before what comes next. Headings it ends with go on
// into the next chunk; a chunk of only headings stays open.
func (p *packer) cut() {
	switch {
	case !p.open:
	case p.tailAt < 0:
		p.flush()
	case p.tailAt > p.start:
		at, end, tokens := p.tailAt, p.end, p.tailTokens
		p.end = p.tailEnd
		p.flush()
		p.reopen(at)
		p.end, p.tokens = end, tokens
		p.tailAt, p.tailEnd, p.tailTokens = at, at, tokens
	}
}

func (p *packer) flush() {
	if !p.open {
		return
	}
	text := p.text[p.start:p.end]
	tokens := p.size.count(text)
	if p.lead != "" {
		tokens += p.size.count(p.lead)
	}
	p.out = append(p.out, RagChunk{Section: p.section(), Lead: p.lead, Page: PageOf(p.starts, p.start), PageTo: PageOf(p.starts, p.end-1),
		Start: p.start, End: p.end, Tokens: tokens, Text: text})
	p.open = false
}

// PageOf is the 1-based page holding byte off; 0 without pages.
func PageOf(starts []int, off int) int {
	n := 0
	for i, s := range starts {
		if s > off {
			break
		}
		n = i + 1
	}
	return n
}

func (p *packer) add(b chunkBlock) {
	t := p.size.count(p.text[b.start:b.end])
	if b.Kind == BlkHeading {
		if p.open && p.body() >= p.size.Min {
			p.cut()
		}
		for len(p.stack) > 0 && p.stack[len(p.stack)-1].level >= b.Level {
			p.stack = p.stack[:len(p.stack)-1]
		}
		p.stack = append(p.stack, heading{b.Level, b.Title})
		p.take(b.start, b.end, t, true)
		return
	}
	switch {
	case t > p.size.Target:
		p.addBig(b)
	case p.open && p.tokens+t > p.size.Target && p.body() >= p.size.Min:
		p.cut()
		p.take(b.start, b.end, t, false)
	default:
		p.take(b.start, b.end, t, false)
	}
}

// addBig cuts a block over the budget into pieces: a table between rows, a
// code block between lines, a paragraph between lines, then sentences, then
// words. The last piece stays open so small blocks after it can join.
func (p *packer) addBig(b chunkBlock) {
	if p.open && p.body() >= p.size.Min {
		p.cut()
	}
	lead, leadTok := "", 0
	if b.Kind == blkTable && b.headEnd > b.start && b.headEnd < b.end {
		lead = strings.TrimRight(p.text[b.start:b.headEnd], "\n")
		leadTok = p.size.count(lead)
	}
	units := p.units(b.start, b.end)
	for i, first := 0, true; i < len(units); first = false {
		room := p.size.Target
		switch {
		case first && p.open:
			room = max(p.size.Target-p.tokens, p.size.Min)
		case !first && lead != "":
			room = max(p.size.Target-leadTok, p.size.Min)
		}
		j, used := i, 0
		for j < len(units) && (j == i || used+units[j].tokens <= room) {
			used += units[j].tokens
			j++
		}
		s, e := units[i].start, units[j-1].end
		if !first {
			p.flush()
		}
		p.take(s, e, used, false)
		if !first && lead != "" && s >= b.headEnd {
			p.lead = lead
			p.tokens += leadTok
		}
		i = j
	}
}

type textUnit struct{ start, end, tokens int }

// units cuts text[from:to] into lines, and a line over the budget into
// sentences, words, and as a last resort byte runs.
func (p *packer) units(from, to int) []textUnit {
	var out []textUnit
	for _, ln := range splitLines(p.text[from:to]) {
		s, e := from+ln.start, from+ln.end
		if strings.TrimSpace(p.text[s:e]) == "" {
			continue
		}
		t := p.size.count(p.text[s:e])
		if t <= p.size.Target {
			out = append(out, textUnit{s, e, t})
			continue
		}
		out = append(out, p.splitLong(s, e)...)
	}
	return out
}

func (p *packer) splitLong(s, e int) []textUnit {
	var out []textUnit
	line := p.text[s:e]
	cuts := []int{0}
	for _, m := range sentEndRe.FindAllStringIndex(line, -1) {
		cuts = append(cuts, m[1])
	}
	cuts = append(cuts, len(line))
	for i := 0; i+1 < len(cuts); i++ {
		a, b := s+cuts[i], s+cuts[i+1]
		seg := strings.TrimRight(p.text[a:b], " \t")
		if seg == "" {
			continue
		}
		b = a + len(seg)
		t := p.size.count(seg)
		if t <= p.size.Target {
			out = append(out, textUnit{a, b, t})
			continue
		}
		out = append(out, p.splitWords(a, b)...)
	}
	return out
}

func (p *packer) splitWords(s, e int) []textUnit {
	var out []textUnit
	i := s
	for i < e {
		for i < e && (p.text[i] == ' ' || p.text[i] == '\t') {
			i++
		}
		if i >= e {
			break
		}
		j := i
		for j < e && p.text[j] != ' ' && p.text[j] != '\t' {
			j++
		}
		t := p.size.count(p.text[i:j])
		if t <= p.size.Target {
			out = append(out, textUnit{i, j, t})
			i = j
			continue
		}
		// One "word" over the budget (a blob): cut it in byte runs.
		step := max(p.size.Target, 16)
		for k := i; k < j; {
			end := min(k+step, j)
			for end < j && !utf8.RuneStart(p.text[end]) {
				end++
			}
			out = append(out, textUnit{k, end, p.size.count(p.text[k:end])})
			k = end
		}
		i = j
	}
	return out
}

// mergeLast joins a small last chunk to the one before when both fit in the
// budget with a little slack.
func (p *packer) mergeLast() {
	n := len(p.out)
	if n < 2 {
		return
	}
	last, prev := p.out[n-1], p.out[n-2]
	if last.Tokens >= p.size.Min || prev.Tokens+last.Tokens > p.size.Target+p.size.Min || last.Lead != "" {
		return
	}
	prev.End, prev.PageTo = last.End, last.PageTo
	prev.Text = p.text[prev.Start:prev.End]
	prev.Tokens = p.size.count(prev.Text)
	if prev.Lead != "" {
		prev.Tokens += p.size.count(prev.Lead)
	}
	p.out[n-2] = prev
	p.out = p.out[:n-1]
}
