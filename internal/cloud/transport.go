package cloud

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

const (
	userAgent    = "ai-hub"
	chatRoute    = "/v1/chat/completions"
	maxRetryWait = 5 * time.Second
	retries      = 2
)

// keep are the request keys a cloud gets. What only llama-server knows
// (cache_prompt, chat_template_kwargs, min_p, top_k, repeat_penalty…) is
// left out.
var keep = map[string]bool{
	"messages": true, "stream": true, "temperature": true, "top_p": true, "seed": true, "max_tokens": true, "stop": true,
	"tools": true, "tool_choice": true, "parallel_tool_calls": true, "response_format": true,
}

// transport is the HTTP side of one reply on a cloud model. The reply path
// sends it what it would send llama-server; it turns the body into the
// cloud's form, adds the key, checks the budget before and counts the
// tokens after, bounds the requests in flight, and turns the cloud's
// errors into fixed sentences in llama-server's error form (a user never
// reads the cloud's own words).
type transport struct {
	s     *Service
	who   Who
	model Model
}

func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.Path != chatRoute {
		return nil, fmt.Errorf("cloud models only take chat requests, not %s", req.URL.Path)
	}
	var in map[string]any
	raw, err := io.ReadAll(req.Body)
	req.Body.Close()
	if err != nil || json.Unmarshal(raw, &in) != nil {
		return nil, errors.New("cloud: unreadable request")
	}
	t.s.mu.Lock()
	key := t.s.key
	t.s.mu.Unlock()
	if key == "" {
		return failed(req, http.StatusConflict, ErrNotConnected.Error(), ""), nil
	}
	left, limited, err := t.s.Left(t.who)
	if err != nil {
		var be *BudgetError
		if errors.As(err, &be) {
			return failed(req, http.StatusTooManyRequests, be.Msg, ""), nil
		}
		return nil, err
	}
	body, _ := json.Marshal(t.dialect(in, left, limited))

	select {
	case t.s.sem <- struct{}{}:
	case <-req.Context().Done():
		return nil, req.Context().Err()
	}
	release := func() { <-t.s.sem }

	var resp *http.Response
	for try := 0; ; try++ {
		out, err := http.NewRequestWithContext(req.Context(), http.MethodPost, t.s.conf.URL()+chatRoute, bytes.NewReader(body))
		if err != nil {
			release()
			return nil, err
		}
		out.Header.Set("Content-Type", "application/json")
		out.Header.Set("Authorization", "Bearer "+key)
		out.Header.Set("User-Agent", userAgent)
		resp, err = t.s.hc.Do(out)
		if err != nil {
			release()
			if req.Context().Err() != nil {
				return nil, req.Context().Err()
			}
			log.Printf("cloud: %s: %v", t.model.ID, scrub(err, key))
			return nil, errors.New("the cloud didn't answer")
		}
		if resp.StatusCode != http.StatusTooManyRequests || try >= retries {
			break
		}
		wait := retryAfter(resp)
		resp.Body.Close()
		select {
		case <-time.After(wait):
		case <-req.Context().Done():
			release()
			return nil, req.Context().Err()
		}
	}
	if resp.StatusCode != http.StatusOK {
		defer release()
		defer resp.Body.Close()
		return t.refusal(req, resp), nil
	}
	m := &meter{body: resp.Body, sse: strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream")}
	m.done = func() {
		release()
		in, out := m.in, m.out
		if !m.counted {
			// A cut or failed answer has no usage: count an estimate of what
			// was sent and received (the cloud bills one too).
			in, out = int64(len(body)/4), m.chars/4
		}
		t.s.record(t.who, t.model.ID, in, out)
	}
	resp.Body = m
	return resp, nil
}

// dialect is the request in the cloud's form.
func (t *transport) dialect(in map[string]any, left int64, limited bool) map[string]any {
	out := map[string]any{"model": t.model.ID}
	for k, v := range in {
		if keep[k] {
			out[k] = v
		}
	}
	if msgs, ok := in["messages"].([]any); ok {
		clean := make([]any, 0, len(msgs))
		for _, m := range msgs {
			if mm, ok := m.(map[string]any); ok {
				if _, has := mm["reasoning_content"]; has {
					c := make(map[string]any, len(mm))
					for k, v := range mm {
						if k != "reasoning_content" {
							c[k] = v
						}
					}
					m = c
				}
			}
			clean = append(clean, m)
		}
		out["messages"] = clean
	}
	if t.model.Reasoning {
		if ctk, ok := in["chat_template_kwargs"].(map[string]any); ok && ctk["enable_thinking"] == false {
			out["reasoning"] = map[string]any{"enabled": false}
		}
	}
	if out["stream"] == true {
		// Tokenetic and OpenRouter send usage anyway; other OpenAI-style
		// servers need to be asked.
		out["stream_options"] = map[string]any{"include_usage": true}
	}
	limit := int64(0)
	if n, ok := out["max_tokens"].(float64); ok && n > 0 {
		limit = int64(n)
	}
	if max := int64(t.model.MaxOutput); max > 0 && limit > max {
		limit = max
	}
	if limited {
		// One reply can then go over the budget by its input only.
		if left < minReplyTokens {
			left = minReplyTokens
		}
		if limit == 0 || limit > left {
			limit = left
		}
	}
	if limit > 0 {
		out["max_tokens"] = limit
	} else {
		delete(out, "max_tokens")
	}
	return out
}

