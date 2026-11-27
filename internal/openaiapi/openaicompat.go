package openaiapi

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// upEvent is one server-sent event: its name (often empty), its data and
// any comment lines (": ping").
type upEvent struct {
	event    string
	data     string
	comments []string
}

// readSSE calls fn for each event in r until EOF or fn fails.
func readUpSSE(r io.Reader, fn func(upEvent) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 64<<20)
	var ev upEvent
	var data []string
	flush := func() error {
		if ev.event == "" && len(data) == 0 && len(ev.comments) == 0 {
			return nil
		}
		ev.data = strings.Join(data, "\n")
		err := fn(ev)
		ev, data = upEvent{}, nil
		return err
	}
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if err := flush(); err != nil {
				return err
			}
		case strings.HasPrefix(line, ":"):
			ev.comments = append(ev.comments, line)
		case strings.HasPrefix(line, "event:"):
			ev.event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	if err := flush(); err != nil {
		return err
	}
	return sc.Err()
}

func writeUpEvent(w io.Writer, ev upEvent) {
	var b strings.Builder
	for _, c := range ev.comments {
		b.WriteString(c + "\n")
	}
	if ev.event != "" {
		b.WriteString("event: " + ev.event + "\n")
	}
	if ev.data != "" || ev.event != "" {
		for _, l := range strings.Split(ev.data, "\n") {
			b.WriteString("data: " + l + "\n")
		}
	}
	b.WriteString("\n")
	_, _ = io.WriteString(w, b.String())
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

func upData(event string, v any) upEvent {
	b, _ := json.Marshal(v)
	return upEvent{event: event, data: string(b)}
}

// openAIError rewrites an upstream error answer into OpenAI's shape:
// llama-server's numeric "code" goes, and its 500/501 "not supported" answers
// (an image to a model without vision...) are the caller's mistake, so 400.
func openAIError(status int, body []byte) *apiError {
	e := &apiError{status: status}
	var raw map[string]any
	if json.Unmarshal(body, &raw) == nil {
		switch v := raw["error"].(type) {
		case map[string]any:
			e.msg, _ = v["message"].(string)
			e.code, _ = v["code"].(string)
			e.param, _ = v["param"].(string)
			if t, _ := v["type"].(string); t == "not_supported_error" {
				e.status = http.StatusBadRequest
			}
		case string:
			e.msg = v
			e.code, _ = raw["code"].(string)
		}
		if e.msg == "" {
			e.msg, _ = raw["message"].(string)
		}
	}
	if e.msg == "" {
		e.msg = strings.TrimSpace(string(body))
	}
	if e.msg == "" {
		e.msg = http.StatusText(status)
	}
	if (status == http.StatusInternalServerError || status == http.StatusNotImplemented) && strings.Contains(strings.ToLower(e.msg), "not support") {
		e.status = http.StatusBadRequest
	}
	return e
}

// relayTx rewrites what llama-server answers: json a whole answer, event
// each streamed event (returning the events to send instead).
type relayTx struct {
	json  func(map[string]any) *apiError
	event func(upEvent) []upEvent
}

// postLlama sends body to path on inst; a failure comes back as an apiError
// in OpenAI's shape.
func postLlama(ctx context.Context, inst *supervisor.Instance, path, contentType string, body []byte) (*http.Response, *apiError) {
	if p := remoteImageProblem(body); p != "" {
		return nil, remoteImageErr(p)
	}
	noteModel(ctx, inst.Conf.Name)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, inst.BaseURL()+path, bytes.NewReader(body))
	if err != nil {
		return nil, apiErrf(http.StatusInternalServerError, "", "%v", err)
	}
	req.Header.Set("Content-Type", contentType)
	wait := inst.UpstreamTimeout()
	resp, err := llm.ClientWithTimeout(wait).Do(req)
	if err != nil {
		var ue *url.Error
		if ctx.Err() == nil && errors.As(err, &ue) && ue.Timeout() {
			return nil, apiErrf(http.StatusGatewayTimeout, "", "%s didn't start answering within %s; for longer non-streamed answers raise --timeout in its extra_args, or use \"stream\": true", inst.Conf.Name, wait)
		}
		return nil, apiErrf(http.StatusBadGateway, "", "proxying to %s: %v", inst.Conf.Name, err)
	}
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		resp.Body.Close()
		return nil, openAIError(resp.StatusCode, b)
	}
	return resp, nil
}

