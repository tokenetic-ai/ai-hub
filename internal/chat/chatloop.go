package chat

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/reader"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
)

func cloneSteps(in []store.ToolStep) []store.ToolStep {
	if len(in) == 0 {
		return nil
	}
	out := make([]store.ToolStep, len(in))
	for i, s := range in {
		out[i] = s
		out[i].Calls = append([]store.ToolCall(nil), s.Calls...)
	}
	return out
}

// modelHold is the reply's hold on its model (sched.Use); it lets go while
// a call waits for a person, and the next round takes it again.
type modelHold struct{ release func() }

func (h *modelHold) drop() {
	if h.release != nil {
		h.release()
		h.release = nil
	}
}

// toolNow is the clock of the tools' system note.
var toolNow = time.Now

// replyRun is one reply being written: one or more rounds of streaming
// from llama-server, with tool calls between them.
type replyRun struct {
	cs   *ChatService
	ctx  context.Context
	g    *generation
	inst *supervisor.Instance
	p    ChatParams
	hold *modelHold

	v        store.Variant
	start    time.Time
	firstAt  time.Time
	lastSave time.Time

	tools  []tools.ChatTool
	byName map[string]tools.ChatTool
	nctx   int
	grants []store.ToolGrant
	used   map[string]bool // call IDs given out in this reply
	// numbers is the reply's result numbering (takeResultNumbers).
	numbers tools.ToolReplyState
	// docs is what the reply got from its project, for its stats.
	docs *docs.ReplyDocs

	rounds    int // requests made to the model
	tokens    int
	genSec    float64
	last      roundResult
	roundWait time.Duration // waited for the model, counted with the next round
}

type streamCall struct {
	id, name string
	args     strings.Builder
}

// roundResult is one streamed request.
type roundResult struct {
	content, reasoning string // reasoning raw, as streamed
	reasoningMs        int64
	calls              []*streamCall
	// details are a cloud model's reasoning_details as streamed.
	details []json.RawMessage
	finish  string
	errMsg  string
	status  int // llama-server's HTTP status when it refused the request
	// overflow: it refused the request as longer than the model's context
	// (errMsg says so to the user); the same request can't be tried again.
	overflow          bool
	stopped           bool
	tps, promptTPS    float64
	tokens, promptTok int
	start, first, end time.Time
}

const (
	FinalRoundNote = "(Note from the system: no more tool calls are possible in this reply. Answer now with what you have.)"
	QwenToolHint   = "The model wrote its tool call inside its thinking instead of making it (a known llama.cpp issue with Qwen3.5 templates, #20837), and did again with thinking off. Try again, or turn its tools off for this chat."
)

