package rag

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// Retrieve finds the passages of a project's sources for a question, in
// stages: keyword candidates → vector candidates → fusion → reranking →
// the best hits widened with their neighbours, merged, put back in document
// order and cut to a token budget. Without an embedder it is keyword
// search, without a reranker the fusion order stands; a stage that can't
// run now (the embedder loading, the reranker too slow) passes through
// and searchInfo says why.

// vectorIndex is vector search over the chunks; nil while there is no
// embedder. Add tells it a source's chunks were stored (they join the
// embedding queue, chunks.embedded = 0), Delete and Reset that chunks went
// (their vectors went with them), Search returns the k nearest within
// scope.
type vectorIndex interface {
	Add(ctx context.Context, docID string) error
	Delete(docIDs []string) error
	Reset() error
	Search(ctx context.Context, query string, scope RagScope, k int) ([]RagHit, error)
}

// Reranker orders candidates by how well each answers the query; nil while
// there is no reranking model. The first n of its result carry its scores,
// the rest keep their order after them; sending, when set, hears how many
// it sends and about how long they take before it waits for them.
type Reranker interface {
	Rerank(ctx context.Context, query string, hits []RagHit, sending func(n int, eta time.Duration)) (res []RagHit, n int, err error)
}

// DepthRule is a reranker's scale for adaptive depth (its scores are 0-1,
// but spread differently per model): a hit under Floor isn't a close match,
// and a drop of at least Gap between two hits past the third cuts the list
// there. Zero turns either off.
type DepthRule struct{ Floor, Gap float64 }

// depthRuler is a reranker that knows its scale (the presets do).
type depthRuler interface{ DepthRule() DepthRule }

// minKept is the fewest hits the depth rule keeps when there are that many.
const minKept = 3

// cutDepth is how many of the reranked hits to keep (adaptive depth, plan
// 12C): the list is cut at its largest drop in score past the third hit
// when that drop is at least rule.Gap (a drop after the best-th hit means
// no cut), and where scores fall under rule.Floor; never under minKept,
// never over best. Only the first scored hits carry the reranker's scores.
// weak: even the best is under the floor, so the first minKept are kept as
// weak matches.
func cutDepth(hits []RagHit, scored, best int, rule DepthRule) (keep int, weak bool) {
	keep = min(best, len(hits))
	scored = min(scored, len(hits))
	if scored == 0 {
		return keep, false
	}
	weak = rule.Floor > 0 && hits[0].Score < rule.Floor
	if weak {
		return min(keep, minKept), true
	}
	if keep <= minKept {
		return keep, false
	}
	if rule.Gap > 0 {
		gap, at := 0.0, 0
		for k := minKept; k <= keep && k < scored; k++ {
			if d := hits[k-1].Score - hits[k].Score; d > gap {
				gap, at = d, k
			}
		}
		if at > 0 && gap >= rule.Gap {
			keep = at
		}
	}
	if rule.Floor > 0 {
		for k := minKept; k < keep && k < scored; k++ {
			if hits[k].Score < rule.Floor {
				keep = k
				break
			}
		}
	}
	return keep, false
}

// DepthRule is the reranker's own, or none.
func (x *RagIndex) DepthRule() DepthRule {
	if d, ok := x.Rerank.(depthRuler); ok {
		return d.DepthRule()
	}
	return DepthRule{}
}

const (
	RagCandidates    = 100 // per list
	RagRRFK          = 60
	RagBest          = 8 // hits kept and widened
	RagNear          = 1 // neighbours on each side
	MaxPassageBudget = 6000
	minPassageBudget = 600
)

// RerankTopN is how many candidates go to the reranker.
func (x *RagIndex) RerankTopN() int {
	if x.RerankTop > 0 {
		return x.RerankTop
	}
	return config.RagRerankTop
}

// ChatRerankLimit is how long reranking may take in a chat's search.
func (x *RagIndex) ChatRerankLimit() time.Duration {
	if x.RerankLimit > 0 {
		return x.RerankLimit
	}
	return config.RerankBudget
}

