package openaiapi

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/llm"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// MaxAPIBody bounds a /v1 request: base64 images in a chat, an image edit's
// pictures. A var so tests can lower it.
var MaxAPIBody int64 = 64 << 20

// LlamaRoutes are llama-server's own routes that /v1 passes on as they are,
// to the instance the body's "model" names. Chat, completions, embeddings and
// responses have their own handlers, which fill in what llama-server lacks.
var LlamaRoutes = []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/rerank", "/v1/reranking"}

// v1Groups are the first path segments /v1 serves, so an app given the base
// URL without /v1 (http://host:8080) still reaches them.
var v1Groups = map[string]bool{"health": true, "models": true, "chat": true, "completions": true, "embeddings": true,
	"responses": true, "conversations": true, "messages": true, "rerank": true, "reranking": true,
	"images": true, "audio": true, "realtime": true}

func IsV1Route(p string) bool {
	seg, _, _ := strings.Cut(strings.TrimPrefix(p, "/v1/"), "/")
	return strings.HasPrefix(p, "/v1/") && v1Groups[seg]
}

// cloudOnly are OpenAI services that keep state in OpenAI's cloud; a local
// server has nothing to offer for them.
var cloudOnly = map[string]string{
	"files": "file storage", "uploads": "file uploads", "batches": "the Batch API",
	"vector_stores": "vector stores", "fine_tuning": "fine-tuning", "fine-tunes": "fine-tuning",
	"assistants": "the Assistants API", "threads": "the Assistants API", "moderations": "moderation",
	"evals": "evals", "graders": "graders", "containers": "code containers", "chatkit": "ChatKit",
	"videos": "video generation", "organization": "organization admin", "projects": "project admin",
	"admin": "organization admin", "agents": "hosted agents", "skills": "skills", "vaults": "credential vaults",
	"webhook_endpoints": "webhooks", "webhook_event_types": "webhooks", "decisions": "decisions",
	"content_provenance_checks": "content provenance checks", "safety": "safety reviews", "live": "the Live API",
	"audio/voices": "custom voices", "audio/voice_consents": "custom voices",
	"realtime/calls": "realtime phone and WebRTC calls", "realtime/translations": "realtime translation",
}

// apiError is an error answered in OpenAI's shape:
// {"error": {"message", "type", "param", "code"}}.
type apiError struct {
	status int
	code   string
	param  string
	msg    string
	// retryAfter, in seconds, goes out as Retry-After when set.
	retryAfter int
}

func (e *apiError) Error() string { return e.msg }

func apiErrf(status int, code, format string, a ...any) *apiError {
	return &apiError{status: status, code: code, msg: fmt.Sprintf(format, a...)}
}

// statusClientGone marks an apiError for a request whose client left: there
// is nobody to answer, so write sends nothing.
const statusClientGone = 499

func (e *apiError) write(w http.ResponseWriter) {
	if e.status == statusClientGone {
		return
	}
	if e.retryAfter > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(e.retryAfter))
	}
	WriteAPIError(w, e.status, e.code, e.param, e.msg)
}

// apiErrType is the error's "type" in OpenAI's shape.
func apiErrType(status int, code string) string {
	switch {
	case status == http.StatusForbidden:
		return "permission_error"
	case code == "insufficient_quota":
		return "insufficient_quota"
	case status == http.StatusTooManyRequests:
		return "rate_limit_error"
	case status >= 500:
		return "server_error"
	}
	return "invalid_request_error"
}

func WriteAPIError(w http.ResponseWriter, status int, code, param, msg string) {
	e := map[string]any{"message": msg, "type": apiErrType(status, code), "param": nil, "code": nil}
	if code != "" {
		e["code"] = code
	}
	if param != "" {
		e["param"] = param
	}
	h := w.Header()
	h.Del("Content-Length")
	h.Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{"error": e})
}

