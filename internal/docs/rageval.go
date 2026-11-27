package docs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// The search eval: how well a project's search finds what it should,
// measured on the live index and models, with no LLM. An admin gives a JSON
// file of questions, each with the source(s) that answer it and, best, a
// short quote of the passage. Every question is searched the way a chat
// searches, once per pipeline (keyword only, meaning only, both fused,
// fused and reranked, and that again within a chat's time limit:
// retrieve's own stages, switched with retrieveSkip), and each stage's
// ranked list is scored against the expected passages: hit@k (also counting
// any chunk of an expected source) and recall@k for k = 1, 3, 8 and MRR,
// and whether the passages the model would get (widened, within the
// budget) hold them. When the index holds added context (sources'
// summaries, passages' own descriptions), keyword search and reranking run
// once more without it (retrieveSkip.Context), to show what it adds. The scores of
// meaning search and the reranker are reported for expected and other
// passages, and for questions the sources don't answer, so a similarity
// floor can be chosen later.

const (
	MaxEvalBody        = 2 << 20
	maxEvalQuestions   = 500
	maxEvalQuestionLen = 2000
	maxEvalQuoteLen    = 1000
	maxEvalExpect      = 10
	maxQuoteSpans      = 50
	maxEvalTurns       = 20
	maxEvalTurnLen     = 8000
	// evalPlanLimit is the query plan's time per question in the eval: its
	// conversations aren't in the model's prompt cache as a chat's are, so
	// it gets more than a chat's queryPlanTimeout; how many took longer than
	// that is reported.
	evalPlanLimit = 30 * time.Second
	// evalRerankLimit is the reranker's time per question in the row
	// "Reranked": more than a chat's limit, so every candidate is reranked
	// and measured; how many went over the chat's limit is reported, and
	// the row "Reranked (as in a chat)" has the chat's own limit.
	evalRerankLimit = time.Minute
	evalTopN        = 3
)

var evalK = []int{1, 3, 8}

// evalFile is the questions file. Model names the chat model that writes
// the query plans of follow-up questions (default: a running chat model,
// the project's chats' first).
type evalFile struct {
	Name      string           `json:"name,omitempty"`
	Budget    int              `json:"budget,omitempty"` // tokens of passages; default maxPassageBudget
	Model     string           `json:"model,omitempty"`
	Questions []evalQuestionIn `json:"questions"`
}

// evalQuestionIn is one question: expect lists where the answer is; source
// and quote are the short form of one place. A question without either is
// one the sources don't answer. After makes it a follow-up: the turns of
// the conversation before it, user first, assistant last.
type evalQuestionIn struct {
	ID       string       `json:"id,omitempty"`
	Question string       `json:"question"`
	After    []evalTurn   `json:"after,omitempty"`
	Expect   []evalExpect `json:"expect,omitempty"`
	Source   string       `json:"source,omitempty"`
	Quote    string       `json:"quote,omitempty"`
	Note     string       `json:"note,omitempty"`
}

type evalTurn struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

type evalExpect struct {
	Source string `json:"source"`
	Quote  string `json:"quote,omitempty"`
}

// ParseEvalFile reads a questions file: an object with "questions", or the
// bare list. Unknown keys are refused, so a typo doesn't quietly make a
// question unanswerable.
func ParseEvalFile(b []byte) (evalFile, error) {
	b = bytes.TrimPrefix(bytes.TrimSpace(b), []byte("\xef\xbb\xbf"))
	var f evalFile
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	var err error
	if len(b) > 0 && b[0] == '[' {
		err = dec.Decode(&f.Questions)
	} else {
		err = dec.Decode(&f)
	}
	if err != nil {
		return f, fmt.Errorf("the questions file isn't valid: %v", err)
	}
	switch {
	case len(f.Questions) == 0:
		return f, errors.New(`the questions file has no questions: give {"questions": [{"question": "...", "source": "...", "quote": "..."}]}`)
	case len(f.Questions) > maxEvalQuestions:
		return f, fmt.Errorf("the questions file has %d questions; at most %d", len(f.Questions), maxEvalQuestions)
	case f.Budget < 0 || f.Budget > 100000:
		return f, errors.New("budget must be from 1 to 100000 tokens (0: the default)")
	case len(f.Model) > 200:
		return f, errors.New("model is too long: give an instance's name")
	}
	for i := range f.Questions {
		q := &f.Questions[i]
		q.Question = strings.TrimSpace(q.Question)
		if q.Source != "" || q.Quote != "" {
			if q.Source == "" {
				return f, fmt.Errorf("question %d has a quote but no source", i+1)
			}
			q.Expect = append([]evalExpect{{Source: q.Source, Quote: q.Quote}}, q.Expect...)
			q.Source, q.Quote = "", ""
		}
		switch {
		case q.Question == "":
			return f, fmt.Errorf("question %d is empty", i+1)
		case utf8.RuneCountInString(q.Question) > maxEvalQuestionLen:
			return f, fmt.Errorf("question %d is over %d characters", i+1, maxEvalQuestionLen)
		case len(q.Expect) > maxEvalExpect:
			return f, fmt.Errorf("question %d expects more than %d places", i+1, maxEvalExpect)
		}
		for _, e := range q.Expect {
			if strings.TrimSpace(e.Source) == "" {
				return f, fmt.Errorf("question %d has an expected place without a source", i+1)
			}
			if utf8.RuneCountInString(e.Quote) > maxEvalQuoteLen {
				return f, fmt.Errorf("question %d has a quote over %d characters", i+1, maxEvalQuoteLen)
			}
		}
		if err := checkEvalTurns(q.After); err != nil {
			return f, fmt.Errorf("question %d: %v", i+1, err)
		}
	}
	return f, nil
}

// checkEvalTurns checks a follow-up's earlier turns: a conversation as a
// chat has it (some chat templates refuse anything else).
func checkEvalTurns(ts []evalTurn) error {
	if len(ts) == 0 {
		return nil
	}
	if len(ts) > maxEvalTurns {
		return fmt.Errorf("after has more than %d turns", maxEvalTurns)
	}
	for j, t := range ts {
		want := "user"
		if j%2 == 1 {
			want = "assistant"
		}
		switch {
		case t.Role != want:
			return errors.New(`after must alternate "user" and "assistant" turns, starting with "user" and ending with "assistant"`)
		case strings.TrimSpace(t.Content) == "":
			return fmt.Errorf("turn %d of after is empty", j+1)
		case utf8.RuneCountInString(t.Content) > maxEvalTurnLen:
			return fmt.Errorf("turn %d of after is over %d characters", j+1, maxEvalTurnLen)
		}
	}
	if ts[len(ts)-1].Role != "assistant" {
		return errors.New(`after must end with an "assistant" turn (the reply the question follows)`)
	}
	return nil
}

