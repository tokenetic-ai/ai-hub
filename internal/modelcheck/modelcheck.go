// Package modelcheck finds out what a running model can really do, by asking
// it a few short questions the first time it runs with a configuration:
// does it answer, call a tool (also while streaming), see a picture, answer
// without thinking when asked to, and how fast does it write. The chat
// template only claims some of this (llama-server's /props); web search,
// Docs and MCP all depend on tool calls actually working.
//
// The questions go straight to the model server, the way the chat's own
// requests do, and take well under a minute together.
package modelcheck

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"strings"
	"time"
)

// Header marks the check's requests (a fake model server answers them; a
// real one ignores it).
const Header = "X-AI-Hub-Check"

// Outcome statuses.
const (
	Pass = "pass"
	Fail = "fail"
	Skip = "skip"
)

// Outcome is one question's result; Why says what went wrong, in plain words.
type Outcome struct {
	Status string `json:"status"`
	Why    string `json:"why,omitempty"`
}

// Result is what the check found.
type Result struct {
	Answers     Outcome `json:"answers"`
	Tools       Outcome `json:"tools"`
	ToolsStream Outcome `json:"tools_stream"`
	Vision      Outcome `json:"vision"`
	ThinkingOff Outcome `json:"thinking_off"`
	// TokS is the writing speed while answering, in tokens a second.
	TokS    float64   `json:"tok_s,omitempty"`
	Seconds float64   `json:"seconds"`
	At      time.Time `json:"at"`
}

// UsesTools: tool calls work, streamed and not.
func (r Result) UsesTools() bool { return r.Tools.Status == Pass && r.ToolsStream.Status == Pass }

// Props are what /props claims, which decides the optional questions.
type Props struct {
	Vision, Thinking bool
}

// StepTimeout bounds each question.
var StepTimeout = 60 * time.Second

// ErrUnreachable means the model didn't answer at all (stopped, or busy
// loading): try again later rather than record a result.
var ErrUnreachable = errors.New("the model didn't answer")

// Run asks the model at baseURL (llama-server's address, no /v1) the
// questions. It fails with ErrUnreachable when the first question gets no
// answer at all, and with ctx's error when ctx ends (a family member started
// chatting): neither is a result.
func Run(ctx context.Context, client *http.Client, baseURL string, p Props) (Result, error) {
	start := time.Now()
	r := Result{At: start.UTC()}
	c := checker{ctx: ctx, client: client, url: strings.TrimRight(baseURL, "/") + "/v1/chat/completions"}

	// 1. A plain answer, and the speed.
	var ans reply
	ans, err := c.ask(map[string]any{
		"messages":   []any{msg("user", "Count from 1 to 30, separated by commas. Write nothing else.")},
		"max_tokens": 160,
	})
	if err != nil {
		if ctx.Err() != nil {
			return r, ctx.Err()
		}
		var se *statusErr
		if !errors.As(err, &se) {
			return r, fmt.Errorf("%w: %v", ErrUnreachable, err)
		}
		r.Answers = Outcome{Fail, err.Error()}
	} else if strings.TrimSpace(ans.content) == "" {
		r.Answers = Outcome{Fail, "it gave an empty answer"}
	} else {
		r.Answers = Outcome{Status: Pass}
	}
	r.TokS = ans.tokS

	// 2 and 3. A tool call, then the same while streaming.
	toolReq := map[string]any{
		"messages": []any{
			msg("system", "You can use tools. When a tool can answer, call it."),
			msg("user", "What's the weather in Paris right now? Use the get_weather tool."),
		},
		"tools":       []any{weatherTool},
		"tool_choice": "auto",
		"max_tokens":  300,
	}
	r.Tools = c.toolOutcome(c.ask(toolReq))
	if err := ctx.Err(); err != nil {
		return r, err
	}
	stream := clone(toolReq)
	stream["stream"] = true
	r.ToolsStream = c.toolOutcome(c.askStream(stream))
	if err := ctx.Err(); err != nil {
		return r, err
	}

	// 4. A picture: a red square.
	if !p.Vision {
		r.Vision = Outcome{Skip, "the model has no picture projector"}
	} else {
		rep, err := c.ask(map[string]any{
			"messages": []any{map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "What colour is this picture? Answer with one word."},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": redSquare}},
			}}},
			"max_tokens": 40,
		})
		switch {
		case err != nil:
			r.Vision = Outcome{Fail, err.Error()}
		case strings.Contains(strings.ToLower(rep.content), "red"):
			r.Vision = Outcome{Status: Pass}
		default:
			r.Vision = Outcome{Fail, fmt.Sprintf("it didn't see the red square (said %q)", short(rep.content))}
		}
	}
	if err := ctx.Err(); err != nil {
		return r, err
	}

	// 5. Thinking turned off really is off (the chat's Thinking switch).
	if !p.Thinking {
		r.ThinkingOff = Outcome{Skip, "the model doesn't think"}
	} else {
		rep, err := c.ask(map[string]any{"messages": []any{msg("user", "Say hello in one word.")}, "max_tokens": 60})
		switch {
		case err != nil:
			r.ThinkingOff = Outcome{Fail, err.Error()}
		case rep.reasoning != "":
			r.ThinkingOff = Outcome{Fail, "it thought anyway"}
		case strings.TrimSpace(rep.content) == "":
			r.ThinkingOff = Outcome{Fail, "it gave an empty answer"}
		default:
			r.ThinkingOff = Outcome{Status: Pass}
		}
	}
	r.Seconds = time.Since(start).Seconds()
	return r, ctx.Err()
}