// apiErrorWriter turns the plain-text errors that shared code writes with
// http.Error (and text errors from upstream servers) into OpenAI-style JSON.
// Once a streamed request's headers went out early (commitSSE, while its
// model loaded), any error written after is sent in-band instead.
type apiErrorWriter struct {
	http.ResponseWriter
	wrote  bool
	status int
	buf    *bytes.Buffer // set while capturing an error
	// sse is the stream's shape (sseChat, sseResponses, sseMessages) once
	// commitSSE sent 200 and event-stream headers; inband is the status of
	// an error then sent in-band, inbandMsg its text.
	sse       string
	inband    int
	inbandMsg string
}

func (e *apiErrorWriter) WriteHeader(code int) {
	if e.wrote {
		if e.sse != "" && code >= 400 && e.buf == nil {
			e.status, e.buf = code, &bytes.Buffer{}
		}
		return
	}
	e.wrote = true
	if code >= 400 && strings.HasPrefix(e.Header().Get("Content-Type"), "text/plain") {
		e.status, e.buf = code, &bytes.Buffer{}
		return
	}
	e.ResponseWriter.WriteHeader(code)
}

func (e *apiErrorWriter) Write(b []byte) (int, error) {
	if !e.wrote {
		e.WriteHeader(http.StatusOK)
	}
	if e.buf != nil {
		if e.buf.Len() < 64<<10 {
			e.buf.Write(b)
		}
		return len(b), nil
	}
	return e.ResponseWriter.Write(b)
}