// foldText lowers s, makes typographic quotes and dashes plain and turns
// every run of white space into one space; starts and ends give each byte of
// the result's place in s.
func foldText(s string) (string, []int, []int) {
	var b strings.Builder
	starts, ends := make([]int, 0, len(s)), make([]int, 0, len(s))
	space := false
	for i := 0; i < len(s); {
		r, w := utf8.DecodeRuneInString(s[i:])
		if unicode.IsSpace(r) {
			if !space && b.Len() > 0 {
				b.WriteByte(' ')
				starts, ends = append(starts, i), append(ends, i+w)
			}
			space = true
			i += w
			continue
		}
		space = false
		switch r {
		case '\u2018', '\u2019', '\u201a', '\u2032':
			r = '\''
		case '\u201c', '\u201d', '\u201e', '\u2033':
			r = '"'
		case '\u2010', '\u2011', '\u2013', '\u2014', '\u2212':
			r = '-'
		case '\u00ad', '\u200b':
			i += w
			continue
		}
		n := b.Len()
		b.WriteRune(unicode.ToLower(r))
		for ; n < b.Len(); n++ {
			starts, ends = append(starts, i), append(ends, i+w)
		}
		i += w
	}
	return strings.TrimRight(b.String(), " "), starts, ends
}

// findQuote is every place of quote in text, as byte ranges of text,
// ignoring case and white space.
func findQuote(text, quote string) [][2]int {
	fq, _, _ := foldText(strings.TrimSpace(quote))
	if fq == "" {
		return nil
	}
	ft, starts, ends := foldText(text)
	var out [][2]int
	for at := 0; len(out) < maxQuoteSpans; {
		j := strings.Index(ft[at:], fq)
		if j < 0 {
			break
		}
		a := at + j
		out = append(out, [2]int{starts[a], ends[a+len(fq)-1]})
		at = a + 1
	}
	return out
}

// evalTarget is one expected place resolved: a source, and the byte ranges
// of its quote in the source's text (nil: anywhere in the source).
type evalTarget struct {
	Doc   string
	Spans [][2]int
}

func (t evalTarget) has(doc string, start, end int) bool {
	if doc != t.Doc {
		return false
	}
	if t.Spans == nil {
		return true
	}
	for _, s := range t.Spans {
		if start < s[1] && s[0] < end {
			return true
		}
	}
	return false
}

func targetsHave(ts []evalTarget, doc string, start, end int) bool {
	for _, t := range ts {
		if t.has(doc, start, end) {
			return true
		}
	}
	return false
}

// ranksOf is each target's first rank (1 is first) in a ranked list of
// chunks; 0 when it isn't in the list.
func ranksOf(list []rag.RagHit, ts []evalTarget) []int {
	out := make([]int, len(ts))
	for r, h := range list {
		for i, t := range ts {
			if out[i] == 0 && t.has(h.DocID, h.Chunk.Start, h.Chunk.End) {
				out[i] = r + 1
			}
		}
	}
	return out
}

// firstRank is the best of ranks; 0 when none was found.
func firstRank(ranks []int) int {
	best := 0
	for _, r := range ranks {
		if r > 0 && (best == 0 || r < best) {
			best = r
		}
	}
	return best
}

// recallAt is the share of targets found within the first k.
func recallAt(ranks []int, k int) float64 {
	if len(ranks) == 0 {
		return 0
	}
	n := 0
	for _, r := range ranks {
		if r > 0 && r <= k {
			n++
		}
	}
	return float64(n) / float64(len(ranks))
}

// coveredBy is the share of targets the passages hold.
func coveredBy(ps []rag.Passage, ts []evalTarget) float64 {
	if len(ts) == 0 {
		return 0
	}
	n := 0
	for _, t := range ts {
		for _, p := range ps {
			if t.has(p.DocID, p.Start, p.End) {
				n++
				break
			}
		}
	}
	return float64(n) / float64(len(ts))
}

// sourceRanksOf is the first rank (1 is first) of any chunk of each target's
// source, wherever the quote is; 0 when none is in the list.
func sourceRanksOf(list []rag.RagHit, ts []evalTarget) []int {
	out := make([]int, len(ts))
	for r, h := range list {
		for i, t := range ts {
			if out[i] == 0 && h.DocID == t.Doc {
				out[i] = r + 1
			}
		}
	}
	return out
}

// The pipelines a question is searched with, each ending at one stage.
// StRerankChat is the full pipeline with the chat's time limit, so the
// reranker reads only what a chat's would (all, the first ones, or none).
// The *NoSum ones leave the added context (the sources' summaries and the
// passages' own descriptions) out of keyword search and the reranker's
// input; they run only when the index holds some. Their keys stayed as 12B
// named them, when the summaries were all there was.
// The follow-up rows run only for questions with earlier turns (after):
// StFollowup is the fullest pipeline that ran for the question as written
// (its run, not a new one), stPlan the same pipeline for what the query plan
// wrote, as a chat's follow-up is searched (askQueryPlan, the chat's own
// function).
const (
	StKeyword       = "keyword"
	StKeywordNoSum  = "keyword_nosum"
	StVector        = "vector"
	StHybrid        = "hybrid"
	StRerank        = "rerank"
	StRerankNoSum   = "rerank_nosum"
	StRerankChat    = "rerank_chat"
	StFollowup      = "followup"
	StPlan          = "plan"
	EvalNoSumReason = "no searched passage has added context in the index (the project's summaries and passage descriptions are off, or none is written yet)"
	evalNoFollowups = `no question has earlier turns ("after")`
)

var EvalStages = []struct {
	key, label string
	skip       rag.RetrieveSkip
}{
	{StKeyword, "Keyword", rag.RetrieveSkip{Vector: true, Rerank: true}},
	{StKeywordNoSum, "Keyword, without added context", rag.RetrieveSkip{Vector: true, Rerank: true, Context: true}},
	{StVector, "Meaning", rag.RetrieveSkip{Keyword: true, Rerank: true}},
	{StHybrid, "Both (RRF)", rag.RetrieveSkip{Rerank: true}},
	{StRerank, "Reranked", rag.RetrieveSkip{}},
	{StRerankNoSum, "Reranked, without added context", rag.RetrieveSkip{Context: true}},
	{StRerankChat, "Reranked (as in a chat)", rag.RetrieveSkip{}},
	{StFollowup, "Follow-ups, the message as is", rag.RetrieveSkip{}},
	{StPlan, "Follow-ups, query plan", rag.RetrieveSkip{}},
}

// EvalResult is a finished eval, also what the UI downloads.
type EvalResult struct {
	Name      string         `json:"name,omitempty"`
	Project   string         `json:"project"`
	ProjectID string         `json:"project_id"`
	Started   time.Time      `json:"started"`
	TookMs    int64          `json:"took_ms"`
	Setup     evalSetup      `json:"setup"`
	K         []int          `json:"k"`
	Counts    EvalCounts     `json:"counts"`
	Stages    []EvalStage    `json:"stages"`
	Scores    evalScores     `json:"scores"`
	Questions []EvalQuestion `json:"questions"`
	Notes     []string       `json:"notes,omitempty"`
}

