package docs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// Retrieval mode sends each user message with the passages found for it and
// sends them again, as they were, on every later turn, so the prompt cache
// keeps the conversation. A long chat would outgrow the model's context
// that way (seen with a real model: at 8k the fourth message failed, at 16k
// the sixth). So when a reply's conversation would no longer fit, the
// oldest messages' passages are replaced by a short stub that names their
// sources and numbers (msgDocs.Stub), oldest first, down to fitTarget of the
// room in one step: the prompt changes only at those moments, not with
// every message, and what the cache holds before the first changed message
// stays good. A stub is stored with its message and never taken back, so a
// regenerate or a restart sends the same. The passages themselves stay
// stored: the replies' citations and the source viewer keep working.
//
// The query plan's prompt is the reply's prefix, so it is fitted by the same
// function before it is sent (with room kept for the passages the search
// will add), and the reply's whole prompt again once the passages are known.

const (
	// fitTarget is the share of the room a conversation is cut to when it
	// no longer fits.
	fitTargetPct = 60
	// fitQuickPct: a conversation whose estimate is under this share of the
	// room isn't counted with the model's tokenizer (the estimate errs high
	// on prose and at most ~30% low on code).
	fitQuickPct = 70
	// fitMsgTokens is what the chat template adds around each message;
	// fitToolsTokens the template's text around tool definitions.
	fitMsgTokens   = 8
	fitToolsTokens = 200
	// fitImageTokens is what an image counts (vision models take a few
	// hundred to a few thousand tokens per image).
	fitImageTokens = 1024
	// FitPassageTags is room for the passages block's own lines and tags,
	// on top of passageBudget.
	FitPassageTags = 300
)

// ReplyReserve is what a reply keeps free for its answer: an eighth of the
// context (256 to 4,096 tokens), or the chat's reply limit when smaller.
func ReplyReserve(nctx int, opts map[string]any) int {
	r := min(max(nctx/8, 256), 4096)
	if v, ok := opts["max_tokens"].(int); ok && v > 0 && v < r {
		r = max(v, 256)
	}
	return r
}

// PassageFit is one conversation to fit: Turns are the earlier turns and,
// last, the message being answered (its passages only if Turns carries
// them); Extra is room still to come, the passages of a message not yet
// searched.
type PassageFit struct {
	Inst   *supervisor.Instance
	NCtx   int
	Reply  int
	System string
	Tools  []map[string]any
	Turns  []store.HistoryTurn
	Extra  int
	Vision bool
}

// FitPassages leaves out the oldest earlier messages' passages while the
// conversation doesn't fit; it returns how many it left out now. The latest
// earlier message with passages keeps them until nothing else will do: a
// follow-up most likely needs them (and a message the query plan says needs
// no search cites them).
func (d *DocService) FitPassages(ctx context.Context, f PassageFit) int {
	if d == nil || f.NCtx <= 0 || len(f.Turns) < 2 {
		return 0
	}
	var cands []int
	for i, h := range f.Turns[:len(f.Turns)-1] {
		if droppable(h.Docs) {
			cands = append(cands, i)
		}
	}
	if len(cands) == 0 {
		return 0
	}
	limit := f.NCtx - f.Reply
	msgs := llm.PromptMessages(f.Turns, f.System, f.Vision)
	toolList := ""
	if len(f.Tools) > 0 {
		b, _ := json.Marshal(f.Tools)
		toolList = string(b)
	}
	quick := func(s string) int { return rag.EstimateTokens(s) }
	if f.Extra+conversationTokens(msgs, toolList, quick) <= limit*fitQuickPct/100 {
		return 0
	}
	count := func(s string) int { return d.countTokens(ctx, f.Inst, s) }
	need := f.Extra + conversationTokens(msgs, toolList, count)
	if need <= limit {
		return 0
	}
	target := limit * fitTargetPct / 100
	n := 0
	drop := func(i int) {
		md := f.Turns[i].Docs
		before := count(md.Sent())
		md.Stub = passageStub(md)
		need -= before - count(md.Stub)
		n++
		if err := d.Store.SetMessageDocs(f.Turns[i].MessageID, md); err != nil {
			log.Printf("docs: saving the stub of message %s: %v", f.Turns[i].MessageID, err)
		}
	}
	latest := cands[len(cands)-1]
	for _, i := range cands[:len(cands)-1] {
		if need <= target {
			break
		}
		drop(i)
	}
	if need > limit {
		drop(latest)
	}
	return n
}