var weatherTool = map[string]any{"type": "function", "function": map[string]any{
	"name":        "get_weather",
	"description": "The current weather in a city.",
	"parameters": map[string]any{"type": "object", "properties": map[string]any{
		"city": map[string]any{"type": "string", "description": "The city, such as London"},
	}, "required": []string{"city"}},
}}

func msg(role, text string) map[string]any { return map[string]any{"role": role, "content": text} }

func clone(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func short(s string) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

// redSquare is a 64×64 red PNG as a data URL.
var redSquare = func() string {
	img := image.NewRGBA(image.Rect(0, 0, 64, 64))
	for y := range 64 {
		for x := range 64 {
			img.Set(x, y, color.RGBA{220, 20, 20, 255})
		}
	}
	var b bytes.Buffer
	_ = png.Encode(&b, img)
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(b.Bytes())
}()

type checker struct {
	ctx    context.Context
	client *http.Client
	url    string
}

// reply is what one question got back.
type reply struct {
	content, reasoning string
	calls              []call
	tokS               float64
}

type call struct{ name, args string }

// statusErr is an answer that refused the question (not a lost connection).
type statusErr struct{ msg string }

func (e *statusErr) Error() string { return e.msg }

func (c checker) post(body map[string]any) (*http.Response, context.CancelFunc, error) {
	body["temperature"] = 0
	// The chat's Thinking switch off: answers come at once, and the speed
	// is the writing's.
	body["chat_template_kwargs"] = map[string]any{"enable_thinking": false}
	b, _ := json.Marshal(body)
	ctx, cancel := context.WithTimeout(c.ctx, StepTimeout)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(b))
	if err != nil {
		cancel()
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(Header, "1")
	resp, err := c.client.Do(req)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		resp.Body.Close()
		cancel()
		return nil, nil, &statusErr{fmt.Sprintf("it refused the request (%s): %s", resp.Status, short(string(msg)))}
	}
	return resp, cancel, nil
}

// ask sends one question and reads the whole answer.
func (c checker) ask(body map[string]any) (reply, error) {
	resp, cancel, err := c.post(body)
	if err != nil {
		return reply{}, err
	}
	defer cancel()
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content          string `json:"content"`
				ReasoningContent string `json:"reasoning_content"`
				ToolCalls        []struct {
					Function struct {
						Name      string `json:"name"`
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Timings struct {
			PredictedPerSecond float64 `json:"predicted_per_second"`
		} `json:"timings"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return reply{}, &statusErr{"its answer couldn't be read"}
	}
	if len(out.Choices) == 0 {
		return reply{}, &statusErr{"it sent no answer"}
	}
	m := out.Choices[0].Message
	r := reply{content: m.Content, reasoning: m.ReasoningContent, tokS: out.Timings.PredictedPerSecond}
	for _, tc := range m.ToolCalls {
		r.calls = append(r.calls, call{tc.Function.Name, tc.Function.Arguments})
	}
	return r, nil
}

// askStream sends a streamed question and puts the pieces back together.
func (c checker) askStream(body map[string]any) (reply, error) {
	resp, cancel, err := c.post(body)
	if err != nil {
		return reply{}, err
	}
	defer cancel()
	defer resp.Body.Close()
	var r reply
	byIndex := map[int]*call{}
	var order []int
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 4<<20)
	for sc.Scan() {
		line, ok := strings.CutPrefix(sc.Text(), "data:")
		if !ok {
			continue
		}
		line = strings.TrimSpace(line)
		if line == "[DONE]" {
			break
		}
		var ch struct {
			Choices []struct {
				Delta struct {
					Content          string `json:"content"`
					ReasoningContent string `json:"reasoning_content"`
					ToolCalls        []struct {
						Index    int `json:"index"`
						Function struct {
							Name      string `json:"name"`
							Arguments string `json:"arguments"`
						} `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
			} `json:"choices"`
			Timings struct {
				PredictedPerSecond float64 `json:"predicted_per_second"`
			} `json:"timings"`
		}
		if json.Unmarshal([]byte(line), &ch) != nil {
			continue
		}
		if ch.Timings.PredictedPerSecond > 0 {
			r.tokS = ch.Timings.PredictedPerSecond
		}
		for _, choice := range ch.Choices {
			r.content += choice.Delta.Content
			r.reasoning += choice.Delta.ReasoningContent
			for _, tc := range choice.Delta.ToolCalls {
				cl := byIndex[tc.Index]
				if cl == nil {
					cl = &call{}
					byIndex[tc.Index] = cl
					order = append(order, tc.Index)
				}
				cl.name += tc.Function.Name
				cl.args += tc.Function.Arguments
			}
		}
	}
	if err := sc.Err(); err != nil {
		return r, &statusErr{"the answer stopped halfway: " + err.Error()}
	}
	for _, i := range order {
		r.calls = append(r.calls, *byIndex[i])
	}
	return r, nil
}

// toolOutcome: the model called get_weather with JSON arguments naming a city.
func (c checker) toolOutcome(r reply, err error) Outcome {
	if err != nil {
		return Outcome{Fail, err.Error()}
	}
	if len(r.calls) == 0 {
		return Outcome{Fail, fmt.Sprintf("it answered in words instead of calling the tool (%q)", short(r.content))}
	}
	cl := r.calls[0]
	if cl.name != "get_weather" {
		return Outcome{Fail, fmt.Sprintf("it called %q, which doesn't exist", short(cl.name))}
	}
	var args map[string]any
	if err := json.Unmarshal([]byte(cl.args), &args); err != nil {
		return Outcome{Fail, "it called the tool with arguments that aren't valid JSON"}
	}
	if city, _ := args["city"].(string); strings.TrimSpace(city) == "" {
		return Outcome{Fail, "it called the tool without the city"}
	}
	return Outcome{Status: Pass}
}