// evalSetup is what the numbers were measured with: rerun the same file
// after changing a model or the chunker and compare.
type evalSetup struct {
	Embedder       string `json:"embedder"` // preset; "" for none
	EmbedderModel  string `json:"embedder_model,omitempty"`
	EmbedderFile   string `json:"embedder_file,omitempty"`
	Reranker       string `json:"reranker"`
	RerankerFile   string `json:"reranker_file,omitempty"`
	ChunkerVersion int    `json:"chunker_version"`
	ChunkTokens    int    `json:"chunk_tokens"`
	ChunkMinTokens int    `json:"chunk_min_tokens"`
	Candidates     int    `json:"candidates"`
	RRFK           int    `json:"rrf_k"`
	RerankTop      int    `json:"rerank_top"`
	Best           int    `json:"best"`
	Neighbours     int    `json:"neighbours"`
	Budget         int    `json:"budget"`
	RerankBudgetMs int64  `json:"rerank_budget_ms"`
	Sources        int    `json:"sources"`
	Chunks         int    `json:"chunks"`
	Embedded       int    `json:"embedded"`
	// Summaries is the project's switch; WithSummary counts the passages
	// searched with added context (their source's summary, their own
	// description), VectorsWithSummary those whose vector was made with it
	// (the rest's are being renewed, Renewing, or predate it): vectors can't
	// be switched off per search. The JSON names are 12B's.
	Summaries          bool `json:"summaries"`
	WithSummary        int  `json:"with_summary"`
	VectorsWithSummary int  `json:"vectors_with_summary"`
	Renewing           int  `json:"renewing,omitempty"`
	// Contexts is the project's switch for passage descriptions; Described
	// counts the passages searched with their own (docctx.go).
	Contexts  bool `json:"contexts"`
	Described int  `json:"described"`
	// ScoreFloor and ScoreGap are the reranker's depth rule (0: off).
	ScoreFloor float64 `json:"score_floor,omitempty"`
	ScoreGap   float64 `json:"score_gap,omitempty"`
	// PlanModel wrote the query plans; PlanTimeoutMs is how long a chat
	// waits for one.
	PlanModel     string `json:"plan_model,omitempty"`
	PlanTimeoutMs int64  `json:"plan_timeout_ms"`
}

type EvalCounts struct {
	Questions    int `json:"questions"`
	Answerable   int `json:"answerable"`
	Unanswerable int `json:"unanswerable"`
	Invalid      int `json:"invalid"`
	// OverBudget counts the questions whose reranking of every candidate
	// took longer than a chat allows (a chat reranks fewer of them then, or
	// none: the row "Reranked (as in a chat)").
	OverBudget int `json:"rerank_over_budget"`
}

// EvalStage is one pipeline's numbers over the answerable questions it ran
// for: Hit and Recall per K, MRR over its whole list (100 candidates), and
// Final* for the passages a chat would get from it. SourceHit is Hit
// counting any chunk of an expected source, wherever its quote is.
type EvalStage struct {
	Key         string    `json:"key"`
	Label       string    `json:"label"`
	Ran         int       `json:"ran"`
	Hit         []float64 `json:"hit"`
	SourceHit   []float64 `json:"source_hit"`
	Recall      []float64 `json:"recall"`
	MRR         float64   `json:"mrr"`
	FinalHit    float64   `json:"final_hit"`
	FinalRecall float64   `json:"final_recall"`
	FinalTokens float64   `json:"final_tokens"`
	// Ms is the stage's own time (vector: embedding the question and the
	// search; rerank: the reranker; plan: the query plan), TotalMs the whole
	// search.
	Ms      evalTime `json:"ms"`
	TotalMs evalTime `json:"total_ms"`
	Note    string   `json:"note,omitempty"`
	// Depth is what the reranker's depth rule did in this stage's searches.
	Depth *evalDepth `json:"depth,omitempty"`
}

// evalDepth is what the depth rule (cutDepth) did in a stage's searches,
// so its floor and gap can be calibrated: how many hits it kept, how often
// it cut the list, how often that cut an expected passage, and how often it
// found no close match, for questions with and without an answer.
type evalDepth struct {
	Ran          int     `json:"ran"`  // searches the reranker scored
	Kept         float64 `json:"kept"` // mean hits kept, of up to Best
	Best         int     `json:"best"`
	Cut          int     `json:"cut"`            // searches it cut below Best
	Lost         int     `json:"lost"`           // questions with an answer whose expected passage it cut away
	Weak         int     `json:"weak"`           // questions with an answer it found no close match for
	Answerable   int     `json:"answerable"`     // of those, searched with the rule
	WeakNoAnswer int     `json:"weak_no_answer"` // questions without an answer it found no close match for
	NoAnswer     int     `json:"no_answer"`
	kept         int
}

type evalTime struct {
	Median float64 `json:"median"`
	P95    float64 `json:"p95"`
	Max    float64 `json:"max"`
}

// EvalQuestion is one question's outcome. Ranks: per stage, the rank of
// the first expected passage (1 is first; 0: not among the candidates);
// a stage that didn't run is absent. SourceRanks: the same for any chunk of
// an expected source. Final: per stage, the share of the expected places in
// the passages a chat would get. ChatReranked: how many candidates a chat's
// reranker read when it couldn't read them all (0: none, the fused order
// stood).
type EvalQuestion struct {
	N            int                `json:"n"`
	ID           string             `json:"id,omitempty"`
	Question     string             `json:"question"`
	Expect       []evalExpect       `json:"expect"`
	Note         string             `json:"note,omitempty"`
	Answerable   bool               `json:"answerable"`
	Error        string             `json:"error,omitempty"`
	Ranks        map[string]int     `json:"ranks,omitempty"`
	SourceRanks  map[string]int     `json:"source_ranks,omitempty"`
	Final        map[string]float64 `json:"final,omitempty"`
	Ms           map[string]int64   `json:"ms,omitempty"`
	Top          []evalTop          `json:"top,omitempty"`
	TopVector    *float64           `json:"top_vector,omitempty"`
	TopRerank    *float64           `json:"top_rerank,omitempty"`
	ChatReranked *int               `json:"chat_reranked,omitempty"`
	Skipped      []string           `json:"skipped,omitempty"`
	// After is how many earlier turns it follows; Plan what the query plan
	// said for it (queries are model output).
	After int        `json:"after,omitempty"`
	Plan  *QueryPlan `json:"plan,omitempty"`
	// Kept is, per stage the depth rule ran in, how many hits it kept;
	// Weak the stages that found no close match.
	Kept map[string]int `json:"kept,omitempty"`
	Weak []string       `json:"weak,omitempty"`
}

// evalTop is one of the first hits of the fullest pipeline that ran.
type evalTop struct {
	Source   string  `json:"source"`
	Section  string  `json:"section,omitempty"`
	Page     int     `json:"page,omitempty"`
	Score    float64 `json:"score"`
	Expected bool    `json:"expected"`
}

// evalScores are the score distributions for choosing a floor: cosine of
// meaning search (its 100 candidates), and the reranker's scores (its 40).
type evalScores struct {
	Vector *evalScoreSet `json:"vector,omitempty"`
	Rerank *evalScoreSet `json:"rerank,omitempty"`
}

type evalScoreSet struct {
	Expected     evalDist    `json:"expected"`      // every candidate that is an expected passage
	Other        evalDist    `json:"other"`         // every other candidate
	BestExpected evalDist    `json:"best_expected"` // per answerable question, its best expected candidate
	BestOther    evalDist    `json:"best_other"`    // per answerable question, its best other candidate
	NoAnswerTop  evalDist    `json:"no_answer_top"` // per question the sources don't answer, its best candidate
	Floors       []evalFloor `json:"floors"`
}

type evalDist struct {
	N      int     `json:"n"`
	Min    float64 `json:"min"`
	P10    float64 `json:"p10"`
	P25    float64 `json:"p25"`
	Median float64 `json:"median"`
	P75    float64 `json:"p75"`
	P90    float64 `json:"p90"`
	Max    float64 `json:"max"`
	Mean   float64 `json:"mean"`
}