// reply writes a chat model's reply, running the tools it calls.
func (cs *ChatService) reply(ctx context.Context, g *generation, inst *supervisor.Instance, p ChatParams, hold *modelHold) genDone {
	t := g.t
	r := &replyRun{cs: cs, ctx: ctx, g: g, inst: inst, p: p, hold: hold, start: time.Now(), lastSave: time.Now(),
		v: store.Variant{ID: t.VariantID, Status: store.VariantStreaming}, roundWait: g.waited,
		grants: append([]store.ToolGrant(nil), p.Grants...), used: map[string]bool{}}
	hist, err := cs.Store.History(t.ChatID, t.Seq)
	if err != nil {
		return r.finish(store.VariantError, "reading chat history: "+err.Error())
	}
	vision := true
	if (cs.Reader != nil && reader.HasImages(hist)) || reader.HasDescribedImages(hist) || hasToolImages(hist) {
		props, err := inst.FetchProps(ctx)
		vision = err == nil && props.Vision
		if !vision && cs.Reader != nil {
			if err := cs.describeHistory(ctx, g, inst.Conf.Name, hist); err != nil {
				if ctx.Err() != nil {
					return r.finish(store.VariantStopped, "")
				}
				return r.finish(store.VariantError, err.Error())
			}
		}
	}
	r.tools, r.nctx = cs.ToolsFor(ctx, cs.ToolCtx(t.ChatID, p.User, inst, p), inst)
	r.byName = map[string]tools.ChatTool{}
	for _, tool := range r.tools {
		r.byName[tool.Name] = tool
	}
	toolNote := ""
	if len(r.tools) > 0 {
		toolNote = toolSystemNote(r.tools, toolNow())
	}
	hasDocs := p.Project != nil && cs.Docs != nil
	// systemWith is the system prompt the model gets with the project's
	// note; the query plan's prompt starts the same.
	systemWith := func(docSvc string) string {
		s := p.System
		if hasDocs {
			s = strings.TrimSpace(s + "\n\n" + docSvc)
		}
		if toolNote != "" {
			s = strings.TrimSpace(s + "\n\n" + toolNote)
		}
		return s
	}
	docsNote := ""
	if hasDocs {
		// Before the tools' note: its time changes every hour, and what
		// follows a change is processed again, the documents with it.
		nctx := r.nctx
		if props, err := inst.Props(ctx); err == nil {
			nctx = props.NCtx
		}
		_, docsTools := r.byName["search_docs"]
		req := docs.SourcesRequest{Project: p.Project, Inst: inst, NCtx: nctx, Status: g.setStatus, Search: g.setSearch, DocsTools: docsTools}
		var toolList []map[string]any
		if len(r.tools) > 0 {
			toolList = toolDefs(r.tools, false)
		}
		// fit leaves out the oldest messages' passages when the conversation
		// would no longer fit the model's context (docsfit.go).
		fit := func(ctx context.Context, turns []store.HistoryTurn, system string, extra int) {
			cs.Docs.FitPassages(ctx, docs.PassageFit{Inst: inst, NCtx: nctx, Reply: docs.ReplyReserve(nctx, p.opts), System: system, Tools: toolList,
				Turns: turns, Extra: extra, Vision: vision})
		}
		ui := lastUserTurn(hist)
		if ui >= 0 {
			stored := hist[ui].Docs
			if stored != nil && stored.Stub != "" {
				// Answered again after a later reply left its passages out (the
				// later turns are gone now): it goes with them, as it first did.
				c := *stored
				c.Stub = ""
				stored = &c
			}
			req.Query, req.Stored = hist[ui].Content, stored
			if lastUserTurn(hist[:ui]) >= 0 {
				req.Earlier = docs.LatestPassages(hist[:ui])
				prior, message := hist[:ui], hist[ui]
				message.Docs = nil
				req.Plan = func(ctx context.Context, note string) docs.QueryPlan {
					// The plan's prompt is the reply's prefix, fitted by the same
					// rule, with room kept for the passages the search will add.
					fit(ctx, append(append([]store.HistoryTurn(nil), prior...), message), systemWith(note), rag.PassageBudget(nctx)+docs.FitPassageTags)
					return docs.AskQueryPlan(ctx, cs.mgr, docs.PlanRequest{Inst: inst, Prefix: llm.PromptMessages(prior, systemWith(note), vision), Message: message.Content,
						Tools: toolList, Think: p.Think, Source: supervisor.SrcChat})
				}
			}
		}
		src, err := cs.Docs.Sources(ctx, req)
		if err != nil {
			if ctx.Err() != nil {
				return r.finish(store.VariantStopped, "")
			}
			return r.finish(store.VariantError, "reading the project's sources: "+err.Error())
		}
		docsNote = src.System
		r.docs = src.Docs
		// The message carries what it is answered with, stored so later
		// turns send it again unchanged.
		if ui >= 0 && src.Passages != hist[ui].Docs {
			if err := cs.Store.SetMessageDocs(hist[ui].MessageID, src.Passages); err != nil {
				return r.finish(store.VariantError, "saving the passages found: "+err.Error())
			}
			hist[ui].Docs = src.Passages
		}
		if ui > 0 {
			fit(ctx, hist[:ui+1], systemWith(docsNote), 0)
			r.docs.Dropped = docs.Stubbed(hist[:ui])
		}
		// Web results are numbered after the sources, so [n] means one thing.
		r.numbers.Numbers = len(src.Docs.Given)
	}
	return r.loop(llm.PromptMessages(hist, systemWith(docsNote), vision))
}

