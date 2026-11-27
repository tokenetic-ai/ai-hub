package docs

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/url"
	"path"
	"sort"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/imagegen"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// The Docs search models (docs.embedder and docs.reranker in config.yaml):
// an embedding model run as the instance doc-embedder and a reranking model
// run as doc-reranker, llama-servers on the one GPU every service model
// shares. Their files are pinned like the image models' (repo, commit, size,
// SHA-256) and downloaded into the HF cache before they start; the launch
// only checks that they are there.

const (
	embedTimeout  = 2 * time.Minute
	rerankTimeout = time.Minute
)

// DocModels fetches the Docs models' files, starts them, and answers for
// them. It is nil when Docs has no model.
type DocModels struct {
	mgr    *supervisor.Manager
	Models []config.DocModelEntry
	byName map[string]config.DocModelEntry
	Embed  *embedClient
	Rerank *rerankClient

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	// One download at a time, in config order.
	mu       sync.Mutex
	running  bool
	queue    []string
	waiting  map[string]bool
	current  *imagegen.ImageDownload
	curName  string
	fetchErr map[string]string
}

func NewDocModels(c config.DocsConf, mgr *supervisor.Manager) *DocModels {
	models := c.Models()
	if len(models) == 0 {
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	dm := &DocModels{mgr: mgr, Models: models, byName: map[string]config.DocModelEntry{}, ctx: ctx, cancel: cancel,
		waiting: map[string]bool{}, fetchErr: map[string]string{}}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // our own child processes
	hc := &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	for _, e := range models {
		dm.byName[e.Name] = e
		switch e.Role {
		case config.RoleDocEmbed:
			dm.Embed = &embedClient{mgr: mgr, name: e.Name, key: e.Key, preset: e.Preset, http: hc}
		case config.RoleDocRerank:
			dm.Rerank = newRerankClient(mgr, e.Name, e.Preset, hc)
		}
	}
	return dm
}

func (dm *DocModels) Close() {
	if dm == nil {
		return
	}
	dm.cancel()
	dm.wg.Wait()
}

// Boot starts the Docs models when AI Hub starts, downloading a
// missing file first. It returns at once.
func (dm *DocModels) Boot() {
	if dm == nil {
		return
	}
	for _, e := range dm.Models {
		if dm.Fetch(e.Name) {
			continue
		}
		if err := dm.mgr.StartInstance(e.Name); err != nil {
			log.Printf("[%s] failed to start: %v", e.Name, err)
		}
	}
}

// Fetch queues a download of the model's file unless it is on disk or
// already queued, and starts the model once it is in. It reports whether a
// download is pending.
func (dm *DocModels) Fetch(name string) bool {
	if dm == nil {
		return false
	}
	e, ok := dm.byName[name]
	if !ok {
		return false
	}
	dm.mu.Lock()
	defer dm.mu.Unlock()
	if dm.waiting[name] {
		return true
	}
	if dm.ctx.Err() != nil {
		return false
	}
	if _, have := e.Preset.File.LocalPath(); have {
		return false
	}
	dm.waiting[name] = true
	delete(dm.fetchErr, name)
	dm.queue = append(dm.queue, name)
	if !dm.running {
		dm.running = true
		dm.wg.Add(1)
		go dm.run()
	}
	return true
}

func (dm *DocModels) run() {
	defer dm.wg.Done()
	for {
		dm.mu.Lock()
		if len(dm.queue) == 0 || dm.ctx.Err() != nil {
			for _, n := range dm.queue {
				delete(dm.waiting, n)
				dm.fetchErr[n] = "download stopped: AI Hub is shutting down"
			}
			dm.queue, dm.running, dm.current, dm.curName = nil, false, nil, ""
			dm.mu.Unlock()
			return
		}
		name := dm.queue[0]
		dm.queue = dm.queue[1:]
		e := dm.byName[name]
		f := e.Preset.File
		dm.current, dm.curName = &imagegen.ImageDownload{File: path.Base(f.Path), TotalMB: f.Size >> 20}, name
		dm.mu.Unlock()

		inst := dm.mgr.Get(name)
		logf := func(s string) {
			if inst != nil {
				inst.AddLog(s)
			}
		}
		log.Printf("[%s] downloading %s, %d MB", name, path.Base(f.Path), f.Size>>20)
		dm.mgr.Events.Add(supervisor.EvDownload, name, fmt.Sprintf("downloading %s (%d MB) for Docs search", e.Preset.Ref, f.Size>>20))
		err := imagegen.FetchPinnedFile(dm.ctx, f, hfcache.Progress{Log: logf, Every: 10 * time.Second, Bytes: func(n int64) {
			dm.mu.Lock()
			if dm.current != nil {
				dm.current.DoneMB = n >> 20
			}
			dm.mu.Unlock()
		}})
		dm.mu.Lock()
		delete(dm.waiting, name)
		dm.current, dm.curName = nil, ""
		if err != nil {
			msg := "downloading " + path.Base(f.Path) + ": " + err.Error()
			if dm.ctx.Err() != nil {
				msg = "download stopped: AI Hub is shutting down"
			}
			dm.fetchErr[name] = msg
			dm.mu.Unlock()
			logf(msg)
			log.Printf("[%s] %s", name, msg)
			if dm.ctx.Err() == nil {
				dm.mgr.Events.Add(supervisor.EvDownload, name, e.Preset.Ref+" download failed: "+err.Error())
			}
			continue
		}
		dm.mu.Unlock()
		log.Printf("[%s] model file downloaded", name)
		dm.mgr.Events.Add(supervisor.EvDownload, name, e.Preset.Ref+" downloaded")
		if dm.ctx.Err() == nil {
			if err := dm.mgr.StartInstance(name); err != nil {
				log.Printf("[%s] failed to start: %v", name, err)
			}
		}
	}
}

// DocModelStatus is what /api/status tells admins about a Docs model.
type DocModelStatus struct {
	Instance string                   `json:"instance"`
	Kind     string                   `json:"kind"`
	Preset   string                   `json:"preset"`
	Model    string                   `json:"model"`
	Ref      string                   `json:"ref"`
	GPU      int                      `json:"gpu"`
	VRAMMB   int                      `json:"vram_mb"`
	State    supervisor.InstanceState `json:"state"`
	Error    string                   `json:"error,omitempty"`
	Download *imagegen.ImageDownload  `json:"download,omitempty"`
}

func (dm *DocModels) Status() []DocModelStatus {
	if dm == nil {
		return nil
	}
	out := make([]DocModelStatus, 0, len(dm.Models))
	for _, e := range dm.Models {
		st := DocModelStatus{Instance: e.Name, Kind: e.Preset.Kind, Preset: e.Key, Model: e.Preset.Label, Ref: e.Preset.Ref, GPU: e.GPU,
			VRAMMB: e.Preset.VRAMMB, State: supervisor.StateStopped}
		if inst := dm.mgr.Get(e.Name); inst != nil {
			s := inst.Status()
			st.State, st.Error = s.State, s.LastError
		}
		dm.mu.Lock()
		switch {
		case dm.waiting[e.Name] && dm.curName == e.Name && dm.current != nil:
			cp := *dm.current
			st.State, st.Error, st.Download = imagegen.StateDownloading, "", &cp
		case dm.waiting[e.Name]:
			st.State, st.Error, st.Download = imagegen.StateDownloading, "", &imagegen.ImageDownload{Queued: true}
		case dm.fetchErr[e.Name] != "" && (st.State == supervisor.StateStopped || st.State == supervisor.StateCrashed):
			st.Error = dm.fetchErr[e.Name]
		}
		dm.mu.Unlock()
		out = append(out, st)
	}
	return out
}

// DocModelErr is an answer from a Docs model that wasn't what was asked:
// Status is its HTTP status (0: no answer at all).
type DocModelErr struct {
	Status int
	Msg    string
}

func (e *DocModelErr) Error() string { return e.Msg }

// Answered reports whether the model answered with an error about the
// input (not "loading" or "busy"), which a retry of the same input won't
// fix.
func (e *DocModelErr) Answered() bool {
	return e.Status >= 400 && e.Status != http.StatusServiceUnavailable && e.Status != http.StatusTooManyRequests
}

func postDocModel(ctx context.Context, hc *http.Client, inst *supervisor.Instance, route string, body any, out any) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, inst.BaseURL()+route, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := hc.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return &DocModelErr{Msg: fmt.Sprintf("%s didn't answer: %v", inst.Conf.Name, err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return &DocModelErr{Status: resp.StatusCode, Msg: fmt.Sprintf("%s %s: %s", inst.Conf.Name, route, llm.UpstreamError(resp))}
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 256<<20)).Decode(out); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return &DocModelErr{Msg: fmt.Sprintf("%s %s: an answer AI Hub can't read: %v", inst.Conf.Name, route, err)}
	}
	return nil
}