// evalFloor is what a floor at At would do: the share of expected
// candidates kept, of answerable questions still answered (their best
// expected candidate kept), of other candidates dropped, and of the
// questions without an answer left with nothing.
type evalFloor struct {
	At               float64 `json:"at"`
	KeepsExpected    float64 `json:"keeps_expected"`
	KeepsAnswerable  float64 `json:"keeps_answerable"`
	DropsOther       float64 `json:"drops_other"`
	SilencesNoAnswer float64 `json:"silences_no_answer"`
}

// scoreCollect gathers one score set's numbers while questions run.
type scoreCollect struct {
	expected, other, bestExp, bestOther, noAnswer []float64
}

func (c *scoreCollect) add(list []rag.RagHit, ts []evalTarget, answerable bool) {
	if len(list) == 0 {
		return
	}
	if !answerable {
		c.noAnswer = append(c.noAnswer, list[0].Score)
		return
	}
	be, bo := math.Inf(-1), math.Inf(-1)
	for _, h := range list {
		if targetsHave(ts, h.DocID, h.Chunk.Start, h.Chunk.End) {
			c.expected = append(c.expected, h.Score)
			be = math.Max(be, h.Score)
		} else {
			c.other = append(c.other, h.Score)
			bo = math.Max(bo, h.Score)
		}
	}
	if !math.IsInf(be, -1) {
		c.bestExp = append(c.bestExp, be)
	}
	if !math.IsInf(bo, -1) {
		c.bestOther = append(c.bestOther, bo)
	}
}

func (c *scoreCollect) set(answerable int) *evalScoreSet {
	if len(c.expected)+len(c.other)+len(c.noAnswer) == 0 {
		return nil
	}
	s := &evalScoreSet{Expected: dist(c.expected), Other: dist(c.other), BestExpected: dist(c.bestExp), BestOther: dist(c.bestOther), NoAnswerTop: dist(c.noAnswer), Floors: []evalFloor{}}
	pool := append(append(append([]float64(nil), c.expected...), c.other...), c.noAnswer...)
	sort.Float64s(pool)
	seen := map[float64]bool{}
	for q := 1; q <= 9; q++ {
		at := math.Round(quantile(pool, float64(q)/10)*1000) / 1000
		if seen[at] {
			continue
		}
		seen[at] = true
		f := evalFloor{At: at, KeepsExpected: shareAtLeast(c.expected, at), DropsOther: 1 - shareAtLeast(c.other, at), SilencesNoAnswer: 1 - shareAtLeast(c.noAnswer, at)}
		if answerable > 0 {
			f.KeepsAnswerable = float64(countAtLeast(c.bestExp, at)) / float64(answerable)
		}
		if len(c.other) == 0 {
			f.DropsOther = 0
		}
		if len(c.noAnswer) == 0 {
			f.SilencesNoAnswer = 0
		}
		r3 := func(x float64) float64 { return math.Round(x*1000) / 1000 }
		f.KeepsExpected, f.KeepsAnswerable, f.DropsOther, f.SilencesNoAnswer = r3(f.KeepsExpected), r3(f.KeepsAnswerable), r3(f.DropsOther), r3(f.SilencesNoAnswer)
		s.Floors = append(s.Floors, f)
	}
	return s
}

func countAtLeast(xs []float64, at float64) int {
	n := 0
	for _, x := range xs {
		if x >= at {
			n++
		}
	}
	return n
}

func shareAtLeast(xs []float64, at float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	return float64(countAtLeast(xs, at)) / float64(len(xs))
}

// quantile of sorted xs, linear between ranks.
func quantile(xs []float64, q float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	pos := q * float64(len(xs)-1)
	i := int(pos)
	if i+1 >= len(xs) {
		return xs[len(xs)-1]
	}
	return xs[i] + (xs[i+1]-xs[i])*(pos-float64(i))
}

func dist(xs []float64) evalDist {
	if len(xs) == 0 {
		return evalDist{}
	}
	s := append([]float64(nil), xs...)
	sort.Float64s(s)
	sum := 0.0
	for _, x := range s {
		sum += x
	}
	r := func(x float64) float64 { return math.Round(x*10000) / 10000 }
	return evalDist{N: len(s), Min: r(s[0]), P10: r(quantile(s, .1)), P25: r(quantile(s, .25)), Median: r(quantile(s, .5)), P75: r(quantile(s, .75)),
		P90: r(quantile(s, .9)), Max: r(s[len(s)-1]), Mean: r(sum / float64(len(s)))}
}

func timesOf(ms []float64) evalTime {
	if len(ms) == 0 {
		return evalTime{}
	}
	s := append([]float64(nil), ms...)
	sort.Float64s(s)
	r := func(x float64) float64 { return math.Round(x*10) / 10 }
	return evalTime{Median: r(quantile(s, .5)), P95: r(quantile(s, .95)), Max: r(s[len(s)-1])}
}

