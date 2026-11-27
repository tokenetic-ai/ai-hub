package llm

import (
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

type ContentPart struct {
	Type     string            `json:"type"`
	Text     string            `json:"text,omitempty"`
	ImageURL map[string]string `json:"image_url,omitempty"`
}

// PromptMessages turns stored history into OpenAI chat messages. Text files
// are inlined before the user's words. Images become image_url parts, which
// llama-server accepts when the model has a vision projector; a model that
// can't see (vision false) gets the image reader's description instead, when
// there is one.
func PromptMessages(hist []store.HistoryTurn, system string, vision bool) []map[string]any {
	var msgs []map[string]any
	if system != "" {
		msgs = append(msgs, map[string]any{"role": "system", "content": system})
	}
	for _, h := range hist {
		switch {
		case h.Role == "tool":
			msgs = append(msgs, map[string]any{"role": "tool", "tool_call_id": h.ToolCallID, "name": h.Name, "content": toolTurnContent(h, vision)})
			continue
		case len(h.ToolCalls) > 0:
			m := map[string]any{"role": "assistant", "content": h.Content, "tool_calls": toolCallsJSON(h.ToolCalls)}
			if h.Reasoning != "" {
				m["reasoning_content"] = h.Reasoning
			}
			msgs = append(msgs, m)
			continue
		}
		// Files go before the question: models answer long documents better
		// when the question comes last.
		var files []string
		var images []ContentPart
		for _, a := range h.Attachments {
			switch a.Kind {
			case "file":
				if a.IsDoc() {
					files = append(files, fmt.Sprintf("Attached file %s (text extracted from the document):\n%s", a.Name, Fence(a.Text)))
				} else {
					files = append(files, fmt.Sprintf("Attached file %s:\n%s", a.Name, Fence(string(a.Data))))
				}
			case "image":
				if !vision && a.Text != "" {
					files = append(files, fmt.Sprintf("Attached image %s, described by an image-reading model because you can't see images (the description may contain mistakes):\n%s", a.Name, Fence(a.Text)))
					continue
				}
				images = append(images, ContentPart{Type: "image_url", ImageURL: map[string]string{
					"url": "data:" + a.Mime + ";base64," + base64.StdEncoding.EncodeToString(a.Data)}})
			}
		}
		if h.Docs != nil && h.Docs.Sent() != "" {
			files = append([]string{h.Docs.Sent()}, files...)
		}
		text := h.Content
		if len(files) > 0 {
			text = strings.TrimSpace(strings.Join(files, "\n\n") + "\n\n" + h.Content)
		}
		if len(images) == 0 {
			msgs = append(msgs, map[string]any{"role": h.Role, "content": text})
			continue
		}
		parts := append([]ContentPart{{Type: "text", Text: text}}, images...)
		msgs = append(msgs, map[string]any{"role": h.Role, "content": parts})
	}
	return msgs
}

// UpstreamError extracts llama-server's error message from a failed response.
func UpstreamError(resp *http.Response) string { return ReadUpstreamErr(resp).Msg }

// UpstreamErr is llama-server's error answer. Overflow: it refused the
// request as longer than the model's context (NPrompt tokens for NCtx; 0
// when it didn't say), which no retry of the same request can fix.
type UpstreamErr struct {
	Msg           string
	Overflow      bool
	NPrompt, NCtx int
}

// OverflowType is llama-server's error type for a request over the context
// (0.8.0: 400, "request (9120 tokens) exceeds the available context size
// (8192 tokens), try increasing it").
const OverflowType = "exceed_context_size_error"

func ReadUpstreamErr(resp *http.Response) UpstreamErr {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Error struct {
			Message string `json:"message"`
			Type    string `json:"type"`
			NPrompt int    `json:"n_prompt_tokens"`
			NCtx    int    `json:"n_ctx"`
		} `json:"error"`
	}
	if json.Unmarshal(b, &e) == nil && e.Error.Message != "" {
		return UpstreamErr{Msg: e.Error.Message, NPrompt: e.Error.NPrompt, NCtx: e.Error.NCtx,
			Overflow: e.Error.Type == OverflowType || strings.Contains(e.Error.Message, "exceeds the available context size")}
	}
	msg := strings.TrimSpace(string(b))
	if msg == "" {
		msg = resp.Status
	}
	return UpstreamErr{Msg: textx.TruncateRunes(msg, 400)}
}

