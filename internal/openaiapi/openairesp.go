package openaiapi

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// The Responses API on top of llama-server's stateless /v1/responses: the
// manager keeps each response (for previous_response_id, retrieval and
// input_items), conversations, background responses and compaction, and
// sends llama-server the whole history every time.

// respReq is one /v1/responses request on its way to llama-server.
type respReq struct {
	inst       *supervisor.Instance
	forced     *forcedTool
	upstream   map[string]any   // the body llama-server gets
	input      []map[string]any // this request's own input items, with ids
	history    []map[string]any // the items before them
	prevID     string
	convID     string
	store      bool
	background bool
	stream     bool
	echo       map[string]any // fields the response object shows as sent
	id         string         // our own id, for background responses
	kept       bool           // stored (and added to its conversation) already
	sentError  bool           // an error event went to the caller already
	local      *wsLocal       // the WebSocket connection's own responses
	st         *apiStore      // the request's key's stored state; nil without a database
}

// wsLocal keeps a WebSocket connection's recent responses, so
// previous_response_id works on it with store: false too, as at OpenAI.
type wsLocal struct {
	mu    sync.Mutex
	turns map[string][]map[string]any // id -> history + input + output
	order []string
}

const wsLocalMax = 16

func (l *wsLocal) put(id string, items []map[string]any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.turns[id]; !ok {
		l.order = append(l.order, id)
	}
	l.turns[id] = items
	for len(l.order) > wsLocalMax {
		delete(l.turns, l.order[0])
		l.order = l.order[1:]
	}
}