func (r *replyRun) loop(msgs []map[string]any) genDone {
	think := r.p.Think
	var loose, triedLoose, triedParse, triedThink bool
	for {
		tooled := len(r.tools) > 0 && r.stepCount() < r.cs.ToolRounds()
		final := len(r.tools) > 0 && !tooled
		if r.hold.release == nil {
			if done, ok := r.reacquire(); !ok {
				return done
			}
		}
		rr := r.streamRound(r.body(msgs, tooled, final, think, loose))
		r.recordRound(rr)
		switch {
		case rr.stopped:
			return r.finish(store.VariantStopped, "")
		case rr.errMsg != "":
			if tooled && rr.status >= 400 && rr.status < 500 && !triedLoose && !rr.overflow && r.inst.Remote == nil {
				// llama-server may refuse a tool's schema as a grammar (#30321);
				// a request over the context is refused with a 400 too, but
				// sending it again would only fail again.
				log.Printf("chat %s: %s refused the tools (%s); trying again with plain schemas", r.g.t.ChatID, r.inst.Conf.Name, rr.errMsg)
				triedLoose, loose = true, true
				r.resetRound()
				continue
			}
			if tooled && strings.Contains(rr.errMsg, "Failed to parse") && !triedParse && r.inst.Remote == nil {
				// Text mixed with calls can fail to parse once (#20260).
				triedParse = true
				r.resetRound()
				continue
			}
			return r.finish(store.VariantError, rr.errMsg)
		case tooled && len(rr.calls) > 0 && (rr.finish == "tool_calls" || rr.finish == "stop"):
			si := r.addStep(rr, "")
			if !r.runCalls(si) {
				return r.finish(store.VariantStopped, "")
			}
			turns := store.StepTurns(r.stepAt(si), true)
			r.cs.fillToolImages(turns)
			stepMsgs := llm.PromptMessages(turns, "", true)
			if d := mergeReasoningDetails(rr.details); len(d) > 0 && len(stepMsgs) > 0 && stepMsgs[0]["role"] == "assistant" {
				// A cloud model gets its reasoning back as it sent it; some
				// refuse the next round without it.
				stepMsgs[0]["reasoning_details"] = d
			}
			msgs = append(msgs, stepMsgs...)
			continue
		case tooled && len(rr.calls) > 0:
			// Cut off: the arguments may be incomplete, so nothing runs.
			why := "the reply ended before this call was complete, so it wasn't run"
			if rr.finish == "length" {
				why = "the reply hit the token limit before this call was complete, so it wasn't run"
			}
			r.addStep(rr, why)
			return r.finish(store.VariantDone, "")
		case tooled && rr.finish != "length" && strings.TrimSpace(rr.content) == "" && callInReasoning(rr.reasoning):
			if think && !triedThink {
				triedThink, think = true, false
				r.resetRound()
				continue
			}
			return r.finish(store.VariantError, QwenToolHint)
		}
		return r.finish(store.VariantDone, "")
	}
}

// lastUserTurn is the index of the last user turn in hist, -1 for none.
func lastUserTurn(hist []store.HistoryTurn) int {
	for i := len(hist) - 1; i >= 0; i-- {
		if hist[i].Role == "user" {
			return i
		}
	}
	return -1
}

// callInReasoning spots a tool call written inside the thinking (#20837).
func callInReasoning(s string) bool {
	return strings.Contains(s, "<tool_call>") || strings.Contains(s, "<function=")
}

func (r *replyRun) body(msgs []map[string]any, tooled, final, think, loose bool) map[string]any {
	if final && len(msgs) > 0 && msgs[len(msgs)-1]["role"] == "tool" {
		last := map[string]any{}
		for k, v := range msgs[len(msgs)-1] {
			last[k] = v
		}
		last["content"] = fmt.Sprint(last["content"]) + "\n\n" + FinalRoundNote
		msgs = append(append([]map[string]any(nil), msgs[:len(msgs)-1]...), last)
	}
	body := map[string]any{"messages": msgs, "stream": true, "cache_prompt": true}
	for k, val := range r.p.opts {
		body[k] = val
	}
	if !think {
		body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
		body["reasoning_effort"] = "low"
	}
	if tooled {
		body["tools"] = toolDefs(r.tools, loose)
		body["parallel_tool_calls"] = true
	}
	return body
}

// reacquire takes the model again after a call waited for a person, loading
// it if it was unloaded meanwhile.
func (r *replyRun) reacquire() (genDone, bool) {
	before := r.g.waited
	rel, err := r.cs.useInstance(r.ctx, r.g, r.inst)
	waited := r.g.waited - before
	if err != nil {
		if r.ctx.Err() != nil {
			return r.finish(store.VariantStopped, ""), false
		}
		supervisor.StatsOf(r.cs.mgr).Record(supervisor.StatRec{At: time.Now().Add(-waited), Source: supervisor.SrcChat, Route: "chat", Model: r.inst.Conf.Name,
			TTFTMs: -1, WaitMs: supervisor.WaitMs(waited), Outcome: supervisor.OutcomeError, ErrMsg: err.Error()})
		return r.finish(store.VariantError, err.Error()), false
	}
	r.roundWait += waited
	r.hold.release = rel
	return genDone{}, true
}