// relayLlama posts body to path on inst and relays the answer, through tx.
// A "stream": true body is relayed event by event as it arrives.
func relayLlama(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance, path string, body []byte, tx relayTx) {
	noteModel(r.Context(), inst.Conf.Name)
	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)
	start := time.Now()
	resp, aerr := postLlama(r.Context(), inst, path, "application/json", body)
	if aerr != nil {
		if r.Context().Err() == nil {
			aerr.write(w)
		}
		return
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); ct != "" {
		w.Header().Set("Content-Type", ct)
	}
	w.Header().Set("X-AI-Hub-Elapsed-Ms", strconv.FormatInt(time.Since(start).Milliseconds(), 10))
	if probe.Stream {
		w.Header().Set("Cache-Control", "no-cache")
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(resp.StatusCode)
		if tx.event == nil {
			flusher, _ := w.(http.Flusher)
			buf := make([]byte, 16*1024)
			for {
				n, rerr := resp.Body.Read(buf)
				if n > 0 {
					if _, werr := w.Write(buf[:n]); werr != nil {
						return
					}
					if flusher != nil {
						flusher.Flush()
					}
				}
				if rerr != nil {
					return
				}
			}
		}
		_ = readUpSSE(resp.Body, func(ev upEvent) error {
			for _, out := range tx.event(ev) {
				writeUpEvent(w, out)
			}
			return r.Context().Err()
		})
		return
	}
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		WriteAPIError(w, http.StatusBadGateway, "", "", "reading llama-server's answer: "+err.Error())
		return
	}
	if tx.json != nil {
		var m map[string]any
		if json.Unmarshal(data, &m) == nil && m != nil {
			if aerr := tx.json(m); aerr != nil {
				aerr.write(w)
				return
			}
			data, _ = json.Marshal(m)
			w.Header().Del("Content-Length")
		}
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}

// readBodyMap reads a /v1 JSON body as a map.
func readBodyMap(w http.ResponseWriter, r *http.Request) (map[string]any, *apiError) {
	b, aerr := readAPIBody(w, r, MaxAPIBody)
	if aerr != nil {
		return nil, aerr
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil || m == nil {
		msg := "We could not parse the JSON body of your request"
		if err != nil {
			msg += ": " + err.Error()
		}
		return nil, apiErrf(http.StatusBadRequest, "", "%s", msg)
	}
	return m, nil
}

// streamShape is kind for a "stream": true body, else "" (holdModel).
func streamShape(body map[string]any, kind string) string {
	if s, _ := body["stream"].(bool); s {
		return kind
	}
	return ""
}

// --- tool choice -------------------------------------------------------------

// toolName is a tool's function name in the chat ({"function": {"name"}}) or
// Responses ({"name"}) shape.
func toolName(t map[string]any) string {
	if f, ok := t["function"].(map[string]any); ok {
		n, _ := f["name"].(string)
		return n
	}
	n, _ := t["name"].(string)
	return n
}

// rewriteToolChoice turns a tool_choice that picks tools (a function by name,
// allowed_tools) into what llama-server takes: "required" or "auto" with only
// those tools. llama-server reads tool_choice as a string only.
func rewriteToolChoice(body map[string]any) *apiError {
	tc, ok := body["tool_choice"].(map[string]any)
	if !ok {
		return nil
	}
	toolList, _ := body["tools"].([]any)
	var keep map[string]bool
	mode := "required"
	switch typ, _ := tc["type"].(string); typ {
	case "function":
		name := toolName(tc)
		if name == "" {
			return &apiError{status: http.StatusBadRequest, param: "tool_choice", msg: "tool_choice names no function"}
		}
		keep = map[string]bool{name: true}
	case "allowed_tools":
		spec := tc
		if inner, ok := tc["allowed_tools"].(map[string]any); ok {
			spec = inner
		}
		if m, _ := spec["mode"].(string); m != "" {
			mode = m
		}
		if mode != "auto" && mode != "required" {
			return &apiError{status: http.StatusBadRequest, param: "tool_choice", msg: "allowed_tools mode must be auto or required"}
		}
		keep = map[string]bool{}
		list, _ := spec["tools"].([]any)
		for _, t := range list {
			if m, ok := t.(map[string]any); ok {
				keep[toolName(m)] = true
			}
		}
	default:
		return &apiError{status: http.StatusBadRequest, param: "tool_choice", msg: fmt.Sprintf("tool_choice type %q isn't supported here: only functions run on this server", typ)}
	}
	var out []any
	for _, t := range toolList {
		if m, ok := t.(map[string]any); ok && keep[toolName(m)] {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		return &apiError{status: http.StatusBadRequest, param: "tool_choice", msg: "tool_choice names a tool that isn't in tools"}
	}
	body["tools"] = out
	body["tool_choice"] = mode
	return nil
}

// forcedTool is the one function a request demands.
type forcedTool struct {
	name   string
	callID string
	itemID string
}

// forceOneTool handles a request that demands one particular function
// (tool_choice naming it, or "required" with one tool). llama-server's
// "required" doesn't stop a model from talking instead, so the model writes
// the function's arguments under its JSON schema (a grammar) and the answer
// is turned into the call. instructions gets the hint (a Responses field);
// without it the hint goes into the messages.
func forceOneTool(body map[string]any, responses bool) *forcedTool {
	toolList, _ := body["tools"].([]any)
	if body["tool_choice"] != "required" || len(toolList) != 1 {
		return nil
	}
	t, _ := toolList[0].(map[string]any)
	fn := t
	if f, ok := t["function"].(map[string]any); ok {
		fn = f
	}
	name, _ := fn["name"].(string)
	if name == "" {
		return nil
	}
	schema, _ := fn["parameters"].(map[string]any)
	if schema == nil {
		schema = map[string]any{"type": "object", "properties": map[string]any{}}
	}
	hint := fmt.Sprintf("Call the function %s: answer with only its arguments, as one JSON object.", name)
	if d, _ := fn["description"].(string); d != "" {
		hint += " The function: " + d
	}
	delete(body, "tools")
	delete(body, "tool_choice")
	delete(body, "parallel_tool_calls")
	body["response_format"] = map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "arguments", "schema": schema, "strict": true}}
	if responses {
		if ins, _ := body["instructions"].(string); ins != "" {
			hint = ins + "\n\n" + hint
		}
		body["instructions"] = hint
	} else {
		msgs, _ := body["messages"].([]any)
		var first map[string]any
		if len(msgs) > 0 {
			first, _ = msgs[0].(map[string]any)
		}
		if c, ok := first["content"].(string); ok && (first["role"] == "system" || first["role"] == "developer") {
			first["content"] = c + "\n\n" + hint
		} else {
			body["messages"] = append([]any{map[string]any{"role": "system", "content": hint}}, msgs...)
		}
	}
	return &forcedTool{name: name, callID: "call_" + randHex(12), itemID: "fc_" + randHex(12)}
}

