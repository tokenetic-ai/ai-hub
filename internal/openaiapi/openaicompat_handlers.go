package openaiapi

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

func (ws *V1API) bodyInstance(ctx context.Context, body map[string]any) (*supervisor.Instance, *apiError) {
	name, _ := body["model"].(string)
	return ws.llamaInstance(ctx, name)
}

// fileText reads an attached file as text for the model: plain text as is,
// anything else (PDF, Word...) through Tika when it is on.
func (ws *V1API) fileText(ctx context.Context, data []byte, name string) (string, *apiError) {
	if len(data) > docs.MaxDocBytes {
		return "", apiErrf(http.StatusRequestEntityTooLarge, "request_too_large", "%s is over %d MB", name, docs.MaxDocBytes>>20)
	}
	mime := http.DetectContentType(data)
	var text string
	switch {
	case strings.HasPrefix(mime, "text/") && utf8.Valid(data):
		text = string(data)
	case ws.Tika != nil:
		ex, err := ws.Tika.Extract(ctx, data, name, mime)
		if err != nil {
			return "", apiErrf(http.StatusBadRequest, "", "couldn't read %s: %v", name, err)
		}
		text = ex.Text
	default:
		return "", apiErrf(http.StatusBadRequest, "", "%s (%s) can only be read with Apache Tika, which is off: an admin turns it on in Settings, Add-ons, Apache Tika (plain-text files work without it)", name, mime)
	}
	if len(text) > tika.MaxDocTextBytes {
		cut := tika.MaxDocTextBytes
		for cut > 0 && !utf8.RuneStart(text[cut]) {
			cut--
		}
		text = text[:cut]
	}
	if name == "" {
		name = "file"
	}
	return "Attached file " + name + ":\n" + llm.Fence(text), nil
}

// filePart turns a file content part (chat "file", Responses "input_file")
// into its text.
func (ws *V1API) filePart(ctx context.Context, f map[string]any) (string, *apiError) {
	if id, _ := f["file_id"].(string); id != "" {
		return "", apiErrf(http.StatusBadRequest, "", "file_id %s needs OpenAI's Files API, which AI Hub doesn't offer; send the file inline in file_data", id)
	}
	if u, _ := f["file_url"].(string); u != "" {
		return "", apiErrf(http.StatusBadRequest, "", "AI Hub doesn't fetch file_url; send the file inline in file_data")
	}
	raw, _ := f["file_data"].(string)
	name, _ := f["filename"].(string)
	if raw == "" {
		return "", apiErrf(http.StatusBadRequest, "", "a file part needs file_data")
	}
	data, err := decodeFileData(raw)
	if err != nil {
		return "", apiErrf(http.StatusBadRequest, "", "file_data of %s isn't base64: %v", name, err)
	}
	return ws.fileText(ctx, data, name)
}