// embedClient asks doc-embedder for vectors.
type embedClient struct {
	mgr    *supervisor.Manager
	name   string
	key    string
	preset config.DocModelPreset
	http   *http.Client
}

func (e *embedClient) ModelID() string { return e.preset.ModelID(e.key) }

func (e *embedClient) Ready() error {
	_, err := llm.HelperReady(e.mgr, e.name)
	return err
}

// Embed returns one normalised vector per text; query texts get the
// model's question prefix, passages its document form.
func (e *embedClient) Embed(ctx context.Context, texts []string, query bool) ([][]float32, error) {
	inst, err := llm.HelperReady(e.mgr, e.name)
	if err != nil {
		return nil, err
	}
	release, _, err := e.mgr.Sched.Use(ctx, inst, supervisor.SrcChat, nil)
	if err != nil {
		return nil, err
	}
	defer release()
	prefix := e.preset.Doc
	if query {
		prefix = e.preset.Query
	}
	in := make([]string, len(texts))
	for i, t := range texts {
		in[i] = rag.CutTokens(prefix+t, e.preset.MaxTokens)
	}
	st := supervisor.StatsOf(e.mgr)
	start := time.Now()
	done := st.Begin()
	var out struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float64 `json:"embedding"`
		} `json:"data"`
		Usage struct {
			PromptTokens int64 `json:"prompt_tokens"`
		} `json:"usage"`
	}
	rctx, cancel := context.WithTimeout(ctx, embedTimeout)
	err = postDocModel(rctx, e.http, inst, "/v1/embeddings", map[string]any{"model": e.name, "input": in, "encoding_format": "float"}, &out)
	cancel()
	var vecs [][]float32
	if err == nil {
		vecs, err = e.vectors(len(in), out.Data)
	}
	done()
	if ctx.Err() == nil {
		rec := supervisor.StatRec{At: start, Source: supervisor.SrcChat, Route: "embeddings", Model: e.name, DurMs: time.Since(start).Milliseconds(), TTFTMs: -1, In: out.Usage.PromptTokens}
		var me *DocModelErr
		switch {
		case errors.As(err, &me) && (me.Status == http.StatusServiceUnavailable || me.Status == http.StatusTooManyRequests):
			rec.Outcome = supervisor.OutcomeRejected
		case errors.As(err, &me) && me.Answered() && me.Status < 500:
			rec.Outcome, rec.ErrMsg = supervisor.OutcomeRejected, err.Error()
		case err != nil:
			rec.Outcome, rec.ErrMsg = supervisor.OutcomeError, err.Error()
		}
		st.Record(rec)
	}
	if err != nil {
		return nil, err
	}
	return vecs, nil
}