// droppable: an earlier message whose passages are still sent in full.
func droppable(md *store.MsgDocs) bool {
	return md != nil && md.Stub == "" && !md.NoSearch && len(md.Given) > 0
}

// Stubbed counts the earlier messages whose passages were left out.
func Stubbed(hist []store.HistoryTurn) int {
	n := 0
	for _, h := range hist {
		if h.Docs != nil && h.Docs.Stub != "" {
			n++
		}
	}
	return n
}

// conversationTokens counts a prompt: each message's text and its
// template's tokens, images at fitImageTokens, and the tool definitions.
func conversationTokens(msgs []map[string]any, toolList string, count func(string) int) int {
	n := 0
	if toolList != "" {
		n += count(toolList) + fitToolsTokens
	}
	for _, m := range msgs {
		n += fitMsgTokens
		switch c := m["content"].(type) {
		case string:
			n += count(c)
		case []llm.ContentPart:
			for _, p := range c {
				if p.Type == "text" {
					n += count(p.Text)
				} else {
					n += fitImageTokens
				}
			}
		}
		if calls, ok := m["tool_calls"]; ok {
			b, _ := json.Marshal(calls)
			n += count(string(b))
		}
		if r, ok := m["reasoning_content"].(string); ok {
			n += count(r)
		}
	}
	return n
}

// countTokens counts text with the model's tokenizer, each text once per
// model (the conversation's turns are counted again on every reply); the
// estimate when it can't.
func (d *DocService) countTokens(ctx context.Context, inst *supervisor.Instance, s string) int {
	if len(s) < 64 || inst == nil {
		return rag.EstimateTokens(s)
	}
	h := sha256.Sum256([]byte(s))
	key := "text|" + hex.EncodeToString(h[:12]) + "|" + inst.Conf.Name + "|" + inst.Conf.Model
	if n, ok := d.tokens.get(key); ok {
		return n
	}
	n, err := tokenizeCount(ctx, inst, s)
	if err != nil {
		return rag.EstimateTokens(s)
	}
	d.tokens.put(key, n)
	return n
}

// maxStubNames is how many sources a stub names.
const maxStubNames = 4

// passageStub is what a message's passages become once left out: which
// passages, from which sources. Their numbers stay theirs: the reply
// to that message cited them, and its citations still open them.
func passageStub(md *store.MsgDocs) string {
	lo, hi := 0, 0
	var names []string
	seen := map[string]bool{}
	for _, g := range md.Given {
		if lo == 0 || g.N < lo {
			lo = g.N
		}
		hi = max(hi, g.N)
		if !seen[g.ID] {
			seen[g.ID] = true
			names = append(names, g.Name)
		}
	}
	quoted := make([]string, 0, maxStubNames)
	for _, n := range names[:min(len(names), maxStubNames)] {
		quoted = append(quoted, `"`+rag.EscapeUntrusted(textx.CutRunes(textx.OneLine(n), 80))+`"`)
	}
	from := strings.Join(quoted, ", ")
	if more := len(names) - len(quoted); more > 0 {
		from += fmt.Sprintf(" and %d more", more)
	}
	nums := fmt.Sprintf("[%d]", lo)
	if hi > lo {
		nums = fmt.Sprintf("[%d]–[%d]", lo, hi)
	}
	return fmt.Sprintf("(Passages %s from %s came with this message. They were left out here to keep the conversation within the model's context.)", nums, from)
}