// streamRound sends one request and streams its answer into the reply.
func (r *replyRun) streamRound(body map[string]any) (rr roundResult) {
	g := r.g
	rr.start = time.Now()
	defer func() { rr.end = time.Now() }()
	done := supervisor.StatsOf(r.cs.mgr).Begin()
	defer done()
	data, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(r.ctx, http.MethodPost, r.inst.BaseURL()+"/v1/chat/completions", bytes.NewReader(data))
	if err != nil {
		rr.errMsg = err.Error()
		return rr
	}
	req.Header.Set("Content-Type", "application/json")
	remote := r.inst.Remote != nil
	resp, err := r.inst.HTTPClient(llm.ChatClient).Do(req)
	if err != nil {
		if r.ctx.Err() != nil {
			rr.stopped = true
			return rr
		}
		rr.errMsg = "couldn't reach " + r.inst.Conf.Name + ": " + err.Error()
		return rr
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		ue := llm.ReadUpstreamErr(resp)
		rr.status, rr.errMsg, rr.overflow = resp.StatusCode, ue.Msg, ue.Overflow
		if ue.Overflow {
			log.Printf("chat %s: %s: %s", g.t.ChatID, r.inst.Conf.Name, ue.Msg)
			rr.errMsg = overflowMsg(ue)
		}
		return rr
	}

	var split thinkSplitter
	var content, reasoning strings.Builder
	var reasonStart, reasonEnd time.Time
	emit := func(c, rs string) {
		if c == "" && rs == "" {
			return
		}
		now := time.Now()
		if rr.first.IsZero() {
			rr.first = now
		}
		if r.firstAt.IsZero() {
			r.firstAt = now
		}
		g.mu.Lock()
		defer g.mu.Unlock()
		if rs != "" {
			if reasonStart.IsZero() {
				reasonStart = now
			}
			reasoning.WriteString(rs)
			g.reasoning.WriteString(rs)
			g.publish(genEvent{"delta", map[string]string{"r": rs}})
		}
		if c != "" {
			if !reasonStart.IsZero() && reasonEnd.IsZero() {
				reasonEnd = now
			}
			content.WriteString(c)
			g.content.WriteString(c)
			g.publish(genEvent{"delta", map[string]string{"c": c}})
		}
	}
	defer func() {
		rr.content, rr.reasoning = content.String(), reasoning.String()
		if !reasonStart.IsZero() {
			end := reasonEnd
			if end.IsZero() {
				end = time.Now()
			}
			rr.reasoningMs = end.Sub(reasonStart).Milliseconds()
		}
	}()
	byIdx := map[int]*streamCall{}
	calling, ended := false, false
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 8<<20)
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "[DONE]" {
			ended = true
		}
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var ch streamChunk
		if json.Unmarshal([]byte(payload), &ch) != nil {
			continue
		}
		if ch.Error != nil {
			emit(split.flush())
			rr.errMsg = ch.Error.Message
			if rr.errMsg == "" {
				rr.errMsg = "the model's server reported an error"
			}
			if remote {
				// The cloud's own words stay in the log.
				log.Printf("chat %s: %s ended the reply with an error: %s", g.t.ChatID, r.inst.Conf.Name, textx.TruncateRunes(rr.errMsg, 300))
				rr.errMsg = "The cloud model stopped with an error. Try again."
			}
			return rr
		}
		for _, c := range ch.Choices {
			if c.Delta.ReasoningContent != "" {
				emit("", c.Delta.ReasoningContent)
			} else if c.Delta.Reasoning != "" {
				emit("", c.Delta.Reasoning)
			}
			if remote {
				rr.details = append(rr.details, c.Delta.ReasoningDetails...)
			}
			if c.Delta.Content != "" {
				emit(split.feed(c.Delta.Content))
			}
			for _, tc := range c.Delta.ToolCalls {
				call := byIdx[tc.Index]
				if call == nil || (tc.ID != "" && call.id != "" && tc.ID != call.id) {
					call = &streamCall{}
					byIdx[tc.Index] = call
					rr.calls = append(rr.calls, call)
				}
				if call.id == "" {
					call.id = tc.ID
				}
				if call.name == "" {
					call.name = tc.Function.Name
				}
				call.args.WriteString(tc.Function.Arguments)
				if !calling && call.name != "" {
					calling = true
					if rr.first.IsZero() {
						rr.first = time.Now()
					}
					g.setStatus("Preparing a call to " + call.name)
				}
			}
			if c.FinishReason != "" {
				rr.finish = c.FinishReason
			}
		}
		if ch.Timings != nil {
			rr.tps, rr.tokens = ch.Timings.PredictedPerSec, ch.Timings.PredictedN
			rr.promptTok, rr.promptTPS = ch.Timings.PromptN, ch.Timings.PromptPerSecond
		}
		if ch.Usage != nil && rr.tokens == 0 {
			rr.tokens, rr.promptTok = ch.Usage.CompletionTokens, ch.Usage.PromptTokens
		}
		if time.Since(r.lastSave) >= saveEvery {
			r.save()
		}
	}
	emit(split.flush())
	if calling {
		g.setStatus("")
	}
	if r.ctx.Err() != nil {
		rr.stopped = true
		return rr
	}
	if err := sc.Err(); err != nil {
		rr.errMsg = "reply cut off: " + err.Error()
	} else if remote && !ended {
		// The cloud ends a failed stream without [DONE].
		rr.errMsg = "The cloud ended the reply early. Try again."
	}
	if remote && rr.tps == 0 && rr.tokens > 0 && !rr.first.IsZero() {
		// No timings from a cloud: the speed is by our own clock.
		if sec := time.Since(rr.first).Seconds(); sec > 0 {
			rr.tps = float64(rr.tokens) / sec
		}
	}
	return rr
}