func (e *embedClient) vectors(n int, data []struct {
	Index     int       `json:"index"`
	Embedding []float64 `json:"embedding"`
}) ([][]float32, error) {
	if len(data) != n {
		return nil, &DocModelErr{Msg: fmt.Sprintf("%s sent %d vectors for %d texts", e.name, len(data), n)}
	}
	vecs := make([][]float32, n)
	for i, d := range data {
		at := d.Index
		if at < 0 || at >= n || vecs[at] != nil {
			at = i
		}
		if len(d.Embedding) != e.preset.Dims {
			return nil, &DocModelErr{Msg: fmt.Sprintf("%s sent vectors of %d numbers; %s makes %d (is it the right model?)", e.name, len(d.Embedding), e.key, e.preset.Dims)}
		}
		v, ok := normalize(d.Embedding)
		if !ok {
			return nil, &DocModelErr{Msg: fmt.Sprintf("%s sent an empty or broken vector (zeros, NaN or Inf)", e.name)}
		}
		vecs[at] = v
	}
	return vecs, nil
}

// normalize scales v to length 1; false for a zero, NaN or Inf vector.
func normalize(v []float64) ([]float32, bool) {
	var ss float64
	for _, x := range v {
		ss += x * x
	}
	if ss == 0 || math.IsNaN(ss) || math.IsInf(ss, 0) {
		return nil, false
	}
	inv := 1 / math.Sqrt(ss)
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = float32(x * inv)
	}
	return out, true
}