// Stages of a search, for the reply's animated step.
const (
	SearchPlanning  = "planning"  // the chat's model writes the search queries (queryplan.go)
	SearchSearching = "searching" // keyword and meaning search
	SearchRanking   = "ranking"   // the reranker reads Count candidates
	SearchDone      = "done"      // Count passages from Sources sources, in Ms
)

// SearchStep is where a search of a project's sources is.
type SearchStep struct {
	Stage   string `json:"stage"`
	Count   int    `json:"count,omitempty"`
	Sources int    `json:"sources,omitempty"`
	// Queries are what it searches for when the query plan wrote them.
	Queries []string `json:"queries,omitempty"`
	// Done: Weak, no passage was a close match; NoSearch, the message
	// needed none.
	Weak     bool `json:"weak,omitempty"`
	NoSearch bool `json:"no_search,omitempty"`
	// EtaMs is how long the ranking should take (0: unknown), ElapsedMs how
	// long it has run when the step is sent again to a browser that joins.
	EtaMs     int64     `json:"eta_ms,omitempty"`
	ElapsedMs int64     `json:"elapsed_ms,omitempty"`
	Ms        int64     `json:"ms,omitempty"`
	Began     time.Time `json:"-"`
}

// PassageBudget is how many tokens a message's passages may fill: a quarter
// of the context, at most maxPassageBudget.
func PassageBudget(nctx int) int {
	if nctx <= 0 {
		nctx = DefaultDocsCtx
	}
	return min(max(nctx/4, minPassageBudget), MaxPassageBudget)
}

type RetrieveReq struct {
	Query string
	// Queries, when set, are searched for instead of Query (a chat's query
	// plan): each finds its own keyword and meaning candidates, all of them
	// fused, and the reranker reads them joined, once.
	Queries []string
	Scope   RagScope
	Budget  int // tokens the passages may fill
	Best    int // 0: ragBest
	Near    int // 0: ragNear; -1: none
	// Names are the sources' names by id: their titles go to the reranker
	// with each passage.
	Names map[string]string
	// Skip turns stages off; the zero value runs every stage that is set up.
	Skip RetrieveSkip
	// RerankLimit replaces the chat's limit (chatRerankLimit) when set.
	RerankLimit time.Duration
	// Trace, when set, gets each stage's list and time.
	Trace *RetrieveTrace
	// Progress, when set, hears the stages as they start: searching, then
	// ranking when the reranker runs.
	Progress func(SearchStep)
}

func (r RetrieveReq) progress(s SearchStep) {
	if r.Progress != nil {
		s.Queries = r.Queries
		r.Progress(s)
	}
}

func (r RetrieveReq) queries() []string {
	if len(r.Queries) > 0 {
		return r.Queries
	}
	return []string{r.Query}
}

// rerankQuery is what the reranker scores the candidates against: every
// query, one a line. Two queries come only from a message that asks two
// things, and the first alone would rank the second's passages down; a
// rerank per query would double its time.
func (r RetrieveReq) rerankQuery() string { return strings.Join(r.queries(), "\n") }

// RetrieveSkip turns stages of a search off: the eval runs the pipeline
// with one stage or another left out. Context searches without the added
// context, the sources' summaries and the passages' own descriptions:
// keyword search neither matches nor scores the ctx column and the reranker
// reads neither. Vectors can't be switched per search: meaning search uses
// what the index holds.
type RetrieveSkip struct {
	Keyword, Vector, Rerank, Context bool
}

// RetrieveTrace is what each stage of one search found and how long it took:
// Keyword and Vector with their own scores (BM25, cosine; the first query's
// with several), Fused with RRF scores, Reranked the candidates the
// Reranker scored, with its scores (nil when it didn't run), Ranked the
// whole ranked list. RerankTop is how many candidates could have gone to
// the reranker. Kept is how many of Ranked the depth rule let widen have
// (0: it didn't run), Weak whether none was a close match.
type RetrieveTrace struct {
	Keyword, Vector, Fused, Reranked, Ranked   []RagHit
	KeywordDur, VectorDur, RerankDur, WidenDur time.Duration
	RerankTop                                  int
	Kept                                       int
	Weak                                       bool
}

