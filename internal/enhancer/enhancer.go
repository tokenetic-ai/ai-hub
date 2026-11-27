package enhancer

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// The prompt enhancer (prompt_enhancer in config.yaml) turns a short image
// prompt into a detailed description. Enhance, next to an image model's
// prompt in the chat, sends the prompt to it and puts the description back in
// the composer, to read and edit before sending. By default it is the image
// reader's model, so it takes no VRAM of its own; with a model of its own it
// runs as the instance prompt-enhancer.

// pupPromptsJSON is BFL's system_prompts.json for FLUX.3 klein's prompt
// upsampler (black-forest-labs/flux-3-image-klein-pup at a57899549f8f,
// Apache-2.0), unchanged. BFL wrote them for any capable LLM.
//
//go:embed pup_system_prompts.json
var pupPromptsJSON []byte

var EnhancerPrompts = func() map[string]string {
	var m map[string]string
	if err := json.Unmarshal(pupPromptsJSON, &m); err != nil || m[enhanceT2I] == "" || m[enhanceI2I] == "" {
		panic(fmt.Sprintf("pup_system_prompts.json lacks the t2i and i2i prompts: %v", err))
	}
	return m
}()

const (
	// enhancerMaxTokens stops a small model that loops; a description is
	// 100-350 words (BFL), some 500 tokens.
	enhancerMaxTokens   = 1024
	enhancerParallel    = 2
	enhancerMaxInFlight = 8
	MaxEnhanceInput     = 8 << 10
	maxEnhancedBytes    = 32 << 10

	enhanceT2I = "t2i" // a caption for a new image
	enhanceI2I = "i2i" // an instruction for an edit of the attached images
)

type PromptEnhancer struct {
	mgr      *supervisor.Manager
	Name     string // the instance asked: image-reader or prompt-enhancer
	Model    string
	Timeout  time.Duration
	http     *http.Client
	slots    chan struct{}
	inFlight atomic.Int32
}