// rerankClient asks doc-reranker to order passages for a question.
type rerankClient struct {
	mgr    *supervisor.Manager
	name   string
	Preset config.DocModelPreset
	http   *http.Client

	Mu sync.Mutex
	// Rate is the tokens per second it is expected to get through: the
	// Preset's figure until a request has finished, then learned. 0: no
	// limit (all candidates go).
	Rate float64
	// LastOK is what the last finished request measured (0: none yet); a
	// timeout never takes rate below it.
	LastOK float64
	// Changed is when rate last changed.
	Changed time.Time
}

const RerankMin = 4 // fewer candidates than this in the time left: skip

// RerankRetry is how long a rate too slow to rerank anything stands before
// a search tries the preset's figure again: the GPU may be free by then,
// and nothing else would ever measure it again.
var RerankRetry = 5 * time.Minute

func newRerankClient(mgr *supervisor.Manager, name string, p config.DocModelPreset, hc *http.Client) *rerankClient {
	return &rerankClient{mgr: mgr, name: name, Preset: p, http: hc, Rate: float64(p.RerankTokPerSec), Changed: time.Now()}
}

// fitCandidates is how many of the first candidates fit room tokens.
func fitCandidates(toks []int, room float64) int {
	n, sum := 0, 0.0
	for n < len(toks) && sum+float64(toks[n]) <= room {
		sum += float64(toks[n])
		n++
	}
	return n
}

// Rerank orders hits by the reranker's score: the first n of the result
// carry its scores (0 to 1), the others keep their order after them. With a
// deadline on ctx it sends only as many of the first hits as it is expected
// to get through in the time left, and none (errRerankSlow) when that's
// under rerankMin. sending, when set, hears how many it sends and about
// how long that takes (0: unknown) before it waits for them.
func (r *rerankClient) Rerank(ctx context.Context, query string, hits []rag.RagHit, sending func(n int, eta time.Duration)) ([]rag.RagHit, int, error) {
	inst, err := llm.HelperReady(r.mgr, r.name)
	if err != nil {
		return nil, 0, err
	}
	q := rag.CutTokens(query, r.Preset.MaxTokens/4)
	qt := rag.EstimateTokens(q)
	docs := make([]string, len(hits))
	toks := make([]int, len(hits))
	for i, h := range hits {
		// The chunk's text comes last, so it is what a cut takes.
		docs[i] = rag.CutTokens(RerankInput(h.Head, h.Chunk), r.Preset.MaxTokens-qt)
		toks[i] = qt + rag.EstimateTokens(docs[i])
	}
	n := len(hits)
	r.Mu.Lock()
	rate, stale := r.Rate, time.Since(r.Changed) > RerankRetry
	r.Mu.Unlock()
	if dl, ok := ctx.Deadline(); ok && rate > 0 {
		room := time.Until(dl).Seconds() * 0.9
		n = fitCandidates(toks, rate*room)
		if n < min(RerankMin, len(hits)) && stale && float64(r.Preset.RerankTokPerSec) > rate {
			rate = float64(r.Preset.RerankTokPerSec)
			n = fitCandidates(toks, rate*room)
		}
		if n < min(RerankMin, len(hits)) {
			return nil, 0, rag.ErrRerankSlow
		}
	}
	release, _, err := r.mgr.Sched.Use(ctx, inst, supervisor.SrcChat, nil)
	if err != nil {
		return nil, 0, err
	}
	defer release()
	total := 0
	for _, t := range toks[:n] {
		total += t
	}
	if sending != nil {
		var eta time.Duration
		if rate > 0 {
			eta = time.Duration(float64(total) / rate * float64(time.Second))
		}
		sending(n, eta)
	}
	st := supervisor.StatsOf(r.mgr)
	start := time.Now()
	done := st.Begin()
	var out struct {
		Results []struct {
			Index int     `json:"index"`
			Score float64 `json:"relevance_score"`
		} `json:"results"`
		Usage struct {
			PromptTokens int64 `json:"prompt_tokens"`
		} `json:"usage"`
	}
	rctx, cancel := context.WithTimeout(ctx, rerankTimeout)
	err = postDocModel(rctx, r.http, inst, "/v1/rerank", map[string]any{"model": r.name, "query": q, "documents": docs[:n], "top_n": n}, &out)
	cancel()
	took := time.Since(start)
	done()
	var res []rag.RagHit
	if err == nil {
		res, err = r.order(hits, n, out.Results)
	}
	parentDone := ctx.Err() != nil
	r.learn(err, total, took)
	if !parentDone || errors.Is(err, context.DeadlineExceeded) {
		rec := supervisor.StatRec{At: start, Source: supervisor.SrcChat, Route: "rerank", Model: r.name, DurMs: took.Milliseconds(), TTFTMs: -1, In: out.Usage.PromptTokens}
		var me *DocModelErr
		switch {
		case errors.Is(err, context.DeadlineExceeded):
			rec.Outcome = supervisor.OutcomeRejected
		case errors.As(err, &me) && !me.Answered():
			rec.Outcome = supervisor.OutcomeRejected
		case err != nil:
			rec.Outcome, rec.ErrMsg = supervisor.OutcomeError, err.Error()
		}
		st.Record(rec)
	}
	if err != nil {
		return nil, 0, err
	}
	return res, n, nil
}