func retryAfter(resp *http.Response) time.Duration {
	if n, err := strconv.Atoi(strings.TrimSpace(resp.Header.Get("Retry-After"))); err == nil && n > 0 {
		return min(time.Duration(n)*time.Second, maxRetryWait)
	}
	return time.Second
}

// failed is an answer made here, in llama-server's error form, which the
// reply path reads.
func failed(req *http.Request, status int, msg, typ string) *http.Response {
	e := map[string]any{"message": msg}
	if typ != "" {
		e["type"] = typ
	}
	b, _ := json.Marshal(map[string]any{"error": e})
	return &http.Response{Status: http.StatusText(status), StatusCode: status, Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(b)), ContentLength: int64(len(b)), Request: req}
}

// refusal turns the cloud's error answer into ours. The cloud's words go to
// the log; an admin also reads them where they explain a bad request.
func (t *transport) refusal(req *http.Request, resp *http.Response) *http.Response {
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Error struct {
			Message  string `json:"message"`
			Metadata struct {
				Reason string `json:"reason"`
			} `json:"metadata"`
		} `json:"error"`
	}
	_ = json.Unmarshal(raw, &e)
	reason, said := e.Error.Metadata.Reason, textx.TruncateRunes(strings.TrimSpace(e.Error.Message), 300)
	log.Printf("cloud: %s answered %d %s: %s", t.model.ID, resp.StatusCode, reason, said)
	admin := t.who.Admin
	ask := "The cloud isn't available right now. Ask an admin."
	msg, typ := "", ""
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		t.s.noteRefused()
		msg = ask
		if admin {
			msg = "The cloud doesn't accept this server's key any more. Connect again with a valid key (the cloud button)."
		}
	case resp.StatusCode == http.StatusPaymentRequired:
		msg = "The cloud isn't available right now: its account is out of credit. Ask an admin."
		if admin {
			msg = "The cloud account is out of credit for this request. Top it up in the cloud's dashboard, or ask for a shorter reply."
		}
	case reason == "context_length_exceeded" || strings.Contains(said, "maximum context length"):
		msg, typ = "the conversation is longer than the cloud model's context", llm.OverflowType
	case reason == "content_policy_violation":
		msg = "The cloud's provider refused this content."
	case resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusNotFound || reason == "model_not_found":
		msg = "The cloud key can't use " + t.model.ID + "."
		if !admin {
			msg += " Ask an admin."
		}
	case resp.StatusCode == http.StatusRequestEntityTooLarge:
		msg = "The message is too large for the cloud."
	case resp.StatusCode == http.StatusTooManyRequests:
		msg = "The cloud is busy (its rate limit). Try again in a moment."
	case resp.StatusCode >= 500:
		msg = "The cloud couldn't answer right now. Try again."
	default:
		msg = "The cloud refused the request."
		if admin && said != "" {
			msg = "The cloud refused the request: " + said
		}
	}
	return failed(req, resp.StatusCode, msg, typ)
}

// meter passes a cloud answer through and reads its usage on the way: the
// usage chunk of a stream, or the usage object of a JSON answer.
type meter struct {
	body io.ReadCloser
	sse  bool
	done func()
	once sync.Once

	buf     []byte // an unfinished line (sse) or the whole answer (JSON)
	in, out int64
	counted bool
	chars   int64 // text received, for the estimate
}

const maxMeterBuf = 8 << 20

func (m *meter) Read(p []byte) (int, error) {
	n, err := m.body.Read(p)
	if n > 0 {
		m.feed(p[:n])
	}
	if err != nil {
		m.finish()
	}
	return n, err
}

func (m *meter) Close() error {
	err := m.body.Close()
	m.finish()
	return err
}

func (m *meter) finish() {
	m.once.Do(func() {
		if !m.sse {
			m.usage(m.buf)
		}
		m.buf = nil
		m.done()
	})
}

func (m *meter) feed(b []byte) {
	if len(m.buf)+len(b) > maxMeterBuf {
		m.buf = nil
		return
	}
	m.buf = append(m.buf, b...)
	if !m.sse {
		return
	}
	for {
		i := bytes.IndexByte(m.buf, '\n')
		if i < 0 {
			return
		}
		line := bytes.TrimSpace(m.buf[:i])
		m.buf = m.buf[i+1:]
		if rest, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			m.usage(bytes.TrimSpace(rest))
		}
	}
}

func (m *meter) usage(b []byte) {
	if len(b) == 0 || b[0] != '{' {
		return
	}
	var c struct {
		Choices []struct {
			Delta struct {
				Content   string `json:"content"`
				Reasoning string `json:"reasoning"`
			} `json:"delta"`
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
		Usage *struct {
			Prompt     int64 `json:"prompt_tokens"`
			Completion int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if json.Unmarshal(b, &c) != nil {
		return
	}
	for _, ch := range c.Choices {
		m.chars += int64(len(ch.Delta.Content) + len(ch.Delta.Reasoning) + len(ch.Message.Content))
	}
	if c.Usage != nil && (c.Usage.Prompt > 0 || c.Usage.Completion > 0) {
		m.in, m.out, m.counted = c.Usage.Prompt, c.Usage.Completion, true
	}
}