// recordRound counts one request to the model for the dashboard.
func (r *replyRun) recordRound(rr roundResult) {
	r.rounds++
	r.last = rr
	r.tokens += rr.tokens
	if rr.tps > 0 && rr.tokens > 0 {
		r.genSec += float64(rr.tokens) / rr.tps
	}
	rec := supervisor.StatRec{At: rr.start, Source: supervisor.SrcChat, Route: "chat", Model: r.inst.Conf.Name, DurMs: rr.end.Sub(rr.start).Milliseconds(), TTFTMs: -1,
		In: int64(rr.promptTok), Out: int64(rr.tokens), WaitMs: supervisor.WaitMs(r.roundWait)}
	r.roundWait = 0
	if !rr.first.IsZero() {
		rec.TTFTMs = rr.first.Sub(rr.start).Milliseconds()
	}
	if rr.tps > 0 && rr.tokens > 0 {
		rec.GenMs = int64(float64(rr.tokens) / rr.tps * 1000)
	}
	if rr.errMsg != "" {
		rec.Outcome, rec.ErrMsg = supervisor.OutcomeError, rr.errMsg
	}
	supervisor.StatsOf(r.cs.mgr).Record(rec)
}

// save writes the reply so far, so a crash loses at most saveEvery.
func (r *replyRun) save() {
	r.lastSave = time.Now()
	r.g.mu.Lock()
	r.v.Content, r.v.Reasoning, r.v.Steps = r.g.content.String(), r.g.reasoning.String(), cloneSteps(r.g.steps)
	r.g.mu.Unlock()
	if err := r.cs.Store.SaveVariant(r.v); err != nil {
		log.Printf("chat %s: saving partial reply: %v", r.g.t.ChatID, err)
	}
}

// finish saves how the reply ended.
func (r *replyRun) finish(status, errMsg string) genDone {
	t := r.g.t
	r.g.mu.Lock()
	r.v.Content, r.v.Reasoning, r.v.Steps = r.g.content.String(), r.g.reasoning.String(), cloneSteps(r.g.steps)
	r.g.mu.Unlock()
	r.v.Status, r.v.Error = status, errMsg
	r.v.ReasoningMs = 0
	if r.v.Reasoning != "" {
		r.v.ReasoningMs = r.last.reasoningMs
	}
	stats := ReplyStats{TotalMs: time.Since(r.start).Milliseconds(), WaitMs: supervisor.WaitMs(r.g.waited), Finish: r.last.finish,
		Tokens: r.tokens, PromptTok: r.last.promptTok, PromptTPS: r.last.promptTPS}
	if r.rounds == 1 {
		stats.TPS = r.last.tps
	} else if r.genSec > 0 {
		stats.TPS = float64(r.tokens) / r.genSec
	}
	if r.rounds > 1 {
		stats.Rounds = r.rounds
	}
	if !r.firstAt.IsZero() {
		stats.TTFTMs = r.firstAt.Sub(r.start).Milliseconds()
	}
	stats.Docs = r.docs
	r.v.Stats, _ = json.Marshal(stats)
	if err := r.cs.Store.SaveVariant(r.v); err != nil {
		log.Printf("chat %s: saving reply: %v", t.ChatID, err)
	}
	if r.rounds == 0 {
		// It ended before asking the model (history, the image reader).
		rec := supervisor.StatRec{At: r.start, Source: supervisor.SrcChat, Route: "chat", Model: r.inst.Conf.Name, DurMs: stats.TotalMs, TTFTMs: -1, WaitMs: stats.WaitMs}
		if status == store.VariantError {
			rec.Outcome, rec.ErrMsg = supervisor.OutcomeError, errMsg
		}
		supervisor.StatsOf(r.cs.mgr).Record(rec)
	}
	return genDone{MessageID: t.MessageID, VariantID: t.VariantID, Status: status, Error: errMsg,
		Content: r.v.Content, Reasoning: r.v.Reasoning, ReasoningMs: r.v.ReasoningMs, Stats: r.v.Stats, Steps: r.v.Steps}
}

