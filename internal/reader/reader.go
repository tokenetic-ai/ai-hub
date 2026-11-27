package reader

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// The image reader is a small vision model (image_recognition in config.yaml)
// that the manager runs as the instance image-reader. Images attached in the
// chat are sent to it, and its description goes to chat models that can't
// see images. Models with a vision projector still get the image itself.

// ReaderPrompt was tested on English invoices, charts, handwriting, photos and
// screenshots with Qwen3.5 2B and 4B; it asks for the text first because
// that is what the chat model most often needs and can't guess.
const ReaderPrompt = "Describe this image for an assistant that cannot see it. First write out all visible text exactly as it " +
	"appears, with tables as Markdown tables. Then describe what the image shows: what kind of image it is, the " +
	"main objects, layout and colours, and for charts the values shown. Be accurate; say when something is unclear " +
	"instead of guessing."

const ReaderCutNote = "\n\n[The description stops here: the image reader reached its length limit.]"

type ImageReader struct {
	mgr      *supervisor.Manager
	Model    string // what config.yaml asks for, resolved to an HF reference
	Timeout  time.Duration
	http     *http.Client
	slots    chan struct{}
	inFlight atomic.Int32
}

func NewImageReader(c config.ImageRecConf, mgr *supervisor.Manager) *ImageReader {
	if !c.Enabled {
		return nil
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil // the reader is our own child process
	return &ImageReader{
		mgr:     mgr,
		Model:   c.ModelOrDefault(),
		Timeout: c.TimeoutOrDefault(),
		http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		slots: make(chan struct{}, config.ReaderParallel),
	}
}

// ReaderStatus is what /api/status says about the image reader.
type ReaderStatus struct {
	Instance string                   `json:"instance"`
	Model    string                   `json:"model"`
	State    supervisor.InstanceState `json:"state"`
	Error    string                   `json:"error,omitempty"`
}

func (r *ImageReader) Status() ReaderStatus {
	st := ReaderStatus{Instance: config.ReaderName, Model: r.Model, State: supervisor.StateStopped}
	if inst := r.mgr.Get(config.ReaderName); inst != nil {
		s := inst.Status()
		st.State, st.Error = s.State, s.LastError
	}
	return st
}

// described is one image's description, as /api/describe returns it.
type described struct {
	Text    string `json:"text"`
	Model   string `json:"model"`
	Ms      int64  `json:"ms"`
	Cut     bool   `json:"truncated,omitempty"`
	in, out int64  // tokens, for the dashboard
}

// Describe asks the reader what the image shows. ctx ends when the browser
// or the reply gives up; the configured timeout caps one image.
func (r *ImageReader) Describe(ctx context.Context, data []byte, mime string) (described, error) {
	st := supervisor.StatsOf(r.mgr)
	start := time.Now()
	done := st.Begin()
	d, err := r.describe(ctx, data, mime)
	done()
	if ctx.Err() == nil {
		rec := supervisor.StatRec{At: start, Source: supervisor.SrcChat, Route: "describe", Model: config.ReaderName, DurMs: time.Since(start).Milliseconds(), TTFTMs: -1, In: d.in, Out: d.out}
		var xe *tika.ExtractError
		switch {
		case errors.As(err, &xe) && xe.Status == http.StatusServiceUnavailable:
			rec.Outcome = supervisor.OutcomeRejected
		case err != nil:
			rec.Outcome, rec.ErrMsg = supervisor.OutcomeError, err.Error()
		}
		st.Record(rec)
	}
	return d, err
}

func (r *ImageReader) describe(ctx context.Context, data []byte, mime string) (described, error) {
	inst, err := llm.HelperReady(r.mgr, config.ReaderName)
	if err != nil {
		return described{}, err
	}
	if r.inFlight.Add(1) > config.ReaderMaxInFlight {
		r.inFlight.Add(-1)
		return described{}, &tika.ExtractError{Status: http.StatusServiceUnavailable, Reason: "busy", Msg: config.ReaderName + " is busy with other images. Try again in a moment."}
	}
	defer r.inFlight.Add(-1)
	select {
	case r.slots <- struct{}{}:
	case <-ctx.Done():
		return described{}, ctx.Err()
	}
	defer func() { <-r.slots }()
	// A request on the model: background work on it (passage descriptions,
	// sched.UseSpare) gives way at once.
	if release, ok := r.mgr.Sched.UseRunning(inst); ok {
		defer release()
	}

	start := time.Now()
	body, _ := json.Marshal(map[string]any{
		"messages": []map[string]any{{"role": "user", "content": []llm.ContentPart{
			{Type: "image_url", ImageURL: map[string]string{"url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(data)}},
			{Type: "text", Text: ReaderPrompt},
		}}},
		"temperature":          0,
		"max_tokens":           config.ReaderMaxTokens,
		"chat_template_kwargs": map[string]any{"enable_thinking": false},
	})
	rctx, cancel := context.WithTimeout(ctx, r.Timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, http.MethodPost, inst.BaseURL()+"/v1/chat/completions", bytes.NewReader(body))
	if err != nil {
		return described{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := r.http.Do(req)
	if err != nil {
		switch {
		case ctx.Err() != nil:
			return described{}, ctx.Err()
		case errors.Is(rctx.Err(), context.DeadlineExceeded):
			return described{}, &tika.ExtractError{Status: http.StatusGatewayTimeout, Reason: "timeout", Msg: fmt.Sprintf("%s didn't finish within %s.", config.ReaderName, r.Timeout)}
		}
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return described{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreachable", Msg: fmt.Sprintf("%s didn't answer: %v.", config.ReaderName, err)}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("%s couldn't read the image: %s", config.ReaderName, llm.UpstreamError(resp))
		if mime == "image/webp" {
			msg += " (llama-server can't decode WebP; attach PNG or JPEG)"
		}
		return described{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreadable", Msg: msg}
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
		if ctx.Err() != nil {
			return described{}, ctx.Err()
		}
		if errors.Is(rctx.Err(), context.DeadlineExceeded) {
			return described{}, &tika.ExtractError{Status: http.StatusGatewayTimeout, Reason: "timeout", Msg: fmt.Sprintf("%s didn't finish within %s.", config.ReaderName, r.Timeout)}
		}
		return described{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreadable", Msg: config.ReaderName + " sent an answer AI Hub can't read."}
	}
	if len(out.Choices) == 0 {
		return described{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreadable", Msg: config.ReaderName + " sent no description."}
	}
	c := out.Choices[0]
	text, cut := cleanDescription(c.Message.Content)
	if text == "" {
		return described{}, &tika.ExtractError{Status: http.StatusBadGateway, Reason: "unreadable", Msg: config.ReaderName + " sent an empty description."}
	}
	if c.FinishReason == "length" {
		text, cut = text+ReaderCutNote, true
	}
	return described{Text: text, Model: r.Model, Ms: time.Since(start).Milliseconds(), Cut: cut, in: out.Usage.PromptTokens, out: out.Usage.CompletionTokens}, nil
}

// cleanDescription drops any reasoning a thinking model wrote first, tidies
// the text like a document's and keeps at most maxReaderTextBytes.
func cleanDescription(s string) (string, bool) {
	if i := strings.LastIndex(s, "</think>"); i >= 0 {
		s = s[i+len("</think>"):]
	} else if strings.HasPrefix(strings.TrimSpace(s), "<think>") {
		return "", false // all reasoning, no answer
	}
	text, _ := tika.CleanDocText(s, false)
	if len(text) <= config.MaxReaderTextBytes {
		return text, false
	}
	cut := config.MaxReaderTextBytes
	for cut > 0 && !utf8.RuneStart(text[cut]) {
		cut--
	}
	return strings.TrimRight(text[:cut], " \t\n"), true
}

func HasImages(hist []store.HistoryTurn) bool {
	for _, h := range hist {
		for _, a := range h.Attachments {
			if a.Kind == "image" {
				return true
			}
		}
	}
	return false
}

func HasDescribedImages(hist []store.HistoryTurn) bool {
	for _, h := range hist {
		for _, a := range h.Attachments {
			if a.Kind == "image" && a.Text != "" {
				return true
			}
		}
	}
	return false
}