// asToolCall turns a chat message holding the forced function's arguments
// into the tool call.
func (ft *forcedTool) asToolCall(choice map[string]any) {
	msg, _ := choice["message"].(map[string]any)
	if msg == nil {
		return
	}
	args, _ := msg["content"].(string)
	msg["tool_calls"] = []any{map[string]any{"id": ft.callID, "type": "function", "function": map[string]any{"name": ft.name, "arguments": strings.TrimSpace(args)}}}
	msg["content"] = nil
	if choice["finish_reason"] == "stop" {
		choice["finish_reason"] = "tool_calls"
	}
}

// --- files -------------------------------------------------------------------

// decodeFileData reads a file sent inline: a data: URL or bare base64.
func decodeFileData(s string) ([]byte, error) {
	if rest, ok := strings.CutPrefix(s, "data:"); ok {
		_, b64, found := strings.Cut(rest, ",")
		if !found {
			return nil, errors.New("malformed data URL")
		}
		s = b64
	}
	return base64.StdEncoding.DecodeString(strings.TrimSpace(s))
}

// --- chat completions --------------------------------------------------------

// chatTx is what a chat request needs done to its answer.
type chatTx struct {
	forced   *forcedTool
	legacy   bool      // sent functions: answer function_call
	audio    *audioOut // modalities: ["audio"]
	store    bool
	metadata map[string]any
	messages []any // as sent, for a stored completion
}

func CloneJSON[T any](v T) T {
	var out T
	b, _ := json.Marshal(v)
	_ = json.Unmarshal(b, &out)
	return out
}

// toFunctionCall turns a message's (or delta's) tool calls into the old
// function_call.
func toFunctionCall(msg map[string]any) {
	calls, _ := msg["tool_calls"].([]any)
	delete(msg, "tool_calls")
	if len(calls) == 0 {
		return
	}
	c, _ := calls[0].(map[string]any)
	if f, ok := c["function"].(map[string]any); ok {
		fc := map[string]any{}
		if n, ok := f["name"].(string); ok && n != "" {
			fc["name"] = n
		}
		if a, ok := f["arguments"].(string); ok {
			fc["arguments"] = a
		}
		msg["function_call"] = fc
	}
}

func ChatMessage(c map[string]any) map[string]any {
	choices, _ := c["choices"].([]any)
	if len(choices) == 0 {
		return map[string]any{}
	}
	ch, _ := choices[0].(map[string]any)
	m, _ := ch["message"].(map[string]any)
	if m == nil {
		return map[string]any{}
	}
	return m
}