// resetRound drops what a round that is tried again wrote; browsers get a
// fresh snapshot.
func (r *replyRun) resetRound() {
	g := r.g
	g.mu.Lock()
	defer g.mu.Unlock()
	g.content.Reset()
	g.reasoning.Reset()
	g.publish(genEvent{"snapshot", g.snapshotLocked()})
}

func (r *replyRun) stepCount() int {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	return len(r.g.steps)
}

func (r *replyRun) stepAt(si int) store.ToolStep {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	return cloneSteps(r.g.steps[si : si+1])[0]
}

func (r *replyRun) callAt(si, ci int) store.ToolCall {
	r.g.mu.Lock()
	defer r.g.mu.Unlock()
	return r.g.steps[si].Calls[ci]
}

// update changes one call and tells the browsers.
func (r *replyRun) update(si, ci int, fn func(c *store.ToolCall)) {
	g := r.g
	g.mu.Lock()
	defer g.mu.Unlock()
	c := &g.steps[si].Calls[ci]
	fn(c)
	g.publish(genEvent{"tool", map[string]any{"round": g.steps[si].Round, "call": *c}})
}

// addStep moves the round's text into a new step with its calls; notRun
// marks them all as not run, for that reason.
func (r *replyRun) addStep(rr roundResult, notRun string) int {
	st := store.ToolStep{Reasoning: rr.reasoning, ReasoningMs: rr.reasoningMs, Content: rr.content}
	for _, sc := range rr.calls {
		args := sc.args.String()
		c := store.ToolCall{ID: r.callID(sc.id), Name: sc.name, Args: args, Status: store.CallPending}
		if t, ok := r.byName[sc.name]; ok {
			c.Source, c.Doing, c.Label, c.Effect = t.Source, t.DoingValue(json.RawMessage(args)), t.DoneValue(json.RawMessage(args)), t.Effect
		}
		if notRun != "" {
			c.Status, c.Error, c.Result = tools.CallError, notRun, "Error: "+notRun+"."
		}
		st.Calls = append(st.Calls, c)
	}
	g := r.g
	g.mu.Lock()
	st.Round = len(g.steps) + 1
	g.steps = append(g.steps, st)
	si := len(g.steps) - 1
	g.content.Reset()
	g.reasoning.Reset()
	g.publish(genEvent{"step", cloneSteps(g.steps[si : si+1])[0]})
	g.mu.Unlock()
	r.save()
	return si
}

// callID keeps the model's ID for a call when it is safe in a URL and new in
// this reply, else makes one (9 letters and digits, which every template
// accepts).
func (r *replyRun) callID(id string) string {
	for !tools.ToolNameRe.MatchString(id) || r.used[id] {
		id = randomCallID()
	}
	r.used[id] = true
	return id
}

func randomCallID() string {
	const abc = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	b := make([]byte, 9)
	_, _ = rand.Read(b)
	for i := range b {
		b[i] = abc[int(b[i])%len(abc)]
	}
	return string(b)
}