func (e *apiErrorWriter) Flush() {
	if e.buf != nil {
		return
	}
	if f, ok := e.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Unwrap lets http.ResponseController (the WebSocket proxy) reach the
// connection.
func (e *apiErrorWriter) Unwrap() http.ResponseWriter { return e.ResponseWriter }

// commitSSE sends 200 and event-stream headers before the answer is known,
// so a streamed request waiting for its model can get keep-alive comments.
func (e *apiErrorWriter) commitSSE(kind string) {
	if e.wrote {
		return
	}
	h := e.Header()
	h.Del("Content-Length")
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	e.ResponseWriter.WriteHeader(http.StatusOK)
	e.wrote, e.sse = true, kind
}

func (e *apiErrorWriter) finish() {
	if e.buf == nil {
		return
	}
	if e.sse != "" {
		ae := openAIError(e.status, e.buf.Bytes())
		if ae.code == "" && ae.status == http.StatusNotFound && strings.Contains(ae.msg, "model") {
			ae.code = "model_not_found"
		}
		e.inband, e.inbandMsg = ae.status, ae.msg
		writeInbandError(e.ResponseWriter, e.sse, ae)
		return
	}
	msg := strings.TrimSpace(e.buf.String())
	if msg == "" {
		msg = http.StatusText(e.status)
	}
	code := ""
	switch e.status {
	case http.StatusNotFound:
		if strings.Contains(msg, "model") {
			code = "model_not_found"
		}
	case http.StatusRequestEntityTooLarge:
		code = "request_too_large"
	}
	WriteAPIError(e.ResponseWriter, e.status, code, "", msg)
}

// Event-stream shapes, for an error sent in-band after the headers.
const (
	sseChat      = "chat"      // chat completions, completions: data: {"error": …}, then data: [DONE]
	sseResponses = "responses" // Responses: an error event
	sseMessages  = "messages"  // Anthropic Messages: an error event
)

// writeInbandError ends an event stream with e, the way its clients read
// errors there.
func writeInbandError(w io.Writer, kind string, e *apiError) {
	switch kind {
	case sseResponses:
		writeUpEvent(w, upData("error", map[string]any{"type": "error", "code": nilIfEmpty(e.code), "message": e.msg, "param": nilIfEmpty(e.param)}))
	case sseMessages:
		typ := "api_error"
		switch e.status {
		case http.StatusBadRequest:
			typ = "invalid_request_error"
		case http.StatusUnauthorized:
			typ = "authentication_error"
		case http.StatusForbidden:
			typ = "permission_error"
		case http.StatusNotFound:
			typ = "not_found_error"
		case http.StatusTooManyRequests:
			typ = "rate_limit_error"
		case http.StatusServiceUnavailable:
			typ = "overloaded_error"
		}
		writeUpEvent(w, upData("error", map[string]any{"type": "error", "error": map[string]any{"type": typ, "message": e.msg}}))
	default:
		writeUpEvent(w, upData("", map[string]any{"error": map[string]any{"message": e.msg, "type": apiErrType(e.status, e.code),
			"param": nilIfEmpty(e.param), "code": nilIfEmpty(e.code)}}))
		writeUpEvent(w, upEvent{data: "[DONE]"})
	}
}

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// statRoute names the model work a /v1 request asks for, as the dashboard
// counts it; "" for everything else (listing models, stored objects, health).
func statRoute(r *http.Request) string {
	p, post, wsock := r.URL.Path, r.Method == http.MethodPost, IsWebSocket(r)
	switch {
	case wsock && p == "/v1/responses":
		return "responses"
	case wsock && p == "/v1/realtime":
		return "realtime"
	case !post:
		return ""
	case p == "/v1/chat/completions":
		return "chat"
	case p == "/v1/completions":
		return "completions"
	case p == "/v1/responses" || p == "/v1/responses/compact":
		return "responses"
	case p == "/v1/embeddings":
		return "embeddings"
	case p == "/v1/rerank" || p == "/v1/reranking":
		return "rerank"
	case p == "/v1/messages":
		return "messages"
	case p == "/v1/images/generations" || p == "/v1/images/edits" || p == "/v1/images/variations":
		return "images"
	case p == "/v1/audio/speech":
		return "speech"
	case p == "/v1/audio/transcriptions" || p == "/v1/audio/translations":
		return "transcriptions"
	}
	return ""
}

type apiKeyCtxKey struct{}

// requestKey is the key a /v1 request was let in with (Key "" without keys).
func requestKey(r *http.Request) config.APIKey {
	k, _ := r.Context().Value(apiKeyCtxKey{}).(config.APIKey)
	return k
}

func sameOrigin(origin, host string) bool {
	return strings.EqualFold(origin, "http://"+host) || strings.EqualFold(origin, "https://"+host)
}

func IsWebSocket(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

// wsKeyProtocol carries the key of a browser's WebSocket, which can't set
// headers: OpenAI's Realtime API reads it from Sec-WebSocket-Protocol.
const wsKeyProtocol = "openai-insecure-api-key."

func websocketProtocols(r *http.Request) []string {
	var out []string
	for _, v := range r.Header.Values("Sec-WebSocket-Protocol") {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// presentedKeys are the keys r sends, the ways OpenAI-style clients send one:
// Authorization: Bearer (OpenAI), x-api-key (Anthropic), api-key (Azure) or a
// WebSocket subprotocol.
func presentedKeys(r *http.Request) []string {
	var sent []string
	if a := r.Header.Get("Authorization"); a != "" {
		if scheme, tok, ok := strings.Cut(a, " "); ok && strings.EqualFold(scheme, "Bearer") {
			sent = append(sent, strings.TrimSpace(tok))
		}
	}
	for _, name := range []string{"X-Api-Key", "Api-Key"} {
		if v := r.Header.Get(name); v != "" {
			sent = append(sent, strings.TrimSpace(v))
		}
	}
	for _, p := range websocketProtocols(r) {
		if k, ok := strings.CutPrefix(p, wsKeyProtocol); ok {
			sent = append(sent, k)
		}
	}
	return sent
}

// EphemeralKey is a realtime client secret: a short-lived key a browser uses
// for /v1/realtime instead of a real one.
type EphemeralKey struct {
	Expires time.Time
	model   string
	owner   string // keyID of the key that made it; "" without keys
}

// allowMethods answers 405 unless r uses one of methods.
func allowMethods(w http.ResponseWriter, r *http.Request, methods ...string) bool {
	if slices.Contains(methods, r.Method) {
		return true
	}
	w.Header().Set("Allow", strings.Join(methods, ", "))
	WriteAPIError(w, http.StatusMethodNotAllowed, "method_not_allowed", "", fmt.Sprintf("%s %s isn't supported; use %s", r.Method, r.URL.Path, strings.Join(methods, " or ")))
	return false
}

func readAPIBody(w http.ResponseWriter, r *http.Request, limit int64) ([]byte, *apiError) {
	r.Body = http.MaxBytesReader(w, r.Body, limit)
	b, err := io.ReadAll(r.Body)
	var tooBig *http.MaxBytesError
	switch {
	case errors.As(err, &tooBig):
		return nil, apiErrf(http.StatusRequestEntityTooLarge, "request_too_large", "the request is over %d MB", limit>>20)
	case err != nil:
		return nil, apiErrf(http.StatusBadRequest, "", "reading the request: %v", err)
	}
	return b, nil
}

type V1Model struct {
	ID      string `json:"id"`
	Object  string `json:"object"`
	Created int64  `json:"created"`
	OwnedBy string `json:"owned_by"`
	// State is loaded, loading or unloaded, with load on request on.
	State string `json:"state,omitempty"`
}

func modelOf(inst *supervisor.Instance) V1Model {
	var created int64
	if t := inst.StartedAt(); !t.IsZero() {
		created = t.Unix()
	}
	return V1Model{ID: inst.Conf.Name, Object: "model", Created: created, OwnedBy: "ai-hub"}
}

// readyErr says why inst can't take a request now; nil when it can.
func readyErr(inst *supervisor.Instance) *apiError {
	st := inst.Status()
	switch st.State {
	case supervisor.StateRunning:
		return nil
	case supervisor.StateStarting, supervisor.StateRestarting:
		return apiErrf(http.StatusServiceUnavailable, "model_not_ready", "%s is starting (loading its model); try again in a moment", st.Name)
	case supervisor.StateUnhealthy:
		return apiErrf(http.StatusServiceUnavailable, "model_not_ready", "%s isn't answering its health checks; try again in a moment", st.Name)
	case supervisor.StateCrashed:
		msg := st.Name + " has crashed"
		if st.LastError != "" {
			msg += " (" + st.LastError + ")"
		}
		return apiErrf(http.StatusServiceUnavailable, "model_not_ready", "%s; see its log on the Instances page", msg)
	}
	return apiErrf(http.StatusNotFound, "model_not_found", "%s is stopped; start it on the Instances page", st.Name)
}

// Vars so tests can shorten them: a streamed request that has waited
// KeepAliveAfter for its model gets its headers and then a comment every
// KeepAliveEvery, so clients and proxies (nginx's 60 s) don't give up.
var (
	KeepAliveAfter = 2 * time.Second
	KeepAliveEvery = 5 * time.Second
)

// ForwardLlama posts body to path on inst's llama-server and relays the
// answer. A "stream": true body is relayed as it arrives (SSE). The client's
// context makes a disconnect (closed tab, agent timeout) cancel the upstream
// request, so llama-server stops generating instead of keeping its slot busy
// for an answer nobody will read. Wall-clock time is reported in
// X-AI-Hub-Elapsed-Ms (set before WriteHeader so it's delivered).
func ForwardLlama(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance, path string, body []byte) {
	if p := remoteImageProblem(body); p != "" {
		http.Error(w, p, http.StatusBadRequest)
		return
	}
	noteModel(r.Context(), inst.Conf.Name)
	var probe struct {
		Stream bool `json:"stream"`
	}
	_ = json.Unmarshal(body, &probe)
	start := time.Now()
	req, err := http.NewRequestWithContext(r.Context(), http.MethodPost, inst.BaseURL()+path, bytes.NewReader(body))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	wait := inst.UpstreamTimeout()
	resp, err := llm.ClientWithTimeout(wait).Do(req)
	if err != nil {
		var ue *url.Error
		if r.Context().Err() == nil && errors.As(err, &ue) && ue.Timeout() {
			http.Error(w, fmt.Sprintf("%s didn't start answering within %s; for longer non-streamed answers raise --timeout in its extra_args, or use \"stream\": true", inst.Conf.Name, wait), http.StatusGatewayTimeout)
			return
		}
		http.Error(w, "proxying to llama-server: "+err.Error(), http.StatusBadGateway)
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

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		http.Error(w, "reading llama-server response: "+err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(data)
}