func (l *wsLocal) get(id string) ([]map[string]any, bool) {
	if l == nil {
		return nil, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.turns[id]
	return t, ok
}

func (rq *respReq) patch(r map[string]any) {
	if rq.id != "" {
		r["id"] = rq.id
	}
	for k, v := range rq.echo {
		r[k] = v
	}
	r["model"] = rq.inst.Conf.Name
}

func itemPrefix(typ string) string {
	switch typ {
	case "message":
		return "msg_"
	case "function_call":
		return "fc_"
	case "function_call_output":
		return "fco_"
	case "reasoning":
		return "rs_"
	}
	return "item_"
}

func ToItems(v any) []map[string]any {
	list, _ := v.([]any)
	out := make([]map[string]any, 0, len(list))
	for _, x := range list {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// responseHistory is every item before a turn that continues response id:
// the inputs and outputs of the chain of previous responses, oldest first.
// Only id itself must still exist: a chain goes back as far as its stored
// links do (an older one may have been deleted). Every link read counts as
// used, so a chain in use isn't pruned.
func (s *apiStore) responseHistory(id string) ([]map[string]any, error) {
	var turns [][]map[string]any
	var ids []any
	for seen := map[string]bool{}; id != "" && !seen[id]; {
		seen[id] = true
		in, resp, err := s.GetResponse(id)
		if err != nil {
			if len(turns) == 0 {
				return nil, err
			}
			break
		}
		ids = append(ids, id)
		turns = append(turns, append(in, ToItems(resp["output"])...))
		id, _ = resp["previous_response_id"].(string)
	}
	if len(ids) > 0 {
		_, _ = s.Db.Exec(`UPDATE api_responses SET used_at = ? WHERE key_id = ? AND id IN (?`+strings.Repeat(",?", len(ids)-1)+`)`, append([]any{time.Now().Unix(), s.keyID}, ids...)...)
	}
	var out []map[string]any
	for i := len(turns) - 1; i >= 0; i-- {
		out = append(out, turns[i]...)
	}
	return out, nil
}

const compactionPrefix = "lmc1."

func decodeCompaction(it map[string]any) (string, *apiError) {
	enc, _ := it["encrypted_content"].(string)
	b64, ok := strings.CutPrefix(enc, compactionPrefix)
	if !ok {
		return "", &apiError{status: http.StatusBadRequest, param: "input", msg: "this compaction item wasn't made by AI Hub's /v1/responses/compact"}
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return "", &apiError{status: http.StatusBadRequest, param: "input", msg: "the compaction item is damaged"}
	}
	return string(raw), nil
}

// llamaItems are the item types llama-server's /v1/responses reads.
var llamaItems = map[string]bool{"message": true, "function_call": true, "function_call_output": true, "reasoning": true}

// expandForLlama gives llama-server only what it reads: a compaction item
// becomes the summary it holds, and items of tools that don't run here
// (web search, computer use...) are left out.
func expandForLlama(items []map[string]any) ([]any, *apiError) {
	out := make([]any, 0, len(items))
	for _, it := range items {
		typ, _ := it["type"].(string)
		if typ == "compaction" {
			summary, aerr := decodeCompaction(it)
			if aerr != nil {
				return nil, aerr
			}
			out = append(out, map[string]any{"type": "message", "role": "user",
				"content": []any{map[string]any{"type": "input_text", "text": "Summary of the earlier conversation:\n" + summary}}})
			continue
		}
		if llamaItems[typ] {
			out = append(out, it)
		}
	}
	return out, nil
}

// responsesFormat moves Responses' text.format to the response_format
// llama-server reads.
func responsesFormat(body map[string]any) *apiError {
	t, _ := body["text"].(map[string]any)
	delete(body, "text")
	f, _ := t["format"].(map[string]any)
	switch typ, _ := f["type"].(string); typ {
	case "", "text":
	case "json_object":
		body["response_format"] = map[string]any{"type": "json_object"}
	case "json_schema":
		js := map[string]any{"name": f["name"], "schema": f["schema"]}
		if s, ok := f["strict"]; ok {
			js["strict"] = s
		}
		body["response_format"] = map[string]any{"type": "json_schema", "json_schema": js}
	default:
		return &apiError{status: http.StatusBadRequest, param: "text.format", msg: fmt.Sprintf("text.format type %q isn't supported", typ)}
	}
	return nil
}

// cloudOnlyResponseFields are fields that only mean something at OpenAI.
var cloudOnlyResponseFields = []string{"previous_response_id", "conversation", "store", "background", "include", "truncation",
	"metadata", "service_tier", "safety_identifier", "prompt_cache_key", "prompt_cache_options", "prompt_cache_retention",
	"moderation", "access_programs", "context_management", "image", "max_tool_calls", "user", "stream_id", "personality"}

// forcedItem turns an output message holding the forced function's
// arguments into the function call.
func (rq *respReq) forcedItem(it map[string]any) map[string]any {
	if it == nil || it["type"] != "message" {
		return it
	}
	var args []string
	for _, p := range ToItems(it["content"]) {
		if s, ok := p["text"].(string); ok {
			args = append(args, s)
		}
	}
	status, _ := it["status"].(string)
	if status == "" {
		status = "completed"
	}
	return map[string]any{"type": "function_call", "id": rq.forced.itemID, "call_id": rq.forced.callID, "name": rq.forced.name,
		"arguments": strings.TrimSpace(strings.Join(args, "")), "status": status}
}

// forcedEvent turns a streamed message event into the function call's;
// keep is false for events a function call has no counterpart of.
func (rq *respReq) forcedEvent(name string, data map[string]any) (string, bool) {
	switch name {
	case "response.output_item.added", "response.output_item.done":
		if it, ok := data["item"].(map[string]any); ok {
			data["item"] = rq.forcedItem(it)
		}
	case "response.content_part.added", "response.content_part.done":
		return name, false
	case "response.output_text.delta":
		name = "response.function_call_arguments.delta"
		data["type"], data["item_id"] = name, rq.forced.itemID
		delete(data, "content_index")
		delete(data, "logprobs")
	case "response.output_text.done":
		name = "response.function_call_arguments.done"
		data["type"], data["item_id"], data["arguments"] = name, rq.forced.itemID, strings.TrimSpace(fmt.Sprint(data["text"]))
		data["name"] = rq.forced.name
		delete(data, "text")
		delete(data, "content_index")
		delete(data, "logprobs")
	}
	if r, ok := data["response"].(map[string]any); ok {
		out := ToItems(r["output"])
		conv := make([]any, len(out))
		for i, it := range out {
			conv[i] = rq.forcedItem(it)
		}
		r["output"] = conv
	}
	return name, true
}

// bgJob is a background response being generated.
type bgJob struct {
	cancel  context.CancelFunc
	done    chan struct{}
	deleted atomic.Bool // deleted while running: don't store it again
}

func nilIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

const compactPrompt = `You compact conversations so they can continue in a smaller context. Write a summary of the conversation below for the assistant to continue from: the goals, decisions, facts, names, numbers, code and file paths that matter, what was done, and what is still open. Write only the summary.`

// itemText renders an item for the compaction prompt.
func itemText(it map[string]any) string {
	switch it["type"] {
	case "message":
		role, _ := it["role"].(string)
		var parts []string
		for _, p := range ToItems(it["content"]) {
			if s, ok := p["text"].(string); ok {
				parts = append(parts, s)
			}
		}
		return role + ": " + strings.Join(parts, "\n")
	case "function_call":
		return fmt.Sprintf("assistant called %v(%v)", it["name"], it["arguments"])
	case "function_call_output":
		return fmt.Sprintf("tool result: %v", it["output"])
	case "compaction":
		if s, aerr := decodeCompaction(it); aerr == nil {
			return "summary of what came before: " + s
		}
	}
	return ""
}

// --- conversations -----------------------------------------------------------

// --- stored chat completions -------------------------------------------------

// metadataFilter reads metadata[key]=value query parameters.
func metadataFilter(r *http.Request) map[string]string {
	out := map[string]string{}
	for k, v := range r.URL.Query() {
		if key, ok := strings.CutPrefix(k, "metadata["); ok && strings.HasSuffix(key, "]") && len(v) > 0 {
			out[strings.TrimSuffix(key, "]")] = v[0]
		}
	}
	return out
}

var _ = errors.New