// NewPromptEnhancer is nil when prompt_enhancer is off; reader is the
// image_recognition section, whose model it uses by default.
func NewPromptEnhancer(c config.PromptEnhancerConf, imgReader config.ImageRecConf, mgr *supervisor.Manager) *PromptEnhancer {
	if !c.Enabled {
		return nil
	}
	name, model := config.EnhancerName, strings.TrimSpace(c.Model)
	if c.UsesReader() {
		name, model = config.ReaderName, imgReader.ModelOrDefault()
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // our own child process
	return &PromptEnhancer{
		mgr:     mgr,
		Name:    name,
		Model:   model,
		Timeout: c.TimeoutOrDefault(),
		http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		slots: make(chan struct{}, enhancerParallel),
	}
}

// EnhancerStatus is what /api/status says about the prompt enhancer.
// Instance is image-reader when it uses the reader's model.
type EnhancerStatus struct {
	Instance string                   `json:"instance"`
	Model    string                   `json:"model"`
	Shared   bool                     `json:"shared,omitempty"`
	State    supervisor.InstanceState `json:"state"`
	Error    string                   `json:"error,omitempty"`
}

func (p *PromptEnhancer) Status() EnhancerStatus {
	st := EnhancerStatus{Instance: p.Name, Model: p.Model, Shared: p.Name != config.EnhancerName, State: supervisor.StateStopped}
	if inst := p.mgr.Get(p.Name); inst != nil {
		s := inst.Status()
		st.State, st.Error = s.State, s.LastError
	}
	return st
}

type EnhanceImage struct {
	Mime string
	Data []byte
}

// EnhanceReq is one prompt to enhance. With images it is an edit of them;
// Canvas ("16:9") is the shape of a new image.
type EnhanceReq struct {
	Prompt string
	Images []EnhanceImage
	Canvas string
}

// enhanced is what /api/enhance returns.
type enhanced struct {
	Text    string `json:"text"`
	Mode    string `json:"mode"`
	Model   string `json:"model"`
	Ms      int64  `json:"ms"`
	Cut     bool   `json:"truncated,omitempty"`
	in, out int64
}

func (p *PromptEnhancer) Enhance(ctx context.Context, req EnhanceReq) (enhanced, error) {
	st := supervisor.StatsOf(p.mgr)
	start := time.Now()
	done := st.Begin()
	res, err := p.enhance(ctx, req)
	done()
	if ctx.Err() == nil {
		rec := supervisor.StatRec{At: start, Source: supervisor.SrcChat, Route: "enhance", Model: p.Name, DurMs: time.Since(start).Milliseconds(), TTFTMs: -1, In: res.in, Out: res.out}
		var xe *tika.ExtractError
		switch {
		case errors.As(err, &xe) && xe.Status == http.StatusServiceUnavailable:
			rec.Outcome = supervisor.OutcomeRejected
		case err != nil:
			rec.Outcome, rec.ErrMsg = supervisor.OutcomeError, err.Error()
		}
		st.Record(rec)
	}
	return res, err
}

// enhanceBody is the chat request BFL's model card gives: the mode's system
// prompt, thinking off, greedy decoding, presence penalty 1.5 for a new image
// and 0 for an edit. An edit's message is the references, then three lines.
func enhanceBody(req EnhanceReq) (mode string, body []byte) {
	mode = enhanceT2I
	var user any
	presence := 1.5
	if len(req.Images) > 0 {
		mode, presence = enhanceI2I, 0
		parts := make([]llm.ContentPart, 0, len(req.Images)+1)
		for _, img := range req.Images {
			parts = append(parts, llm.ContentPart{Type: "image_url", ImageURL: map[string]string{"url": "data:" + img.Mime + ";base64," + base64.StdEncoding.EncodeToString(img.Data)}})
		}
		parts = append(parts, llm.ContentPart{Type: "text", Text: "Reference images follow in order (the first image, the second image, ...).\nUser request: " + req.Prompt + "\nOutput the caption."})
		user = parts
	} else if req.Canvas != "" {
		user = "TARGET CANVAS: " + req.Canvas + "\n" + req.Prompt
	} else {
		user = req.Prompt
	}
	body, _ = json.Marshal(map[string]any{
		"messages": []map[string]any{
			{"role": "system", "content": EnhancerPrompts[mode]},
			{"role": "user", "content": user},
		},
		"temperature":          0,
		"top_p":                0.95,
		"top_k":                20,
		"presence_penalty":     presence,
		"max_tokens":           enhancerMaxTokens,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
	})
	return mode, body
}

func (p *PromptEnhancer) enhance(ctx context.Context, req EnhanceReq) (enhanced, error) {
	inst, err := llm.HelperReady(p.mgr, p.Name)
	if err != nil {
		return enhanced{}, err
	}
	if p.inFlight.Add(1) > enhancerMaxInFlight {
		p.inFlight.Add(-1)
		return enhanced{}, &tika.ExtractError{Status: http.StatusServiceUnavailable, Reason: "busy", Msg: p.Name + " is busy with other prompts. Try again in a moment."}
	}
	defer p.inFlight.Add(-1)
	select {
	case p.slots <- struct{}{}:
	case <-ctx.Done():
		return enhanced{}, ctx.Err()
	}
	defer func() { <-p.slots }()
	// The image reader's model may be writing passage descriptions in the
	// background (sched.UseSpare): they give way at once.
	if release, ok := p.mgr.Sched.UseRunning(inst); ok {
		defer release()
	}

	start := time.Now()
	mode, body := enhanceBody(req)
	rctx, cancel := context.WithTimeout(ctx, p.Timeout)
	defer cancel()
	hreq, err := http.NewRequestWithContext(rctx, http.MethodPost, inst.BaseURL()+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return enhanced{}, err
	}
	hreq.Header.Set("Content-Type", "application/json")
	timedOut := func() error {
		return &tika.ExtractError{Status: http.StatusGatewayTimeout, Reason: "timeout", Msg: fmt.Sprintf("%s didn't finish within %s.", p.Name, p.Timeout)}
	}
	resp, err := p.http.Do(hreq)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return enhanced{}, ctx.Err()
		case errors.Is(rctx.Err(), context.DeadlineExceeded):
			return enhanced{}, timedOut()
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return enhanced{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreachable", Msg: fmt.Sprintf("%s didn't answer: %v.", p.Name, err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("%s couldn't enhance the prompt: %s", p.Name, llm.UpstreamError(resp))
		if mode == enhanceI2I {
			msg += " (it reads attached images only with its vision projector, the mmproj file)"
		}
		return enhanced{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreadable", Msg: msg}
	}
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens     int64 `json:"prompt_tokens"`
			CompletionTokens int64 `json:"completion_tokens"`
		} `json:"usage"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		switch {
		case ctx.Err() != nil:
			return enhanced{}, ctx.Err()
		case errors.Is(rctx.Err(), context.DeadlineExceeded):
			return enhanced{}, timedOut()
		}
		return enhanced{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreadable", Msg: p.Name + " sent an answer AI Hub can't read."}
	}
	if len(out.Choices) == 0 {
		return enhanced{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreadable", Msg: p.Name + " sent no prompt."}
	}
	c := out.Choices[0]
	text, cut := cleanEnhanced(c.Message.Content)
	if text == "" {
		return enhanced{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreadable", Msg: p.Name + " sent an empty prompt."}
	}
	return enhanced{Text: text, Mode: mode, Model: p.Model, Ms: time.Since(start).Milliseconds(), Cut: cut || c.FinishReason == "length",
		in: out.Usage.PromptTokens, out: out.Usage.CompletionTokens}, nil
}

// cleanEnhanced drops any reasoning a thinking model wrote first and quotes
// around the whole answer, and keeps at most maxEnhancedBytes.
func cleanEnhanced(s string) (string, bool) {
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		s = s[i+len("</think>"):]
	} else if strings.HasPrefix(strings.TrimSpace(s), "<think>") {
		return "", false
	}
	s = strings.TrimSpace(s)
	if len(s) >= 2 && s[0] == '"' && s[len(s)-1] == '"' && strings.Count(s, `"`) == 2 {
		s = strings.TrimSpace(s[1 : len(s)-1])
	}
	if len(s) <= maxEnhancedBytes {
		return s, false
	}
	cut := maxEnhancedBytes
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return strings.TrimRight(s[:cut], " \t\n"), true
}

// CanvasRatio is a size such as 1344x768 as the shape the enhancer composes
// for: 7:4.
func CanvasRatio(size string) string {
	w, h := ParseImageSize(size, 16)
	a, b := w, h
	for b != 0 {
		a, b = b, a%b
	}
	return fmt.Sprintf("%d:%d", w/a, h/a)
}

const MinImageSide = 256

const MaxImageSide = 2048

// ParseImageSize reads the chat's "WxH" size, falling back to 1024x1024 for
// anything sd-server would refuse or the model can't tile.
func ParseImageSize(s string, align int) (int, int) {
	if align <= 0 {
		align = 16
	}
	ws, hs, ok := strings.Cut(strings.ToLower(strings.TrimSpace(s)), "x")
	w, err1 := strconv.Atoi(ws)
	h, err2 := strconv.Atoi(hs)
	valid := func(n int) bool { return n >= MinImageSide && n <= MaxImageSide && n%align == 0 }
	if !ok || err1 != nil || err2 != nil || !valid(w) || !valid(h) {
		return supervisor.DefaultImageSide, supervisor.DefaultImageSide
	}
	return w, h
}