// prepareChat rewrites a chat request into what llama-server takes.
func (ws *V1API) prepareChat(ctx context.Context, body map[string]any) (chatTx, *apiError) {
	var tx chatTx
	msgs, _ := body["messages"].([]any)
	tx.messages = CloneJSON(msgs)
	if fs, ok := body["functions"].([]any); ok {
		tx.legacy = true
		var toolList []any
		for _, f := range fs {
			toolList = append(toolList, map[string]any{"type": "function", "function": f})
		}
		body["tools"] = toolList
		switch fc := body["function_call"].(type) {
		case string:
			body["tool_choice"] = fc
		case map[string]any:
			body["tool_choice"] = map[string]any{"type": "function", "function": map[string]any{"name": fc["name"]}}
		}
		delete(body, "functions")
		delete(body, "function_call")
	}
	if err := rewriteToolChoice(body); err != nil {
		return tx, err
	}
	tx.forced = forceOneTool(body, false)
	// Old-style turns: an assistant's function_call and a "function" message
	// with its result become a tool call and a tool message.
	lastCall := map[string]string{}
	for i, m := range msgs {
		msg, ok := m.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if fc, ok := msg["function_call"].(map[string]any); ok && role == "assistant" {
			id := fmt.Sprintf("call_legacy_%d", i)
			name, _ := fc["name"].(string)
			lastCall[name] = id
			msg["tool_calls"] = []any{map[string]any{"id": id, "type": "function", "function": fc}}
			delete(msg, "function_call")
		}
		if role == "function" {
			name, _ := msg["name"].(string)
			msg["role"] = "tool"
			msg["tool_call_id"] = lastCall[name]
			delete(msg, "name")
		}
		if a, ok := msg["audio"].(map[string]any); ok && role == "assistant" {
			id, _ := a["id"].(string)
			if msg["content"] == nil {
				msg["content"] = ws.AudioTranscript(id)
			}
			delete(msg, "audio")
		}
		parts, ok := msg["content"].([]any)
		if !ok {
			continue
		}
		for j, p := range parts {
			part, _ := p.(map[string]any)
			if part == nil || part["type"] != "file" {
				continue
			}
			f, _ := part["file"].(map[string]any)
			text, aerr := ws.filePart(ctx, f)
			if aerr != nil {
				return tx, aerr
			}
			parts[j] = map[string]any{"type": "text", "text": text}
		}
	}
	if mods, ok := body["modalities"].([]any); ok {
		for _, m := range mods {
			if m == "audio" {
				ao, aerr := parseAudioOut(body["audio"])
				if aerr != nil {
					return tx, aerr
				}
				if ws.Speech == nil {
					return tx, apiErrf(http.StatusBadRequest, "", "spoken replies need a voice model: an admin turns one on in Settings, Add-ons, Read aloud")
				}
				if _, ok := ws.firstVoice(ctx); !ok {
					return tx, &apiError{status: http.StatusBadRequest, param: "modalities", msg: "spoken replies need a voice model, and this API key may use none"}
				}
				if f := chatAudioFormats[ao.format]; f != "wav" && f != "pcm" && FfmpegPath() == "" {
					return tx, &apiError{status: http.StatusBadRequest, param: "audio.format", msg: fmt.Sprintf("%s audio needs ffmpeg on the server; ask for wav or pcm16, or install ffmpeg", ao.format)}
				}
				tx.audio = ao
			}
		}
	}
	delete(body, "modalities")
	delete(body, "audio")
	if s, _ := body["store"].(bool); s {
		tx.store = true
	}
	tx.metadata, _ = body["metadata"].(map[string]any)
	return tx, nil
}