func durMs(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

// evalJob is one eval, running or done; the last per project is kept (in
// memory) so the page can show it again.
type evalJob struct {
	mu      sync.Mutex
	state   string // running, done, failed, stopped
	done    int
	total   int
	err     string
	result  *EvalResult
	Cancel  context.CancelFunc
	project string
}

// EvalStatus is GET /api/projects/{id}/eval.
type EvalStatus struct {
	State  string      `json:"state"` // none, running, done, failed, stopped
	Done   int         `json:"done"`
	Total  int         `json:"total"`
	Error  string      `json:"error,omitempty"`
	Result *EvalResult `json:"result,omitempty"`
}

func (j *evalJob) Status() EvalStatus {
	j.mu.Lock()
	defer j.mu.Unlock()
	return EvalStatus{State: j.state, Done: j.done, Total: j.total, Error: j.err, Result: j.result}
}

// evalRunner runs one eval at a time (it competes with chats for the
// embedder and the reranker) and keeps each project's last.
type evalRunner struct {
	mu      sync.Mutex
	jobs    map[string]*evalJob
	running *evalJob
}

var ErrEvalBusy = errors.New("an eval is already running; wait for it or stop it")

func (r *evalRunner) Get(project string) *evalJob {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobs[project]
}

// forget drops a removed project's eval, stopping it if it runs.
func (r *evalRunner) forget(project string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if j := r.jobs[project]; j != nil {
		j.Cancel()
		delete(r.jobs, project)
	}
}

// StartEval starts an eval of project p in the background.
func (d *DocService) StartEval(p store.Project, f evalFile) (*evalJob, error) {
	if d.Rag == nil {
		return nil, errors.New("the search index couldn't be opened; see the log")
	}
	d.Evals.mu.Lock()
	defer d.Evals.mu.Unlock()
	if d.Evals.running != nil {
		return nil, ErrEvalBusy
	}
	if d.ctx.Err() != nil {
		return nil, supervisor.ErrShuttingDown
	}
	ctx, cancel := context.WithCancel(d.ctx)
	job := &evalJob{state: "running", total: len(f.Questions), Cancel: cancel, project: p.ID}
	if d.Evals.jobs == nil {
		d.Evals.jobs = map[string]*evalJob{}
	}
	d.Evals.jobs[p.ID], d.Evals.running = job, job
	d.wg.Add(1)
	go func() {
		defer d.wg.Done()
		defer cancel()
		res, err := d.runEval(ctx, p, f, job)
		job.mu.Lock()
		switch {
		case err == nil:
			job.state, job.result = "done", res
		case ctx.Err() != nil:
			job.state, job.err = "stopped", "stopped before the end"
		default:
			job.state, job.err = "failed", err.Error()
		}
		job.mu.Unlock()
		d.Evals.mu.Lock()
		if d.Evals.running == job {
			d.Evals.running = nil
		}
		d.Evals.mu.Unlock()
	}()
	return job, nil
}

// evalQ is a question resolved against the project's sources.
type evalQ struct {
	in      evalQuestionIn
	out     *EvalQuestion
	targets []evalTarget
}

// runEval searches every question with each pipeline and adds up the
// numbers.
func (d *DocService) runEval(ctx context.Context, p store.Project, f evalFile, job *evalJob) (*EvalResult, error) {
	began := time.Now()
	docs, err := d.Store.ProjectDocs(p.ID)
	if err != nil {
		return nil, err
	}
	states, err := d.Rag.States(p.ID)
	if err != nil {
		return nil, err
	}
	budget := f.Budget
	if budget <= 0 {
		budget = rag.MaxPassageBudget
	}
	res := &EvalResult{Name: f.Name, Project: p.Name, ProjectID: p.ID, Started: began, K: evalK, Setup: d.evalSetup(p.ID, budget), Questions: []EvalQuestion{}}
	scope := rag.RagScope{ProjectID: p.ID}
	names := map[string]string{}
	searchable := map[string]bool{}
	for _, doc := range docs {
		st, ok := states[doc.ID]
		indexed := ok && st.State == rag.IdxReady
		switch {
		case doc.Checked && doc.Status == store.DocReady && indexed:
			scope.Docs = append(scope.Docs, doc.ID)
			names[doc.ID] = doc.Name
			searchable[doc.ID] = true
		case indexed:
			scope.Others = append(scope.Others, doc.ID)
		}
	}
	res.Setup.Sources = len(scope.Docs)
	cc := d.Rag.ProjectChunks(scope.Docs)
	res.Setup.Chunks, res.Setup.Embedded, res.Setup.WithSummary, res.Setup.VectorsWithSummary, res.Setup.Renewing = cc.Chunks, cc.Embedded, cc.WithCtx, cc.VecCtx, cc.Renewing
	res.Setup.Summaries, res.Setup.Contexts, res.Setup.Described = p.Summaries, p.Contexts, cc.Described
	hasSum := cc.WithCtx > 0 || cc.Described > 0
	if len(scope.Docs) == 0 {
		return nil, errors.New("no source of this project can be searched: none is checked, read and indexed")
	}
	if n := len(docs) - len(scope.Docs); n > 0 {
		res.Notes = append(res.Notes, fmt.Sprintf("%s searched; %d unchecked, unread or not indexed yet left out, as in a chat", Plural(len(scope.Docs), "source"), n))
	}

	texts := map[string]string{}
	text := func(doc store.ProjectDoc) (string, error) {
		if t, ok := texts[doc.ID]; ok {
			return t, nil
		}
		t, err := d.Text(doc)
		if err == nil {
			texts[doc.ID] = t
		}
		return t, err
	}
	var qs []evalQ
	for i, in := range f.Questions {
		out := &EvalQuestion{N: i + 1, ID: in.ID, Question: in.Question, Expect: in.Expect, Note: in.Note, Answerable: len(in.Expect) > 0}
		if out.Expect == nil {
			out.Expect = []evalExpect{}
		}
		q := evalQ{in: in, out: out}
		for _, e := range in.Expect {
			doc, n := sourceByName(docs, e.Source)
			var t evalTarget
			switch {
			case n == 0:
				out.Error = fmt.Sprintf("no source is named %q", e.Source)
			case n > 1:
				out.Error = fmt.Sprintf("%d sources have %q in their name; give the whole name", n, e.Source)
			case !searchable[doc.ID]:
				out.Error = fmt.Sprintf("%s isn't searched: it is %s", doc.Name, unsearchedWhy(doc, states))
			default:
				t.Doc = doc.ID
				if strings.TrimSpace(e.Quote) != "" {
					txt, err := text(doc)
					if err == nil {
						t.Spans = findQuote(txt, e.Quote)
					}
					if len(t.Spans) == 0 {
						out.Error = fmt.Sprintf("the quote %q isn't in the text of %s", textx.CutRunes(strings.TrimSpace(e.Quote), 60), doc.Name)
					}
				}
			}
			if out.Error != "" {
				break
			}
			q.targets = append(q.targets, t)
		}
		qs = append(qs, q)
	}

	type stageAcc struct {
		ran, finalRan             int
		hit, srcHit, recall       []float64
		mrr, fHit, fRecall, fToks float64
		ms, total                 []float64
		skipped                   map[string]int
		depth                     evalDepth
	}
	acc := map[string]*stageAcc{}
	for _, s := range EvalStages {
		acc[s.key] = &stageAcc{hit: make([]float64, len(evalK)), srcHit: make([]float64, len(evalK)), recall: make([]float64, len(evalK)), skipped: map[string]int{}}
	}
	var vecScores, rerankScores scoreCollect
	hasVec, hasRerank := d.Rag.Vectors != nil, d.Rag.Rerank != nil
	chatLimit := d.Rag.ChatRerankLimit()
	// What a chat's reranker read: over every question, and over those
	// whose reranking of every candidate went over the chat's limit.
	var chatAll, chatOver rerankTally
	noneWhy := map[string]int{}
	// Follow-ups get a query plan from a running chat model, as a chat's
	// second and later messages do.
	followups := 0
	for _, q := range qs {
		if q.out.Error == "" && len(q.in.After) > 0 {
			followups++
		}
	}
	var planInst *supervisor.Instance
	planWhy := ""
	if followups > 0 {
		if planInst, planWhy = d.evalPlanModel(p.ID, f.Model); planInst != nil {
			res.Setup.PlanModel = planInst.Conf.Name
		}
	}
	var plans planTally
	listed := make([]string, 0, len(scope.Docs))
	for _, id := range scope.Docs {
		listed = append(listed, names[id])
	}
	note := RetrievalNote(&p, listed)
	progress := func() {
		job.mu.Lock()
		job.done++
		job.mu.Unlock()
	}
	for _, q := range qs {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out := q.out
		if out.Error != "" {
			res.Counts.Invalid++
			res.Questions = append(res.Questions, *out)
			progress()
			continue
		}
		if out.Answerable {
			res.Counts.Answerable++
		} else {
			res.Counts.Unanswerable++
		}
		out.Ranks, out.SourceRanks, out.Final, out.Ms = map[string]int{}, map[string]int{}, map[string]float64{}, map[string]int64{}
		out.After = len(q.in.After)
		overBudget := false
		runs := map[string]evalRun{}
		for _, s := range EvalStages {
			a := acc[s.key]
			switch {
			case s.key == StVector && !hasVec, s.key == StHybrid && !hasVec:
				continue
			case (s.key == StRerank || s.key == StRerankChat || s.key == StRerankNoSum) && !hasRerank:
				continue
			case (s.key == StKeywordNoSum || s.key == StRerankNoSum) && !hasSum:
				continue
			case (s.key == StFollowup || s.key == StPlan) && len(q.in.After) == 0:
				continue
			}
			var run evalRun
			switch s.key {
			case StFollowup:
				r, ok := fullestRun(runs)
				if !ok {
					continue
				}
				run = r
			case StPlan:
				base := rag.RetrieveReq{Query: q.in.Question, Scope: scope, Budget: budget, Names: names, RerankLimit: evalRerankLimit}
				r, skip, err := d.evalPlanRun(ctx, q, planInst, planWhy, note, base, runs, &plans)
				if err != nil {
					return nil, err
				}
				if skip != "" {
					a.skipped[skip]++
					out.Skipped = append(out.Skipped, s.label+": "+skip)
					continue
				}
				out.Plan = r.plan
				run = r
			default:
				tr := &rag.RetrieveTrace{}
				limit := evalRerankLimit
				if s.key == StRerankChat {
					limit = 0 // the chat's own
				}
				start := time.Now()
				ps, info, err := d.Rag.Retrieve(ctx, rag.RetrieveReq{Query: q.in.Question, Scope: scope, Budget: budget, Names: names, Skip: s.skip, RerankLimit: limit, Trace: tr})
				took := time.Since(start)
				if err != nil {
					if ctx.Err() != nil {
						return nil, ctx.Err()
					}
					return nil, fmt.Errorf("searching question %d: %w", out.N, err)
				}
				// The chat's row is what a chat got, reranked or not.
				ran := true
				switch s.key {
				case StVector, StHybrid:
					ran = info.Vector
				case StRerank, StRerankNoSum:
					ran = info.Rerank
				}
				if !ran {
					why := strings.Join(info.Notes, "; ")
					if why == "" {
						why = "it didn't run"
					}
					a.skipped[why]++
					out.Skipped = append(out.Skipped, s.label+": "+why)
					continue
				}
				run = evalRun{ps: ps, tr: tr, info: info, took: took}
				switch s.key {
				case StKeyword, StKeywordNoSum:
					run.own = tr.KeywordDur
				case StVector:
					run.own = tr.VectorDur
				case StHybrid:
					run.own = tr.KeywordDur + tr.VectorDur
				default:
					run.own = tr.RerankDur
				}
				runs[s.key] = run
			}
			tr := run.tr
			out.Ms[s.key] = run.took.Milliseconds()
			a.ms = append(a.ms, durMs(run.own))
			a.total = append(a.total, durMs(run.took))
			switch s.key {
			case StHybrid:
				vecScores.add(tr.Vector, q.targets, out.Answerable)
				out.TopVector = topScore(tr.Vector)
			case StRerank:
				if tr.RerankDur > chatLimit {
					res.Counts.OverBudget++
					overBudget = true
				}
				rerankScores.add(tr.Reranked, q.targets, out.Answerable)
				out.TopRerank = topScore(tr.Reranked)
			case StRerankChat:
				n := len(tr.Reranked)
				if n < tr.RerankTop {
					out.ChatReranked = &n
				}
				chatAll.add(n, tr.RerankTop)
				if overBudget {
					chatOver.add(n, tr.RerankTop)
				}
				if n == 0 && tr.RerankTop > 0 {
					why := "it didn't run"
					for _, note := range run.info.Notes {
						if w, ok := strings.CutPrefix(note, "not reranked: "); ok {
							why = w
						}
					}
					noneWhy[why]++
				}
			}
			switch s.key {
			case StRerankChat, StKeywordNoSum, StRerankNoSum, StFollowup, StPlan:
			default:
				out.Top = evalTops(tr.Ranked, q.targets, names)
			}
			// The depth rule's own numbers; the follow-up row's run is
			// another row's, counted there.
			if tr.Kept > 0 && s.key != StFollowup {
				a.depth.add(tr, q.targets, out.Answerable)
				if out.Kept == nil {
					out.Kept = map[string]int{}
				}
				out.Kept[s.key] = tr.Kept
				if tr.Weak {
					out.Weak = append(out.Weak, s.key)
				}
			}
			if !out.Answerable {
				continue
			}
			ranks := ranksOf(tr.Ranked, q.targets)
			first, srcFirst := firstRank(ranks), firstRank(sourceRanksOf(tr.Ranked, q.targets))
			out.Ranks[s.key], out.SourceRanks[s.key] = first, srcFirst
			final := coveredBy(run.ps, q.targets)
			out.Final[s.key] = math.Round(final*1000) / 1000
			a.ran++
			for i, k := range evalK {
				if first > 0 && first <= k {
					a.hit[i]++
				}
				if srcFirst > 0 && srcFirst <= k {
					a.srcHit[i]++
				}
				a.recall[i] += recallAt(ranks, k)
			}
			if first > 0 {
				a.mrr += 1 / float64(first)
			}
			a.finalRan++
			if final > 0 {
				a.fHit++
			}
			a.fRecall += final
			toks := 0
			for _, p := range run.ps {
				toks += p.Tokens
			}
			a.fToks += float64(toks)
		}
		res.Questions = append(res.Questions, *out)
		progress()
	}
	res.Counts.Questions = len(qs)
	for _, s := range EvalStages {
		a := acc[s.key]
		st := EvalStage{Key: s.key, Label: s.label, Ran: a.ran, Hit: make([]float64, len(evalK)), SourceHit: make([]float64, len(evalK)), Recall: make([]float64, len(evalK)),
			Ms: timesOf(a.ms), TotalMs: timesOf(a.total)}
		r3 := func(x float64) float64 { return math.Round(x*1000) / 1000 }
		if a.ran > 0 {
			n := float64(a.ran)
			for i := range evalK {
				st.Hit[i], st.SourceHit[i], st.Recall[i] = r3(a.hit[i]/n), r3(a.srcHit[i]/n), r3(a.recall[i]/n)
			}
			st.MRR = r3(a.mrr / n)
		}
		if a.finalRan > 0 {
			n := float64(a.finalRan)
			st.FinalHit, st.FinalRecall, st.FinalTokens = r3(a.fHit/n), r3(a.fRecall/n), math.Round(a.fToks/n)
		}
		if a.depth.Ran > 0 {
			dp := a.depth
			dp.Kept, dp.Best = math.Round(float64(dp.kept)/float64(dp.Ran)*10)/10, rag.RagBest
			st.Depth = &dp
		}
		switch {
		case (s.key == StVector || s.key == StHybrid) && !hasVec:
			st.Note = "no embedder is set (Settings, Add-ons, Documents)"
		case (s.key == StRerank || s.key == StRerankChat || s.key == StRerankNoSum) && !hasRerank:
			st.Note = "no reranker is set (Settings, Add-ons, Documents)"
		case (s.key == StKeywordNoSum || s.key == StRerankNoSum) && !hasSum:
			st.Note = EvalNoSumReason
		case (s.key == StFollowup || s.key == StPlan) && followups == 0:
			st.Note = evalNoFollowups
		case s.key == StFollowup:
			st.Note = fmt.Sprintf("%s asked after earlier turns, searched for as written: the fullest search's own runs", Plural(followups, "question"))
		case s.key == StPlan && planInst == nil:
			st.Note = planWhy
		case s.key == StPlan:
			st.Note = plans.note(planInst.Conf.Name, a.skipped)
		case s.key == StRerankNoSum && len(a.skipped) == 0:
			st.Note = noSumNote(hasVec, cc)
		case s.key == StRerankChat:
			st.Note = chatAll.note(chatLimit, noneWhy)
		case len(a.skipped) > 0:
			st.Note = skippedNote(a.skipped)
		}
		res.Stages = append(res.Stages, st)
	}
	if note := contextsGainNote(res.Stages, res.Setup); note != "" {
		res.Notes = append(res.Notes, note)
	}
	res.Scores.Vector = vecScores.set(res.Counts.Answerable)
	res.Scores.Rerank = rerankScores.set(res.Counts.Answerable)
	if res.Counts.OverBudget > 0 {
		note := fmt.Sprintf("reranking every candidate took longer than a chat allows (%s) for %s", chatLimit, Plural(res.Counts.OverBudget, "question"))
		if then := chatOver.then(); then != "" {
			note += ": a chat " + then
		}
		res.Notes = append(res.Notes, note)
	}
	res.TookMs = time.Since(began).Milliseconds()
	return res, nil
}

// evalRun is one pipeline's search for one question: its passages, trace
// and how it went, the whole time (with a query plan) and the stage's own
// part; plan is what the query plan said.
type evalRun struct {
	ps   []rag.Passage
	tr   *rag.RetrieveTrace
	info rag.SearchInfo
	took time.Duration
	own  time.Duration
	plan *QueryPlan
}

// fullestRun is the question's search as written by the fullest pipeline
// that ran for it: what a chat would have searched without a query plan.
func fullestRun(runs map[string]evalRun) (evalRun, bool) {
	for _, k := range []string{StRerank, StHybrid, StKeyword} {
		if r, ok := runs[k]; ok {
			return r, true
		}
	}
	return evalRun{}, false
}

// evalPlanRun is a follow-up's search as a chat does it: the query plan
// from the chat model (askQueryPlan, as in a chat, given the question's
// earlier turns after the project's note), then the fullest pipeline for
// its queries. A plan that fails leaves the message as written, as in a
// chat (the as-is run); one that says no search finds nothing. skip says
// why the question has no such run.
func (d *DocService) evalPlanRun(ctx context.Context, q evalQ, inst *supervisor.Instance, why, note string, rr rag.RetrieveReq, runs map[string]evalRun, t *planTally) (evalRun, string, error) {
	if inst == nil {
		return evalRun{}, why, nil
	}
	asIs, ok := fullestRun(runs)
	if !ok {
		return evalRun{}, "the question as written wasn't searched", nil
	}
	if !planWanted(q.in.Question) {
		t.long++
		return asIs, "", nil
	}
	release, ok := d.Mgr.Sched.UseRunning(inst)
	if !ok {
		return evalRun{}, inst.Conf.Name + " isn't running now", nil
	}
	prefix := []map[string]any{{"role": "system", "content": note}}
	for _, turn := range q.in.After {
		prefix = append(prefix, map[string]any{"role": turn.Role, "content": turn.Content})
	}
	plan := AskQueryPlan(ctx, d.Mgr, PlanRequest{Inst: inst, Prefix: prefix, Message: q.in.Question, Source: supervisor.SrcChat, Timeout: evalPlanLimit})
	release()
	if err := ctx.Err(); err != nil {
		return evalRun{}, "", err
	}
	planned := time.Duration(plan.Ms) * time.Millisecond
	t.ms = append(t.ms, float64(plan.Ms))
	if planned > QueryPlanTimeout {
		t.over++
	}
	var run evalRun
	switch {
	case plan.Err != "":
		t.failed++
		run = asIs
		run.took += planned
	case plan.None:
		t.none++
		run = evalRun{tr: &rag.RetrieveTrace{}, took: planned}
	default:
		t.rewritten++
		rr.Queries, rr.Trace = plan.Queries, &rag.RetrieveTrace{}
		start := time.Now()
		ps, info, err := d.Rag.Retrieve(ctx, rr)
		if err != nil {
			if ctx.Err() != nil {
				return evalRun{}, "", ctx.Err()
			}
			return evalRun{}, "", fmt.Errorf("searching question %d's query plan: %w", q.out.N, err)
		}
		run = evalRun{ps: ps, tr: rr.Trace, info: info, took: planned + time.Since(start)}
	}
	run.own, run.plan = planned, &plan
	return run, "", nil
}

// planTally adds up what the eval's query plans did.
type planTally struct {
	rewritten, none, failed, long, over int
	ms                                  []float64
}

// note is the query plan row's: what the plans said and how long they took.
func (t planTally) note(model string, skipped map[string]int) string {
	var parts []string
	if t.rewritten > 0 {
		parts = append(parts, fmt.Sprintf("%d rewritten", t.rewritten))
	}
	if t.none > 0 {
		parts = append(parts, fmt.Sprintf("%d needed no search (no passages)", t.none))
	}
	if t.failed > 0 {
		parts = append(parts, fmt.Sprintf("%d failed and were searched as written", t.failed))
	}
	if t.long > 0 {
		parts = append(parts, fmt.Sprintf("%d long enough to be searched as written", t.long))
	}
	s := "query plans by " + model
	if len(parts) > 0 {
		s += ": " + joinAnd(parts)
	}
	if len(t.ms) > 0 {
		s += "; median " + fmt.Sprint(time.Duration(timesOf(t.ms).Median*float64(time.Millisecond)).Round(10*time.Millisecond))
	}
	if t.over > 0 {
		s += fmt.Sprintf("; %d took longer than a chat waits (%s), and a chat would search as written then", t.over, QueryPlanTimeout)
	}
	if len(skipped) > 0 {
		s += "; " + skippedNote(skipped)
	}
	return s
}

func skippedNote(skipped map[string]int) string {
	var whys []string
	for why, n := range skipped {
		whys = append(whys, fmt.Sprintf("skipped for %s: %s", Plural(n, "question"), why))
	}
	sort.Strings(whys)
	return strings.Join(whys, "; ")
}

// add counts one search the depth rule ran in.
func (dp *evalDepth) add(tr *rag.RetrieveTrace, ts []evalTarget, answerable bool) {
	dp.Ran++
	dp.kept += tr.Kept
	top := min(rag.RagBest, len(tr.Ranked))
	if tr.Kept < top {
		dp.Cut++
	}
	if !answerable {
		dp.NoAnswer++
		if tr.Weak {
			dp.WeakNoAnswer++
		}
		return
	}
	dp.Answerable++
	if tr.Weak {
		dp.Weak++
	}
	for _, r := range ranksOf(tr.Ranked, ts) {
		if r > tr.Kept && r <= top {
			dp.Lost++
			break
		}
	}
}

// evalPlanModel is the chat model that writes the eval's query plans: the
// file's model, else the first running one of the project's chats' models,
// then of the rest. Only one that runs now: the eval never loads a model.
func (d *DocService) evalPlanModel(project, name string) (*supervisor.Instance, string) {
	if d.Mgr == nil {
		return nil, "no chat model can be used for query plans here"
	}
	if name != "" {
		inst := d.Mgr.Get(name)
		switch {
		case inst == nil:
			return nil, fmt.Sprintf("no instance is named %q (the file's model)", name)
		case inst.Conf.Role != "":
			return nil, name + " isn't a chat model"
		case inst.State() != supervisor.StateRunning:
			return nil, name + " isn't running: start it to measure the query plan"
		}
		return inst, ""
	}
	for _, inst := range chatModelOrder(d.Mgr, d.Store, project) {
		if inst.State() == supervisor.StateRunning {
			return inst, ""
		}
	}
	return nil, "no chat model is running: start one to measure the query plan"
}

// rerankTally counts what a chat's reranker read per question: every
// candidate, only the first ones (how many), or none.
type rerankTally struct {
	all, none int
	part      []int
}

func (t *rerankTally) add(n, top int) {
	switch {
	case top == 0:
	case n >= top:
		t.all++
	case n == 0:
		t.none++
	default:
		t.part = append(t.part, n)
	}
}

func (t rerankTally) median() int {
	s := append([]int(nil), t.part...)
	sort.Ints(s)
	return s[len(s)/2]
}

// then says what a chat did for the questions over its limit.
func (t rerankTally) then() string {
	var parts []string
	if len(t.part) > 0 {
		parts = append(parts, fmt.Sprintf("reranked only the first %d (median) for %d of them", t.median(), len(t.part)))
	}
	if t.none > 0 {
		parts = append(parts, fmt.Sprintf("kept the fused order for %d", t.none))
	}
	if t.all > 0 {
		parts = append(parts, fmt.Sprintf("still reranked every one for %d", t.all))
	}
	return joinAnd(parts)
}

// note is the chat row's: what the reranker read within the chat's limit.
func (t rerankTally) note(limit time.Duration, noneWhy map[string]int) string {
	var parts []string
	if t.all > 0 {
		parts = append(parts, "every candidate for "+Plural(t.all, "question"))
	}
	if len(t.part) > 0 {
		parts = append(parts, fmt.Sprintf("only the first %d (median) for %s", t.median(), Plural(len(t.part), "question")))
	}
	if t.none > 0 {
		var whys []string
		for why := range noneWhy {
			whys = append(whys, why)
		}
		sort.Strings(whys)
		parts = append(parts, fmt.Sprintf("none for %s (%s): the fused order stood", Plural(t.none, "question"), strings.Join(whys, "; ")))
	}
	if len(parts) == 0 {
		return ""
	}
	return fmt.Sprintf("within a chat's %s the reranker read %s", limit, joinAnd(parts))
}

// joinAnd joins parts as "a, b and c".
func joinAnd(parts []string) string {
	switch len(parts) {
	case 0:
		return ""
	case 1:
		return parts[0]
	}
	return strings.Join(parts[:len(parts)-1], ", ") + " and " + parts[len(parts)-1]
}

func topScore(list []rag.RagHit) *float64 {
	if len(list) == 0 {
		return nil
	}
	v := math.Round(list[0].Score*10000) / 10000
	return &v
}

// evalTops are the first hits of a ranked list, for a question's line.
func evalTops(list []rag.RagHit, ts []evalTarget, names map[string]string) []evalTop {
	var out []evalTop
	for _, h := range list[:min(len(list), evalTopN)] {
		out = append(out, evalTop{Source: names[h.DocID], Section: h.Chunk.Section, Page: h.Chunk.Page, Score: math.Round(h.Score*10000) / 10000,
			Expected: targetsHave(ts, h.DocID, h.Chunk.Start, h.Chunk.End)})
	}
	return out
}

// unsearchedWhy says why a source isn't searched.
func unsearchedWhy(doc store.ProjectDoc, states map[string]rag.RagDocState) string {
	switch {
	case !doc.Checked:
		return "unchecked"
	case doc.Status != store.DocReady:
		return "not read (" + doc.Status + ")"
	}
	if st, ok := states[doc.ID]; ok && st.State == rag.IdxError {
		return "not indexed: " + st.Error
	}
	return "still being indexed"
}

// evalSetup records the models, the chunker and the search's numbers.
func (d *DocService) evalSetup(project string, budget int) evalSetup {
	rule := d.Rag.DepthRule()
	s := evalSetup{ChunkerVersion: rag.ChunkerVersion, ChunkTokens: d.ChunkSize.Target, ChunkMinTokens: d.ChunkSize.Min, Candidates: rag.RagCandidates, RRFK: rag.RagRRFK,
		RerankTop: d.Rag.RerankTopN(), Best: rag.RagBest, Neighbours: rag.RagNear, Budget: budget, RerankBudgetMs: d.Rag.ChatRerankLimit().Milliseconds(),
		ScoreFloor: rule.Floor, ScoreGap: rule.Gap, PlanTimeoutMs: QueryPlanTimeout.Milliseconds()}
	if s.ChunkTokens == 0 {
		s.ChunkTokens, s.ChunkMinTokens = rag.DefaultChunkSize.Target, rag.DefaultChunkSize.Min
	}
	for _, e := range d.Conf.Models() {
		switch e.Role {
		case config.RoleDocEmbed:
			if d.Vec != nil {
				s.Embedder, s.EmbedderFile, s.EmbedderModel = e.Key, e.Preset.Ref, d.Vec.Emb.ModelID()
			}
		case config.RoleDocRerank:
			if d.Rag != nil && d.Rag.Rerank != nil {
				s.Reranker, s.RerankerFile = e.Key, e.Preset.Ref
			}
		}
	}
	if s.Embedder == "" && d.Vec != nil {
		s.Embedder, s.EmbedderModel = "custom", d.Vec.Emb.ModelID()
	}
	if s.Reranker == "" && d.Rag != nil && d.Rag.Rerank != nil {
		s.Reranker = "custom"
	}
	return s
}

// evalGainMin is how many answered questions the reranked rows need before
// the eval suggests anything about the descriptions.
const evalGainMin = 10

// contextsGainNote suggests turning the passages' descriptions off when the
// project has them and the list with the added context ranked no better than
// without it (the reranked rows, or the keyword rows without a reranker):
// they cost hours of model time, and measured they help some collections
// (long articles with many similar sections) and not others (papers).
func contextsGainNote(stages []EvalStage, s evalSetup) string {
	if !s.Contexts || s.Described == 0 {
		return ""
	}
	by := map[string]*EvalStage{}
	for i := range stages {
		by[stages[i].Key] = &stages[i]
	}
	ran := func(k string) bool { return by[k] != nil && by[k].Ran >= evalGainMin }
	with, without, what := by[StRerank], by[StRerankNoSum], "reranked list"
	if !ran(StRerank) || !ran(StRerankNoSum) {
		with, without, what = by[StKeyword], by[StKeywordNoSum], "keyword search"
		if !ran(StKeyword) || !ran(StKeywordNoSum) {
			return ""
		}
	}
	if with.MRR > without.MRR || with.Hit[0] > without.Hit[0] {
		return ""
	}
	return fmt.Sprintf("with the added context (%s with their own description) the %s was no better than without it (MRR %.3f vs %.3f, Hit@1 %.2f vs %.2f): "+
		"if that holds for questions like yours, turn off \"Describe each passage for search\" in the project's settings, which costs hours of model time",
		Plural(s.Described, "passage"), what, with.MRR, without.MRR, with.Hit[0], without.Hit[0])
}

// noSumNote says what the row without added context changed and what it
// couldn't: meaning search reads the vectors the index holds.
func noSumNote(hasVec bool, cc rag.ChunkCounts) string {
	s := "keyword search and the reranker without the summaries"
	if cc.Described > 0 {
		s = "keyword search and the reranker without the summaries and the passages' descriptions"
	}
	if !hasVec {
		return s
	}
	switch {
	case cc.VecCtx == 0:
		return s + "; meaning search as the index holds it, its vectors made without them"
	case cc.VecCtx == cc.WithCtx:
		return s + fmt.Sprintf("; meaning search as the index holds it, its vectors made with them (%d passages)", cc.VecCtx)
	}
	return s + fmt.Sprintf("; meaning search as the index holds it: %d of %d passages' vectors made with them", cc.VecCtx, cc.WithCtx)
}