// runCalls runs a step's calls one after another, asking first where the
// tool wants that. It is false when the reply was stopped.
func (r *replyRun) runCalls(si int) bool {
	defer r.g.setStatus("")
	n := len(r.stepAt(si).Calls)
	for ci := 0; ci < n; ci++ {
		if r.ctx.Err() != nil {
			r.interruptFrom(si, ci, "the reply was stopped")
			return false
		}
		c := r.callAt(si, ci)
		if c.Status != store.CallPending {
			continue
		}
		fail := func(msg, result string) {
			r.update(si, ci, func(c *store.ToolCall) {
				c.Status, c.Error, c.Result = tools.CallError, msg, r.truncate("Error: "+result)
			})
		}
		tool, ok := r.byName[c.Name]
		if ci >= maxCallsPerRound {
			fail(fmt.Sprintf("not run: at most %d calls per round", maxCallsPerRound),
				fmt.Sprintf("not run, because a reply may make at most %d calls at once. Call it again if you still need it.", maxCallsPerRound))
			continue
		}
		if !ok {
			names := make([]string, 0, len(r.tools))
			for _, t := range r.tools {
				names = append(names, t.Name)
			}
			fail("there is no tool named "+c.Name, fmt.Sprintf("there is no tool named %q. The tools you can call: %s.", c.Name, strings.Join(names, ", ")))
			continue
		}
		args := c.Args
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		if _, ok := llm.ArgsObject(args); !ok {
			fail("the arguments aren't a JSON object", "the arguments must be a JSON object that matches the tool's parameters.")
			continue
		}
		decided := config.ApproveAuto
		if tool.Approve == config.ApproveAsk {
			if GrantCovers(r.grants, tool) {
				decided = "grant"
			} else {
				d, ok := r.ask(si, ci, tool)
				if !ok {
					r.interruptFrom(si, ci, "the reply was stopped")
					return false
				}
				if !d.allows() {
					continue
				}
				decided = d.Decision
			}
		}
		r.run(si, ci, tool, json.RawMessage(args), decided)
		if r.ctx.Err() != nil {
			r.interruptFrom(si, ci+1, "the reply was stopped")
			return false
		}
	}
	return true
}

// ask waits for the user's answer to a call. The model is let go meanwhile.
// ok is false when the reply was stopped.
func (r *replyRun) ask(si, ci int, tool tools.ChatTool) (d ToolDecision, ok bool) {
	c := r.callAt(si, ci)
	chatID := r.g.t.ChatID
	w := r.cs.openApproval(chatID, c.ID, tool)
	defer r.cs.closeApproval(chatID, c.ID, w)
	r.update(si, ci, func(c *store.ToolCall) { c.Asking, c.Desc = true, tool.Description })
	r.g.mu.Lock()
	r.g.publish(genEvent{"tool_approval", map[string]any{"round": r.g.steps[si].Round, "call_id": c.ID, "tool": tool.Name,
		"source": tool.Source, "description": tool.Description, "args": c.Args}})
	r.g.mu.Unlock()
	r.save()
	r.hold.drop()
	r.g.setStatus("Waiting for you to allow " + tool.Name)
	timer := time.NewTimer(ApprovalTimeout)
	defer timer.Stop()
	select {
	case d = <-w.ch:
	case <-timer.C:
		d = ToolDecision{Decision: tools.DecideTimeout, Reason: "no answer within " + supervisor.FmtSpan(ApprovalTimeout)}
	case <-r.ctx.Done():
		return d, false
	}
	r.g.setStatus("")
	if gr, ok := d.Grant(tool); ok {
		r.grants = append(r.grants, gr)
	}
	r.update(si, ci, func(c *store.ToolCall) {
		c.Asking, c.Decided = false, d.Decision
		if d.allows() {
			c.Status = store.CallApproved
			return
		}
		c.Status, c.Reason, c.Result = tools.CallDenied, d.Reason, "The user denied this call."
		if d.Reason != "" {
			c.Result = "The user denied this call: " + d.Reason
		}
	})
	r.save()
	if !d.allows() {
		tool.ReportValue(r.callAt(si, ci))
	}
	return d, true
}