// chatAccumulator rebuilds a chat.completion from its streamed chunks.
type chatAccumulator struct {
	head    map[string]any
	choices map[int]map[string]any
	order   []int
	usage   any
}

func (a *chatAccumulator) add(chunk map[string]any) {
	if a.head == nil {
		a.head = map[string]any{"id": chunk["id"], "created": chunk["created"], "model": chunk["model"], "system_fingerprint": chunk["system_fingerprint"]}
		a.choices = map[int]map[string]any{}
	}
	if u, ok := chunk["usage"]; ok && u != nil {
		a.usage = u
	}
	choices, _ := chunk["choices"].([]any)
	for _, ch := range choices {
		c, _ := ch.(map[string]any)
		idx := 0
		if f, ok := c["index"].(float64); ok {
			idx = int(f)
		}
		cur, ok := a.choices[idx]
		if !ok {
			cur = map[string]any{"index": idx, "message": map[string]any{"role": "assistant", "content": ""}, "finish_reason": nil, "logprobs": nil}
			a.choices[idx] = cur
			a.order = append(a.order, idx)
		}
		msg := cur["message"].(map[string]any)
		if d, ok := c["delta"].(map[string]any); ok {
			for _, k := range []string{"content", "reasoning_content", "refusal"} {
				if s, ok := d[k].(string); ok {
					prev, _ := msg[k].(string)
					msg[k] = prev + s
				}
			}
			if tcs, ok := d["tool_calls"].([]any); ok {
				calls, _ := msg["tool_calls"].([]any)
				for _, t := range tcs {
					tc, _ := t.(map[string]any)
					ti := 0
					if f, ok := tc["index"].(float64); ok {
						ti = int(f)
					}
					for len(calls) <= ti {
						calls = append(calls, map[string]any{"type": "function", "function": map[string]any{"name": "", "arguments": ""}})
					}
					call := calls[ti].(map[string]any)
					if id, ok := tc["id"].(string); ok {
						call["id"] = id
					}
					if f, ok := tc["function"].(map[string]any); ok {
						fn := call["function"].(map[string]any)
						if n, ok := f["name"].(string); ok {
							fn["name"] = fn["name"].(string) + n
						}
						if s, ok := f["arguments"].(string); ok {
							fn["arguments"] = fn["arguments"].(string) + s
						}
					}
				}
				msg["tool_calls"] = calls
			}
		}
		if fr, ok := c["finish_reason"]; ok && fr != nil {
			cur["finish_reason"] = fr
		}
	}
}

func (a *chatAccumulator) completion() map[string]any {
	out := map[string]any{"object": "chat.completion", "choices": []any{}}
	for k, v := range a.head {
		out[k] = v
	}
	var choices []any
	for _, idx := range a.order {
		choices = append(choices, a.choices[idx])
	}
	if choices != nil {
		out["choices"] = choices
	}
	if a.usage != nil {
		out["usage"] = a.usage
	}
	return out
}

// --- completions -------------------------------------------------------------

// promptTexts is the completion request's prompt(s) as text; token prompts are
// turned back into text by llama-server.
func promptTexts(ctx context.Context, inst *supervisor.Instance, p any) ([]string, *apiError) {
	detok := func(tokens []any) (string, *apiError) {
		b, _ := json.Marshal(map[string]any{"tokens": tokens})
		resp, aerr := postLlama(ctx, inst, "/detokenize", "application/json", b)
		if aerr != nil {
			return "", aerr
		}
		defer resp.Body.Close()
		var out struct {
			Content string `json:"content"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return out.Content, nil
	}
	switch v := p.(type) {
	case string:
		return []string{v}, nil
	case []any:
		if len(v) > 0 {
			if _, isNum := v[0].(float64); isNum {
				s, aerr := detok(v)
				return []string{s}, aerr
			}
		}
		var out []string
		for _, x := range v {
			switch y := x.(type) {
			case string:
				out = append(out, y)
			case []any:
				s, aerr := detok(y)
				if aerr != nil {
					return nil, aerr
				}
				out = append(out, s)
			}
		}
		return out, nil
	}
	return []string{""}, nil
}

// --- embeddings --------------------------------------------------------------

// shorten keeps the first n numbers of an embedding and scales it back to
// length 1, as OpenAI's dimensions does.
func shorten(v []float64, n int) []float64 {
	v = v[:n]
	var sum float64
	for _, x := range v {
		sum += x * x
	}
	if norm := math.Sqrt(sum); norm > 0 {
		for i := range v {
			v[i] /= norm
		}
	}
	return v
}