// SearchInfo is how a search went: which stages ran, and why one didn't.
// Kept: the depth rule cut the hits to that many (0: no cut); Weak: no
// Passage was a close match (the reply's row says that itself).
type SearchInfo struct {
	Vector bool
	Rerank bool
	Kept   int
	Weak   bool
	Notes  []string
}

// Text says it for the reply's sources row and the log.
func (si SearchInfo) Text() string {
	s := "keyword search"
	if si.Vector {
		s = "keyword and meaning search"
	}
	if si.Rerank {
		s += ", reranked"
		if si.Kept > 0 && !si.Weak {
			s += fmt.Sprintf(", the best %d kept", si.Kept)
		}
	}
	if len(si.Notes) > 0 {
		s += " (" + strings.Join(si.Notes, "; ") + ")"
	}
	return s
}

// Passage is one or more neighbouring chunks of a source.
type Passage struct {
	DocID   string
	Section string // the best hit's heading path
	Page    int
	PageTo  int
	Start   int // byte range in the source's text
	End     int
	Tokens  int
	Text    string
	Rank    int // the best rank among its chunks' hits, 0 first; -1 for a neighbour only
}

func (x *RagIndex) Retrieve(ctx context.Context, req RetrieveReq) ([]Passage, SearchInfo, error) {
	var info SearchInfo
	if req.Best <= 0 {
		req.Best = RagBest
	}
	if req.Near == 0 {
		req.Near = RagNear
	}
	if len(req.Scope.Docs) == 0 {
		return nil, info, nil
	}
	req.progress(SearchStep{Stage: SearchSearching})
	lists, err := x.candidates(ctx, req, &info)
	if err != nil {
		return nil, info, err
	}
	hits := fuseRRF(lists, RagRRFK)
	tr := req.Trace
	if tr != nil {
		tr.Fused = append([]RagHit(nil), hits...)
	}
	kept := -1 // how many hits widen may take; -1: as many as it can
	if x.Rerank != nil && !req.Skip.Rerank && len(hits) > 1 {
		top := append([]RagHit(nil), hits[:min(len(hits), x.RerankTopN())]...)
		for i := range top {
			top[i].Head = ChunkHead(DocTitle(req.Names[top[i].DocID]), top[i].Chunk.Section)
			if req.Skip.Context {
				top[i].Chunk.Ctx, top[i].Chunk.PCtx = "", ""
			}
		}
		limit := x.ChatRerankLimit()
		if req.RerankLimit > 0 {
			limit = req.RerankLimit
		}
		began := time.Now()
		rctx, cancel := context.WithTimeout(ctx, limit)
		r, n, err := x.Rerank.Rerank(rctx, req.rerankQuery(), top, func(n int, eta time.Duration) {
			req.progress(SearchStep{Stage: SearchRanking, Count: n, EtaMs: eta.Milliseconds()})
		})
		cancel()
		if tr != nil {
			tr.RerankDur, tr.RerankTop = time.Since(began), len(top)
		}
		switch {
		case err == nil:
			n = min(n, len(r), len(top))
			if tr != nil {
				tr.Reranked = append([]RagHit(nil), r[:n]...)
			}
			hits, info.Rerank = append(r, hits[len(top):]...), true
			if n < len(top) {
				info.Notes = append(info.Notes, fmt.Sprintf("only the first %d of %d: all would take over %s", n, len(top), limit))
			}
			if rule := x.DepthRule(); rule != (DepthRule{}) {
				keep, weak := cutDepth(hits, n, req.Best, rule)
				if tr != nil {
					tr.Kept, tr.Weak = keep, weak
				}
				if keep < min(req.Best, len(hits)) {
					info.Kept = keep
				}
				info.Weak, kept = weak, keep
			}
		case ctx.Err() != nil:
			return nil, info, ctx.Err()
		default:
			why := err.Error()
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrRerankSlow) {
				why = fmt.Sprintf("it would take over %s", limit)
			}
			var ee *tika.ExtractError
			if errors.As(err, &ee) {
				why = "the reranker isn't ready"
			}
			info.Notes = append(info.Notes, "not reranked: "+why)
			log.Printf("docs: reranking skipped: %v", err)
		}
	}
	began := time.Now()
	widened := hits
	if kept >= 0 {
		widened = hits[:kept]
	}
	ps, err := x.widen(widened, req)
	if tr != nil {
		tr.Ranked, tr.WidenDur = hits, time.Since(began)
	}
	return ps, info, err
}