// run runs one call with its timeout and stores the result.
func (r *replyRun) run(si, ci int, tool tools.ChatTool, args json.RawMessage, decided string) {
	r.g.setStatus(tool.DoingValue(args))
	begin := time.Now()
	r.update(si, ci, func(c *store.ToolCall) {
		c.Status, c.Started, c.Decided = store.CallRunning, begin.UnixMilli(), decided
	})
	timeout := tool.Timeout
	if timeout <= 0 {
		timeout = defaultToolTimeout
	}
	doing := func(s string) {
		running := false
		r.update(si, ci, func(c *store.ToolCall) {
			if running = c.Status == store.CallRunning; running {
				c.Doing = s
			}
		})
		if running {
			r.g.setStatus(s)
		}
	}
	tctx, cancel := context.WithTimeout(context.WithValue(context.WithValue(r.ctx, tools.ToolReplyKey{}, &r.numbers), docs.ToolDoingKey{}, doing), timeout)
	res := runTool(tctx, tool, args)
	timedOut := tctx.Err() == context.DeadlineExceeded && r.ctx.Err() == nil && (res.Err != "" || res.Text == "")
	cancel()
	var imgs []store.ToolCallImage
	var imgsTo, imgText string
	if len(res.Images) > 0 && res.Err == "" && !timedOut && r.ctx.Err() == nil {
		imgs, imgsTo, imgText = r.toolImages(tool, res.Images)
	}
	ms := time.Since(begin).Milliseconds()
	r.update(si, ci, func(c *store.ToolCall) {
		c.Ms, c.Display, c.Summary = ms, res.Display, res.Summary
		switch {
		case r.ctx.Err() != nil:
			c.Status, c.Error, c.Result = store.CallInterrupted, "the reply was stopped", "This call didn't finish: the reply was stopped."
		case timedOut:
			msg := "it took longer than " + supervisor.FmtSpan(timeout)
			c.Status, c.Error, c.Result = tools.CallError, msg, "Error: "+msg+"."
		case res.Err != "":
			c.Status, c.Error, c.Result = tools.CallError, res.Err, tool.WrapValue(r.truncate("Error: "+res.Err))
		default:
			text := r.truncate(res.Text)
			if imgText != "" {
				text = strings.TrimSpace(text + imgText)
			}
			c.Status, c.Result = tools.CallDone, tool.WrapValue(text)
			c.Images, c.ImagesTo = imgs, imgsTo
		}
	})
	r.save()
	tool.ReportValue(r.callAt(si, ci))
}

// runTool runs a tool, giving up when its context ends even if the tool
// doesn't notice.
func runTool(ctx context.Context, t tools.ChatTool, args json.RawMessage) tools.ToolResult {
	ch := make(chan tools.ToolResult, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				log.Printf("chat tools: %s failed: %v", t.Name, p)
				ch <- tools.ToolResult{Err: "the tool failed unexpectedly"}
			}
		}()
		res := t.Run(ctx, args)
		res.Images = keepToolImages(res.Images)
		ch <- res
	}()
	select {
	case res := <-ch:
		return res
	case <-ctx.Done():
		return tools.ToolResult{Err: ctx.Err().Error()}
	}
}

// keepToolImages keeps PNG and JPEG images whose bytes say so.
func keepToolImages(in []tools.ToolImage) []tools.ToolImage {
	var out []tools.ToolImage
	for _, im := range in {
		switch {
		case im.Mime == "image/png" && bytes.HasPrefix(im.Data, []byte("\x89PNG\r\n\x1a\n")):
		case im.Mime == "image/jpeg" && bytes.HasPrefix(im.Data, []byte("\xff\xd8\xff")):
		default:
			continue
		}
		out = append(out, im)
	}
	return out
}

func (r *replyRun) interruptFrom(si, from int, why string) {
	n := len(r.stepAt(si).Calls)
	for ci := from; ci < n; ci++ {
		if store.UnfinishedCall(r.callAt(si, ci).Status) {
			r.update(si, ci, func(c *store.ToolCall) {
				c.Status, c.Asking, c.Error, c.Result = store.CallInterrupted, false, why, "This call didn't finish: "+why+"."
			})
		}
	}
}

// truncate bounds a result sent to the model: 16 KB, or less on a small
// context (a tenth of it, at about 3 bytes a token).
func (r *replyRun) truncate(s string) string {
	limit := webtools.MaxToolResultBytes
	if r.nctx > 0 {
		limit = min(limit, r.nctx*3/10)
	}
	return tools.TruncateResult(s, limit)
}

// mergeReasoningDetails joins a stream's reasoning_details pieces into the
// items they are parts of: pieces with the same index and type are one
// item, whose text fields are the pieces' joined and whose other fields are
// the last ones sent (a signature comes at the end).
func mergeReasoningDetails(parts []json.RawMessage) []map[string]any {
	var out []map[string]any
	at := map[string]int{}
	for _, raw := range parts {
		var m map[string]any
		if json.Unmarshal(raw, &m) != nil || m == nil {
			continue
		}
		key := fmt.Sprint(m["index"], "|", m["type"])
		i, ok := at[key]
		if _, has := m["index"]; !ok || !has {
			at[key] = len(out)
			out = append(out, m)
			continue
		}
		for k, v := range m {
			s, isText := v.(string)
			old, wasText := out[i][k].(string)
			switch {
			case isText && wasText && (k == "text" || k == "summary" || k == "data"):
				out[i][k] = old + s
			case v != nil:
				out[i][k] = v
			}
		}
	}
	return out
}