func (ws *V1API) handleV1Chat(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		ws.handleStoredChatList(w, r)
		return
	}
	if !allowMethods(w, r, http.MethodPost, http.MethodGet) {
		return
	}
	body, aerr := readBodyMap(w, r)
	if aerr != nil {
		aerr.write(w)
		return
	}
	inst, aerr := ws.bodyInstance(r.Context(), body)
	if aerr != nil {
		aerr.write(w)
		return
	}
	tx, aerr := ws.prepareChat(r.Context(), body)
	if aerr != nil {
		aerr.write(w)
		return
	}
	release, aerr := ws.holdModel(w, r, inst, streamShape(body, sseChat))
	if aerr != nil {
		aerr.write(w)
		return
	}
	defer release()
	data, _ := json.Marshal(body)
	finish := func(c map[string]any) *apiError {
		if tx.audio != nil {
			if aerr := ws.addChatAudio(r.Context(), c, tx.audio); aerr != nil {
				return aerr
			}
		}
		if tx.store {
			ws.storeChat(r.Context(), c, tx)
		}
		return nil
	}
	rt := relayTx{json: func(c map[string]any) *apiError {
		if tx.forced != nil {
			for _, ch := range ToItems(c["choices"]) {
				tx.forced.asToolCall(ch)
			}
		}
		if tx.legacy {
			choices, _ := c["choices"].([]any)
			for _, ch := range choices {
				choice, _ := ch.(map[string]any)
				if msg, ok := choice["message"].(map[string]any); ok {
					toFunctionCall(msg)
				}
				if choice["finish_reason"] == "tool_calls" {
					choice["finish_reason"] = "function_call"
				}
			}
		}
		return finish(c)
	}}
	if tx.forced != nil || tx.legacy || tx.audio != nil || tx.store {
		acc := &chatAccumulator{}
		started := map[float64]bool{}
		rt.event = func(ev upEvent) []upEvent {
			if ev.data == "[DONE]" {
				var out []upEvent
				final := acc.completion()
				if tx.audio != nil {
					if aerr := ws.addChatAudio(r.Context(), final, tx.audio); aerr == nil {
						if a, ok := ChatMessage(final)["audio"].(map[string]any); ok {
							// The transcript went out piece by piece already.
							a = map[string]any{"id": a["id"], "data": a["data"], "expires_at": a["expires_at"]}
							out = append(out, upData("", map[string]any{"id": final["id"], "object": "chat.completion.chunk", "created": final["created"], "model": final["model"],
								"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"audio": a}, "finish_reason": nil}}}))
						}
					}
				}
				if tx.store {
					ws.storeChat(r.Context(), final, tx)
				}
				return append(out, ev)
			}
			var chunk map[string]any
			if json.Unmarshal([]byte(ev.data), &chunk) != nil {
				return []upEvent{ev}
			}
			if ft := tx.forced; ft != nil {
				for _, choice := range ToItems(chunk["choices"]) {
					idx, _ := choice["index"].(float64)
					delta, _ := choice["delta"].(map[string]any)
					if delta != nil {
						text, _ := delta["content"].(string)
						delete(delta, "content")
						call := map[string]any{"index": 0, "function": map[string]any{"arguments": text}}
						if !started[idx] {
							started[idx] = true
							call["id"], call["type"] = ft.callID, "function"
							call["function"].(map[string]any)["name"] = ft.name
						}
						if text != "" || call["id"] != nil {
							delta["tool_calls"] = []any{call}
						}
					}
					if choice["finish_reason"] == "stop" {
						choice["finish_reason"] = "tool_calls"
					}
				}
			}
			acc.add(chunk)
			choices, _ := chunk["choices"].([]any)
			for _, ch := range choices {
				choice, _ := ch.(map[string]any)
				delta, _ := choice["delta"].(map[string]any)
				if delta != nil && tx.legacy {
					toFunctionCall(delta)
				}
				if tx.legacy && choice["finish_reason"] == "tool_calls" {
					choice["finish_reason"] = "function_call"
				}
				if delta != nil && tx.audio != nil {
					if text, ok := delta["content"].(string); ok && text != "" {
						delta["audio"] = map[string]any{"transcript": text}
						delete(delta, "content")
					}
				}
			}
			out, _ := json.Marshal(chunk)
			ev.data = string(out)
			return []upEvent{ev}
		}
	}
	relayLlama(w, r, inst, "/v1/chat/completions", data, rt)
}

func (ws *V1API) handleV1Completions(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	body, aerr := readBodyMap(w, r)
	if aerr != nil {
		aerr.write(w)
		return
	}
	inst, aerr := ws.bodyInstance(r.Context(), body)
	if aerr != nil {
		aerr.write(w)
		return
	}
	release, aerr := ws.holdModel(w, r, inst, streamShape(body, sseChat))
	if aerr != nil {
		aerr.write(w)
		return
	}
	defer release()
	// best_of picks the best of several server-side; llama-server has no
	// such thing (and newer builds refuse it), so the one answer is the best.
	delete(body, "best_of")
	echo, _ := body["echo"].(bool)
	delete(body, "echo")
	var prompts []string
	if echo {
		if prompts, aerr = promptTexts(r.Context(), inst, body["prompt"]); aerr != nil {
			aerr.write(w)
			return
		}
	}
	n := 1
	if f, ok := body["n"].(float64); ok && f > 1 {
		n = int(f)
	}
	promptFor := func(idx int) string {
		if len(prompts) == 0 {
			return ""
		}
		return prompts[min(idx/n, len(prompts)-1)]
	}
	if suffix, _ := body["suffix"].(string); suffix != "" {
		ws.completionInfill(w, r, inst, body, suffix, echo, prompts)
		return
	}
	delete(body, "suffix")
	data, _ := json.Marshal(body)
	var tx relayTx
	if echo {
		tx.json = func(c map[string]any) *apiError {
			choices, _ := c["choices"].([]any)
			for _, ch := range choices {
				choice, _ := ch.(map[string]any)
				idx, _ := choice["index"].(float64)
				text, _ := choice["text"].(string)
				choice["text"] = promptFor(int(idx)) + text
			}
			return nil
		}
		seen := map[int]bool{}
		tx.event = func(ev upEvent) []upEvent {
			var chunk map[string]any
			if ev.data == "[DONE]" || json.Unmarshal([]byte(ev.data), &chunk) != nil {
				return []upEvent{ev}
			}
			choices, _ := chunk["choices"].([]any)
			for _, ch := range choices {
				choice, _ := ch.(map[string]any)
				f, _ := choice["index"].(float64)
				if idx := int(f); !seen[idx] {
					seen[idx] = true
					text, _ := choice["text"].(string)
					choice["text"] = promptFor(idx) + text
				}
			}
			out, _ := json.Marshal(chunk)
			ev.data = string(out)
			return []upEvent{ev}
		}
	}
	relayLlama(w, r, inst, "/v1/completions", data, tx)
}

// completionInfill answers a completion with a suffix by llama-server's
// fill-in-the-middle (/infill): the prompt is the code before, suffix after.
func (ws *V1API) completionInfill(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance, body map[string]any, suffix string, echo bool, prompts []string) {
	ps, aerr := promptTexts(r.Context(), inst, body["prompt"])
	if aerr != nil {
		aerr.write(w)
		return
	}
	if len(ps) != 1 {
		WriteAPIError(w, http.StatusBadRequest, "", "prompt", "a completion with a suffix takes one prompt")
		return
	}
	if f, ok := body["n"].(float64); ok && f > 1 {
		WriteAPIError(w, http.StatusBadRequest, "", "n", "a completion with a suffix makes one choice (n = 1)")
		return
	}
	stream, _ := body["stream"].(bool)
	req := map[string]any{"input_prefix": ps[0], "input_suffix": suffix, "n_predict": 16, "stream": stream, "cache_prompt": true}
	if v, ok := body["max_tokens"]; ok && v != nil {
		req["n_predict"] = v
	}
	for _, k := range []string{"temperature", "top_p", "stop", "seed", "presence_penalty", "frequency_penalty", "logit_bias"} {
		if v, ok := body[k]; ok && v != nil {
			req[k] = v
		}
	}
	data, _ := json.Marshal(req)
	resp, aerr := postLlama(r.Context(), inst, "/infill", "application/json", data)
	if aerr != nil {
		if r.Context().Err() == nil {
			aerr.write(w)
		}
		return
	}
	defer resp.Body.Close()
	id, created := "cmpl-"+randHex(12), time.Now().Unix()
	prefix := ""
	if echo {
		prefix = ps[0]
	}
	finishReason := func(m map[string]any) any {
		switch m["stop_type"] {
		case "limit":
			return "length"
		case nil, "none":
			return nil
		}
		return "stop"
	}
	usage := func(m map[string]any) map[string]any {
		p, _ := m["tokens_evaluated"].(float64)
		c, _ := m["tokens_predicted"].(float64)
		return map[string]any{"prompt_tokens": int(p), "completion_tokens": int(c), "total_tokens": int(p + c)}
	}
	chunk := func(text string, fr any) map[string]any {
		return map[string]any{"id": id, "object": "text_completion", "created": created, "model": inst.Conf.Name,
			"choices": []any{map[string]any{"text": text, "index": 0, "logprobs": nil, "finish_reason": fr}}}
	}
	if !stream {
		var m map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
			WriteAPIError(w, http.StatusBadGateway, "", "", inst.Conf.Name+" sent an answer AI Hub can't read")
			return
		}
		content, _ := m["content"].(string)
		out := chunk(prefix+content, finishReason(m))
		out["usage"] = usage(m)
		httpx.WriteJSON(w, http.StatusOK, out)
		return
	}
	includeUsage := false
	if so, ok := body["stream_options"].(map[string]any); ok {
		includeUsage, _ = so["include_usage"].(bool)
	}
	startSSE(w)
	if prefix != "" {
		writeUpEvent(w, upData("", chunk(prefix, nil)))
	}
	_ = readUpSSE(resp.Body, func(ev upEvent) error {
		var m map[string]any
		if json.Unmarshal([]byte(ev.data), &m) != nil {
			return nil
		}
		content, _ := m["content"].(string)
		stop, _ := m["stop"].(bool)
		var fr any
		if stop {
			fr = finishReason(m)
			if fr == nil {
				fr = "stop"
			}
		}
		if content != "" || stop {
			writeUpEvent(w, upData("", chunk(content, fr)))
		}
		if stop && includeUsage {
			u := chunk("", nil)
			u["choices"] = []any{}
			u["usage"] = usage(m)
			writeUpEvent(w, upData("", u))
		}
		return r.Context().Err()
	})
	writeUpEvent(w, upEvent{data: "[DONE]"})
}

func (ws *V1API) handleV1Embeddings(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	body, aerr := readBodyMap(w, r)
	if aerr != nil {
		aerr.write(w)
		return
	}
	inst, aerr := ws.bodyInstance(r.Context(), body)
	if aerr != nil {
		aerr.write(w)
		return
	}
	dims := 0
	if v, ok := body["dimensions"]; ok && v != nil {
		f, ok := v.(float64)
		if !ok || f < 1 || f != math.Trunc(f) {
			WriteAPIError(w, http.StatusBadRequest, "", "dimensions", "dimensions must be a positive whole number")
			return
		}
		dims = int(f)
	}
	delete(body, "dimensions")
	release, aerr := ws.holdModel(w, r, inst, "")
	if aerr != nil {
		aerr.write(w)
		return
	}
	defer release()
	data, _ := json.Marshal(body)
	var tx relayTx
	if dims > 0 {
		tx.json = func(m map[string]any) *apiError {
			items, _ := m["data"].([]any)
			for _, it := range items {
				e, _ := it.(map[string]any)
				switch v := e["embedding"].(type) {
				case []any:
					if dims > len(v) {
						return &apiError{status: http.StatusBadRequest, param: "dimensions", msg: fmt.Sprintf("dimensions must be at most %d for %s", len(v), inst.Conf.Name)}
					}
					fs := make([]float64, len(v))
					for i, x := range v {
						fs[i], _ = x.(float64)
					}
					e["embedding"] = shorten(fs, dims)
				case string:
					raw, err := base64.StdEncoding.DecodeString(v)
					if err != nil || len(raw)%4 != 0 {
						return apiErrf(http.StatusBadGateway, "", "%s sent an embedding AI Hub can't read", inst.Conf.Name)
					}
					if dims > len(raw)/4 {
						return &apiError{status: http.StatusBadRequest, param: "dimensions", msg: fmt.Sprintf("dimensions must be at most %d for %s", len(raw)/4, inst.Conf.Name)}
					}
					fs := make([]float64, len(raw)/4)
					for i := range fs {
						fs[i] = float64(math.Float32frombits(binary.LittleEndian.Uint32(raw[4*i:])))
					}
					out := make([]byte, 4*dims)
					for i, x := range shorten(fs, dims) {
						binary.LittleEndian.PutUint32(out[4*i:], math.Float32bits(float32(x)))
					}
					e["embedding"] = base64.StdEncoding.EncodeToString(out)
				}
			}
			return nil
		}
	}
	relayLlama(w, r, inst, "/v1/embeddings", data, tx)
}