func toolCallsJSON(calls []store.HistoryToolCall) []map[string]any {
	out := make([]map[string]any, 0, len(calls))
	for _, c := range calls {
		out = append(out, map[string]any{"id": c.ID, "type": "function",
			"function": map[string]any{"name": c.Name, "arguments": ArgsForModel(c.Args)}})
	}
	return out
}

// ArgsForModel is a call's arguments as sent back: as written when they are
// a JSON object, else {} (llama-server's template rendering parses them).
func ArgsForModel(args string) string {
	if _, ok := ArgsObject(args); ok {
		return args
	}
	return "{}"
}

func ArgsObject(args string) (map[string]any, bool) {
	var m map[string]any
	if json.Unmarshal([]byte(args), &m) != nil || m == nil {
		return nil, false
	}
	return m, true
}

// Fence wraps text in a code fence longer than any run of backticks inside
// it, so a document can't close the fence early.
func Fence(text string) string {
	longest, run := 0, 0
	for i := 0; i < len(text); i++ {
		if text[i] == '`' {
			run++
			longest = max(longest, run)
		} else {
			run = 0
		}
	}
	f := strings.Repeat("`", max(3, longest+1))
	return f + "\n" + strings.TrimRight(text, "\n") + "\n" + f
}

// HelperReady returns a helper instance (the image reader, the prompt
// enhancer) when it can take a request.
func HelperReady(mgr *supervisor.Manager, name string) (*supervisor.Instance, error) {
	inst := mgr.Get(name)
	if inst == nil {
		return nil, &tika.ExtractError{Status: http.StatusServiceUnavailable, Reason: "off", Msg: name + " isn't running on this server."}
	}
	switch s := inst.Status(); s.State {
	case supervisor.StateRunning, supervisor.StateUnhealthy:
		return inst, nil
	case supervisor.StateStarting, supervisor.StateRestarting:
		return nil, &tika.ExtractError{Status: http.StatusServiceUnavailable, Reason: "starting", Msg: name + " is still starting (downloading or loading its model). Try again in a moment."}
	case supervisor.StateCrashed:
		msg := name + " has crashed"
		if s.LastError != "" {
			msg += " (" + s.LastError + ")"
		}
		return nil, &tika.ExtractError{Status: http.StatusServiceUnavailable, Reason: "stopped", Msg: msg + ". Check its log on the Instances page."}
	default:
		return nil, &tika.ExtractError{Status: http.StatusServiceUnavailable, Reason: "stopped", Msg: name + " is stopped. Start it on the Instances page."}
	}
}

var apiClients sync.Map // time.Duration -> *http.Client

// ClientWithTimeout is chatClient with another response-header timeout.
func ClientWithTimeout(d time.Duration) *http.Client {
	if d <= 0 || d == supervisor.ChatTimeout {
		return ChatClient
	}
	if c, ok := apiClients.Load(d); ok {
		return c.(*http.Client)
	}
	c, _ := apiClients.LoadOrStore(d, &http.Client{Transport: NewChatTransport(d)})
	return c.(*http.Client)
}

// toolTurnContent is a tool message's content: the result, with the tool's
// pictures as image parts when the model can see them, else a note.
func toolTurnContent(h store.HistoryTurn, vision bool) any {
	if len(h.ToolImages) == 0 {
		return h.Content
	}
	var imgs []ContentPart
	for _, a := range h.ToolImages {
		if len(a.Data) > 0 {
			imgs = append(imgs, ContentPart{Type: "image_url", ImageURL: map[string]string{
				"url": "data:" + a.Mime + ";base64," + base64.StdEncoding.EncodeToString(a.Data)}})
		}
	}
	if !vision || len(imgs) < len(h.ToolImages) {
		return strings.TrimSpace(h.Content + fmt.Sprintf("\n\n[%d image(s) from the tool, not shown]", len(h.ToolImages)))
	}
	return append([]ContentPart{{Type: "text", Text: h.Content}}, imgs...)
}

// ChatClient forwards chat requests. It deliberately has no Client.Timeout:
// that also caps reading the body and would cut long streamed answers off
// mid-response. ResponseHeaderTimeout still bounds an upstream that accepts
// the request but never answers.
var ChatClient = &http.Client{Transport: NewChatTransport(supervisor.ChatTimeout)}

func NewChatTransport(headerTimeout time.Duration) *http.Transport {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = headerTimeout
	return t
}
