package modelcheck

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

func model(t *testing.T, c fakes.FakeCheck) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if r.URL.Path != "/v1/chat/completions" || !c.Answer(w, r, body) {
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func TestEveryCheckPasses(t *testing.T) {
	s := model(t, fakes.FakeCheck{Sees: true, TokS: 38.5})
	r, err := Run(context.Background(), http.DefaultClient, s.URL, Props{Vision: true, Thinking: true})
	if err != nil {
		t.Fatal(err)
	}
	for name, o := range map[string]Outcome{"answers": r.Answers, "tools": r.Tools, "tools_stream": r.ToolsStream, "vision": r.Vision, "thinking_off": r.ThinkingOff} {
		if o.Status != Pass {
			t.Errorf("%s: %+v", name, o)
		}
	}
	if r.TokS != 38.5 || !r.UsesTools() || r.At.IsZero() {
		t.Errorf("result %+v", r)
	}
}

func TestToolsFail(t *testing.T) {
	for kind, want := range map[string]string{"none": "answered in words", "broken": "aren't valid JSON"} {
		s := model(t, fakes.FakeCheck{Tools: kind})
		r, err := Run(context.Background(), http.DefaultClient, s.URL, Props{})
		if err != nil {
			t.Fatal(err)
		}
		if r.Tools.Status != Fail || !strings.Contains(r.Tools.Why, want) || r.ToolsStream.Status != Fail || r.UsesTools() {
			t.Errorf("%s: %+v / %+v", kind, r.Tools, r.ToolsStream)
		}
		if r.Answers.Status != Pass {
			t.Errorf("%s: answers %+v", kind, r.Answers)
		}
	}
}

func TestSkipsWhatPropsDontClaim(t *testing.T) {
	s := model(t, fakes.FakeCheck{Sees: true})
	r, _ := Run(context.Background(), http.DefaultClient, s.URL, Props{})
	if r.Vision.Status != Skip || r.ThinkingOff.Status != Skip {
		t.Errorf("%+v %+v", r.Vision, r.ThinkingOff)
	}
}

func TestBlindAndThinking(t *testing.T) {
	s := model(t, fakes.FakeCheck{Sees: false, Thinks: true})
	r, _ := Run(context.Background(), http.DefaultClient, s.URL, Props{Vision: true, Thinking: true})
	if r.Vision.Status != Fail || !strings.Contains(r.Vision.Why, "didn't see") {
		t.Errorf("vision %+v", r.Vision)
	}
	if r.ThinkingOff.Status != Fail || r.ThinkingOff.Why != "it thought anyway" {
		t.Errorf("thinking %+v", r.ThinkingOff)
	}
}

func TestRefusedIsAResult(t *testing.T) {
	s := model(t, fakes.FakeCheck{Status: http.StatusBadRequest})
	r, err := Run(context.Background(), http.DefaultClient, s.URL, Props{})
	if err != nil {
		t.Fatalf("a model that refuses is a result, not an error: %v", err)
	}
	if r.Answers.Status != Fail || !strings.Contains(r.Answers.Why, "refused") || r.Tools.Status != Fail {
		t.Errorf("%+v", r)
	}
}

func TestUnreachable(t *testing.T) {
	s := httptest.NewServer(http.NotFoundHandler())
	url := s.URL
	s.Close()
	if _, err := Run(context.Background(), http.DefaultClient, url, Props{}); !errors.Is(err, ErrUnreachable) {
		t.Errorf("err = %v", err)
	}
}

func TestStopsWithContext(t *testing.T) {
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { time.Sleep(50 * time.Millisecond); cancel() }()
	start := time.Now()
	_, err := Run(ctx, http.DefaultClient, s.URL, Props{})
	if !errors.Is(err, context.Canceled) {
		t.Errorf("err = %v", err)
	}
	if time.Since(start) > 2*time.Second {
		t.Error("it didn't stop when the context ended")
	}
}

func TestStepTimeout(t *testing.T) {
	old := StepTimeout
	StepTimeout = 50 * time.Millisecond
	defer func() { StepTimeout = old }()
	release := make(chan struct{})
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer s.Close()
	defer close(release)
	if _, err := Run(context.Background(), http.DefaultClient, s.URL, Props{}); !errors.Is(err, ErrUnreachable) {
		t.Errorf("a model that never answers: %v", err)
	}
}