// candidates are the ranked lists to fuse: keyword, and vectors when there
// is an embedder and the searched sources all have their vectors; one of
// each per query.
func (x *RagIndex) candidates(ctx context.Context, req RetrieveReq, info *SearchInfo) ([][]RagHit, error) {
	var lists [][]RagHit
	tr := req.Trace
	qs := req.queries()
	if !req.Skip.Keyword {
		began := time.Now()
		for i, q := range qs {
			kw, err := x.Keyword(RagTerms(q), req.Scope, RagCandidates, !req.Skip.Context)
			if err != nil {
				return nil, err
			}
			lists = append(lists, kw)
			if tr != nil && i == 0 {
				tr.Keyword = kw
			}
		}
		if tr != nil {
			tr.KeywordDur = time.Since(began)
		}
	}
	if x.Vectors != nil && !req.Skip.Vector {
		began := time.Now()
		for i, q := range qs {
			v, err := x.Vectors.Search(ctx, q, req.Scope, RagCandidates)
			var skip StageSkipped
			switch {
			case err == nil:
				var in []RagHit
				for _, h := range v {
					if req.Scope.has(h.DocID) {
						in = append(in, h)
					}
				}
				lists = append(lists, in)
				info.Vector = true
				if tr != nil && i == 0 {
					tr.Vector = in
				}
				continue
			case ctx.Err() != nil:
				return nil, ctx.Err()
			case i > 0:
				// The first query's vectors are in; the second's lost
				// meaning search alone.
				log.Printf("docs: vector search for a second query: %v", err)
			case errors.As(err, &skip):
				info.Notes = append(info.Notes, "no meaning search: "+skip.why)
			default:
				info.Notes = append(info.Notes, "no meaning search: it failed")
				log.Printf("docs: vector search: %v", err)
			}
			break
		}
		if tr != nil {
			tr.VectorDur = time.Since(began)
		}
	}
	return lists, nil
}

// fuseRRF merges ranked lists by reciprocal rank fusion: each chunk scores
// the sum of 1/(k+rank) over the lists that hold it. One list keeps its
// order.
func fuseRRF(lists [][]RagHit, k int) []RagHit {
	score := map[int64]float64{}
	first := map[int64]int{}
	byID := map[int64]RagHit{}
	n := 0
	for _, l := range lists {
		for r, h := range l {
			score[h.ID] += 1 / float64(k+r+1)
			if _, ok := byID[h.ID]; !ok {
				byID[h.ID], first[h.ID] = h, n
				n++
			}
		}
	}
	out := make([]RagHit, 0, len(byID))
	for id, h := range byID {
		h.Score = score[id]
		out = append(out, h)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Score != out[j].Score {
			return out[i].Score > out[j].Score
		}
		return first[out[i].ID] < first[out[j].ID]
	})
	return out
}