// learn updates the expected rate from a request of total tokens that took
// took: a finished one measured it; one that ran out of time was at most
// half as fast as that, but a timeout never takes the rate below what the
// last finished request measured (one slow search mustn't cut reranking
// short for the ones after it).
func (r *rerankClient) learn(err error, total int, took time.Duration) {
	r.Mu.Lock()
	defer r.Mu.Unlock()
	switch {
	case err == nil && took > 0 && total > 0:
		got := float64(total) / took.Seconds()
		if r.LastOK == 0 || r.Rate == 0 {
			r.Rate = got
		} else {
			r.Rate = (r.Rate + got) / 2
		}
		r.LastOK, r.Changed = got, time.Now()
	case errors.Is(err, context.DeadlineExceeded) && took >= 100*time.Millisecond && total > 0:
		next := float64(total) / took.Seconds() / 2
		if r.Rate > 0 {
			next = min(next, r.Rate)
		}
		if r.LastOK > 0 {
			next = max(next, min(r.Rate, r.LastOK))
		}
		r.Rate, r.Changed = next, time.Now()
	}
}

func (r *rerankClient) order(hits []rag.RagHit, n int, results []struct {
	Index int     `json:"index"`
	Score float64 `json:"relevance_score"`
}) ([]rag.RagHit, error) {
	seen := make([]bool, n)
	out := make([]rag.RagHit, 0, len(hits))
	sorted := append(results[:0:0], results...)
	sort.SliceStable(sorted, func(i, j int) bool { return sorted[i].Score > sorted[j].Score })
	for _, res := range sorted {
		if res.Index < 0 || res.Index >= n || seen[res.Index] || math.IsNaN(res.Score) {
			continue
		}
		seen[res.Index] = true
		h := hits[res.Index]
		h.Score = r.scale(res.Score)
		out = append(out, h)
	}
	if len(out) == 0 {
		return nil, &DocModelErr{Msg: r.name + " sent no scores"}
	}
	for i := 0; i < n; i++ {
		if !seen[i] {
			out = append(out, hits[i])
		}
	}
	return append(out, hits[n:]...), nil
}

// DepthRule is the preset's scale for adaptive depth.
func (r *rerankClient) DepthRule() rag.DepthRule {
	return rag.DepthRule{Floor: r.Preset.ScoreFloor, Gap: r.Preset.ScoreGap}
}

// scale puts a score on 0-1: a logit reranker's through a sigmoid.
func (r *rerankClient) scale(s float64) float64 {
	if r.Preset.Logits {
		return 1 / (1 + math.Exp(-s))
	}
	return s
}

// RerankInput is a chunk as the reranker reads it. The reranker must read
// what the indexes do, or their gain is lost in the final order; but the
// passage's own description replaces the summary here, as the two together
// ranked worse than the description alone (−0.13 R@1 on long articles).
// A passage without one keeps the summary.
func RerankInput(head string, c rag.RagChunk) string {
	if c.PCtx != "" {
		return rag.JoinInput(head, c.PCtx, rag.ChunkBody(c))
	}
	return rag.JoinInput(head, c.Ctx, rag.ChunkBody(c))
}