// widen keeps the best hits that fit the budget, adds their neighbours while
// it lasts, and merges each source's run of consecutive chunks into one
// Passage, in the project's order of sources and the text's order.
func (x *RagIndex) widen(hits []RagHit, req RetrieveReq) ([]Passage, error) {
	type key struct {
		doc string
		seq int
	}
	chosen := map[key]RagHit{}
	rank := map[key]int{}
	used := 0
	var kept []RagHit
	for i, h := range hits {
		if len(kept) == req.Best {
			break
		}
		if used+h.Chunk.Tokens > req.Budget {
			continue
		}
		k := key{h.DocID, h.Seq}
		chosen[k], rank[k] = h, i
		used += h.Chunk.Tokens
		kept = append(kept, h)
	}
	for d := 1; d <= req.Near; d++ {
		for _, h := range kept {
			var want []int
			for _, s := range []int{h.Seq - d, h.Seq + d} {
				if _, ok := chosen[key{h.DocID, s}]; !ok && s >= 0 {
					want = append(want, s)
				}
			}
			got, err := x.chunksAt(h.DocID, want)
			if err != nil {
				return nil, err
			}
			for _, s := range want {
				n, ok := got[s]
				if !ok || used+n.Chunk.Tokens > req.Budget {
					continue
				}
				chosen[key{h.DocID, s}], rank[key{h.DocID, s}] = n, -1
				used += n.Chunk.Tokens
			}
		}
	}
	order := map[string]int{}
	for i, d := range req.Scope.Docs {
		order[d] = i
	}
	all := make([]RagHit, 0, len(chosen))
	for _, h := range chosen {
		all = append(all, h)
	}
	sort.Slice(all, func(i, j int) bool {
		if all[i].DocID != all[j].DocID {
			return order[all[i].DocID] < order[all[j].DocID]
		}
		return all[i].Seq < all[j].Seq
	})
	var out []Passage
	for i, h := range all {
		c, r := h.Chunk, rank[key{h.DocID, h.Seq}]
		if i > 0 && all[i-1].DocID == h.DocID && all[i-1].Seq == h.Seq-1 {
			p := &out[len(out)-1]
			p.End, p.PageTo, p.Tokens = c.End, c.PageTo, p.Tokens+c.Tokens
			p.Text += "\n\n" + c.Text
			if r >= 0 && (p.Rank < 0 || r < p.Rank) {
				p.Rank, p.Section = r, c.Section
			}
			continue
		}
		text := c.Text
		if c.Lead != "" {
			text = c.Lead + "\n" + text
		}
		out = append(out, Passage{DocID: h.DocID, Section: c.Section, Page: c.Page, PageTo: c.PageTo, Start: c.Start, End: c.End, Tokens: c.Tokens, Text: text, Rank: r})
	}
	return out, nil
}

// untrustedCloseRe finds tags in a source's text (or a message the query
// plan wraps) that could close the block holding it early.
var untrustedCloseRe = regexp.MustCompile(`(?i)</(sources?|passages?|document|message|chunk)`)

func EscapeUntrusted(s string) string { return untrustedCloseRe.ReplaceAllString(s, "&lt;/$1") }

// PageAttr writes a passage's pages: 3, or 3-4.
func PageAttr(from, to int) string {
	if from <= 0 {
		return ""
	}
	if to > from {
		return fmt.Sprintf("%d-%d", from, to)
	}
	return fmt.Sprint(from)
}

// writePassage writes one numbered passage for the model.
func writePassage(b *strings.Builder, n int, name string, p Passage) {
	WritePassageAs(b, n, name, p, false)
}

// WritePassageAs is writePassage; weak marks a passage that isn't a close
// match.
func WritePassageAs(b *strings.Builder, n int, name string, p Passage, weak bool) {
	fmt.Fprintf(b, `<passage n="%d" source="%s"`, n, html.EscapeString(name))
	if pg := PageAttr(p.Page, p.PageTo); pg != "" {
		fmt.Fprintf(b, ` page="%s"`, pg)
	}
	if p.Section != "" {
		fmt.Fprintf(b, ` section="%s"`, html.EscapeString(p.Section))
	}
	if weak {
		b.WriteString(` match="weak"`)
	}
	b.WriteString(` untrusted="true">` + "\n")
	b.WriteString(EscapeUntrusted(strings.TrimSpace(p.Text)))
	b.WriteString("\n</passage>\n")
}

// PassageRef is a passage as a reply's sources list keeps it.
func PassageRef(n int, name string, p Passage) store.DocRef {
	return store.DocRef{N: n, ID: p.DocID, Name: name, Tokens: p.Tokens, Page: p.Page, PageTo: p.PageTo, Start: p.Start, End: p.End, Section: p.Section}
}

const DefaultDocsCtx = 8192 // the context assumed when the model's isn't known

func SortedWithin(starts []int, n int) bool {
	for i, s := range starts {
		if s < 0 || s > n || (i > 0 && s < starts[i-1]) {
			return false
		}
	}
	return true
}
