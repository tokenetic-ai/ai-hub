package openaiapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/funnel"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func (ws *V1API) NewV1Mux() *http.ServeMux {
	m := http.NewServeMux()
	m.HandleFunc("/v1/health", ws.handleV1Health)
	m.HandleFunc("/v1/models", ws.handleV1Models)
	m.HandleFunc("/v1/models/", ws.handleV1Model)
	for _, p := range LlamaRoutes {
		m.HandleFunc(p, ws.handleV1Llama)
	}
	m.HandleFunc("/v1/chat/completions", ws.handleV1Chat)
	m.HandleFunc("/v1/chat/completions/", ws.handleV1ChatStored)
	m.HandleFunc("/v1/completions", ws.handleV1Completions)
	m.HandleFunc("/v1/embeddings", ws.handleV1Embeddings)
	m.HandleFunc("/v1/responses", ws.handleV1Responses)
	m.HandleFunc("/v1/responses/", ws.handleV1ResponseSub)
	m.HandleFunc("/v1/conversations", ws.handleV1Conversations)
	m.HandleFunc("/v1/conversations/", ws.handleV1Conversations)
	m.HandleFunc("/v1/realtime/client_secrets", ws.handleV1ClientSecrets)
	m.HandleFunc("/v1/realtime/sessions", ws.handleV1ClientSecrets)
	m.HandleFunc("/v1/realtime/transcription_sessions", ws.handleV1ClientSecrets)
	m.HandleFunc("/v1/images/generations", ws.handleV1Images)
	m.HandleFunc("/v1/images/edits", ws.handleV1ImageEdits)
	m.HandleFunc("/v1/images/variations", ws.handleV1ImageVariations)
	m.HandleFunc("/v1/images/files/", ws.handleV1ImageFile)
	m.HandleFunc("/v1/audio/speech", ws.handleV1Speech)
	m.HandleFunc("/v1/audio/transcriptions", ws.handleV1Transcriptions)
	m.HandleFunc("/v1/audio/translations", ws.handleV1Translations)
	m.HandleFunc("/v1/realtime", ws.handleV1Realtime)
	m.HandleFunc("/", ws.handleV1Unknown)
	return m
}

// ServeV1 is the OpenAI-compatible API. It keeps the dashboard's protections
// (known Host names, no cross-site requests) except for the web pages listed
// in cors_origins, and asks for an API key when api_keys has any. A request
// from the internet (through Funnel) always needs a key; it counts against
// the cap on requests from the internet, and wrong keys against its address.
func (ws *V1API) ServeV1(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	pub, ip := funnel.PublicFrom(r)
	mw := &meterWriter{ResponseWriter: w, noCount: !generates(r)}
	ew := &apiErrorWriter{ResponseWriter: mw}
	var key config.APIKey
	served := false
	info := &reqInfo{src: supervisor.SrcLAN}
	if pub {
		info.src = supervisor.SrcInternet
	}
	route := statRoute(r)
	defer func() {
		ew.finish()
		if ew.inband != 0 {
			// The error went in-band after an early 200 (a streamed request
			// that waited for its model): count it as what it was.
			mw.status, mw.errBody = ew.inband, []byte(ew.inbandMsg)
		}
		in, out := mw.in+info.in.Load(), mw.out+info.out.Load()
		if served && key.Key != "" {
			ws.Usage.Record(KeyID(key.Key), in, out, ws.Usage.Now())
		}
		if route != "" {
			ws.recordV1(r, route, pub, start, mw, info, in, out)
		}
		if pub {
			status := mw.status
			if status == 0 && IsWebSocket(r) {
				status = http.StatusSwitchingProtocols
			}
			who := "-"
			if key.Key != "" {
				who = strconv.Quote(key.Label())
			}
			log.Printf("[public] %s key=%s %s %q %d %s in=%d out=%d", ip, who, r.Method, r.URL.Path, status, time.Since(start).Round(time.Millisecond), in, out)
		}
	}()
	h := w.Header()
	h.Set("X-Request-Id", "req_"+randHex(12))
	h.Add("Vary", "Origin")
	origin := r.Header.Get("Origin")
	cors := origin != "" && ws.corsAllowed(origin)
	if cors {
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Access-Control-Expose-Headers", "X-Request-Id, X-AI-Hub-Elapsed-Ms")
	}
	foreign := origin != "" && !cors && !sameOrigin(origin, r.Host)
	if r.Method == http.MethodOptions {
		if foreign {
			WriteAPIError(ew, http.StatusForbidden, "origin_not_allowed", "", fmt.Sprintf("web pages from %s may not call this API; an admin can allow it in Settings, Network and internet (web pages allowed to call /v1)", origin))
			return
		}
		h.Set("Allow", "GET, POST, DELETE, OPTIONS")
		h.Set("Access-Control-Allow-Methods", "GET, POST, DELETE, OPTIONS")
		if rh := r.Header.Get("Access-Control-Request-Headers"); rh != "" {
			h.Set("Access-Control-Allow-Headers", rh)
		}
		h.Set("Access-Control-Max-Age", "600")
		ew.WriteHeader(http.StatusNoContent)
		return
	}
	if pub {
		if e := ws.Limits.blocked(ip, start); e != nil {
			e.write(ew)
			return
		}
	}
	keys := ws.ApiKeyList()
	noKeys := len(keys) == 0
	var keyOK bool
	key, keyOK = matchKey(r, keys)
	if !keyOK && !noKeys && r.URL.Path == "/v1/realtime" {
		// A client secret works while the key that made it is still set.
		if ek, ok := ws.ephemeralFor(r); ok {
			key, keyOK = keyByID(keys, ek.owner)
		}
	}
	// Picture links can't be guessed, so like OpenAI's they need no key, and
	// no known Host either: apps fetch them as plain URLs. /health is public
	// like llama-server's, for monitors and container health checks.
	open := (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		(strings.HasPrefix(r.URL.Path, "/v1/images/files/") || r.URL.Path == "/v1/health")
	// Without keys, only known Host names: a DNS-rebinding page can't name
	// one. With keys, a key the caller knows is proof enough, and a caller
	// without one gets the 401 below.
	if !open && noKeys && !pub && !ws.HostOK(r.Host) {
		WriteAPIError(ew, http.StatusForbidden, "host_not_allowed", "", fmt.Sprintf("unrecognized host %q; an admin can add it in Settings, Network and internet (allowed_hosts)", r.Host))
		return
	}
	// Browsers send Origin with every POST and WebSocket; other pages may only
	// read, and can't see the answers without CORS headers.
	if foreign && (IsWebSocket(r) || (r.Method != http.MethodGet && r.Method != http.MethodHead)) {
		WriteAPIError(ew, http.StatusForbidden, "origin_not_allowed", "", fmt.Sprintf("web pages from %s may not call this API; an admin can allow it in Settings, Network and internet (web pages allowed to call /v1)", origin))
		return
	}
	if !open {
		switch {
		case pub && noKeys:
			WriteAPIError(ew, http.StatusUnauthorized, "invalid_api_key", "", "This server answers requests from the internet only with an API key, and it has none yet. Its owner can add one in Settings > OpenAI API.")
			return
		case !noKeys && !keyOK:
			if pub {
				ws.Limits.failed(ip, start)
			}
			WriteAPIError(ew, http.StatusUnauthorized, "invalid_api_key", "", "Incorrect API key provided. Send one of the keys set in Settings > OpenAI API as \"Authorization: Bearer <key>\".")
			return
		case keyOK && keyExpired(key, start):
			if pub {
				ws.Limits.failed(ip, start)
			}
			WriteAPIError(ew, http.StatusUnauthorized, "invalid_api_key", "", key.ExpiredMsg())
			return
		}
		if route != "" {
			if e := ws.quotaErr(key, ws.Usage.Now()); e != nil {
				e.write(ew)
				return
			}
		}
		release, e := ws.Limits.admit(key, pub, ws.publicCap(), start)
		if e != nil {
			e.write(ew)
			return
		}
		defer release()
		served = true
		if route != "" {
			defer ws.Mgr.Stats.Begin()()
		}
		ctx := context.WithValue(r.Context(), apiKeyCtxKey{}, key)
		r = r.WithContext(context.WithValue(ctx, reqInfoKey{}, info))
	}
	ws.V1.ServeHTTP(ew, r)
}

// recordV1 counts a /v1 request for the dashboard.
func (ws *V1API) recordV1(r *http.Request, route string, pub bool, start time.Time, mw *meterWriter, info *reqInfo, in, out int64) {
	status := mw.status
	if status == 0 {
		status = http.StatusOK
		if IsWebSocket(r) {
			status = http.StatusSwitchingProtocols
		}
	}
	src := supervisor.SrcLAN
	if pub {
		src = supervisor.SrcInternet
	}
	// Time spent waiting for the model to load counts apart: TTFT and the
	// duration start after it.
	wait := info.waitMs.Load()
	ttft := int64(-1)
	if !mw.first.IsZero() {
		ttft = max(0, mw.first.Sub(start).Milliseconds()-wait)
	}
	rec := supervisor.StatRec{At: start, Source: src, Route: route, Model: info.modelName(), Outcome: supervisor.OutcomeOf(status),
		DurMs: max(0, time.Since(start).Milliseconds()-wait), TTFTMs: ttft, In: in, Out: out, Cached: mw.cached, GenMs: mw.genMs, WaitMs: wait}
	if rec.Outcome == supervisor.OutcomeError {
		rec.ErrMsg = fmt.Sprintf("%d %s", status, errText(mw.errBody))
	}
	ws.Mgr.Stats.Record(rec)
}

func (ws *V1API) publicCap() int {
	ws.Cfg.Mu.RLock()
	defer ws.Cfg.Mu.RUnlock()
	return ws.Cfg.PublicAPI.MaxConcurrentOrDefault()
}

func (ws *V1API) corsAllowed(origin string) bool {
	origin = strings.ToLower(origin)
	ws.Cfg.Mu.RLock()
	defer ws.Cfg.Mu.RUnlock()
	return slices.Contains(ws.Cfg.CORSOrigins, "*") || slices.Contains(ws.Cfg.CORSOrigins, origin)
}

func (ws *V1API) ApiKeyList() []config.APIKey {
	ws.Cfg.Mu.RLock()
	defer ws.Cfg.Mu.RUnlock()
	return ws.Cfg.APIKeys
}

func (ws *V1API) HasAPIKeys() bool { return len(ws.ApiKeyList()) > 0 }

// ephemeralFor finds a valid client secret among the keys r sends.
func (ws *V1API) ephemeralFor(r *http.Request) (EphemeralKey, bool) {
	for _, k := range presentedKeys(r) {
		if v, ok := ws.Ephemeral.Load(k); ok {
			if ek := v.(EphemeralKey); time.Now().Before(ek.Expires) {
				return ek, true
			}
			ws.Ephemeral.Delete(k)
		}
	}
	return EphemeralKey{}, false
}

// handleV1ClientSecrets makes a realtime client secret (and answers the older
// /realtime/sessions and /realtime/transcription_sessions the same way):
// valid for /v1/realtime for 10 minutes, or expires_after.seconds (10-7200).
func (ws *V1API) handleV1ClientSecrets(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	body, aerr := readBodyMap(w, r)
	if aerr != nil {
		aerr.write(w)
		return
	}
	secs := 600
	if ea, ok := body["expires_after"].(map[string]any); ok {
		if f, ok := ea["seconds"].(float64); ok {
			if f < 10 || f > 7200 {
				WriteAPIError(w, http.StatusBadRequest, "", "expires_after.seconds", "expires_after.seconds must be between 10 and 7200")
				return
			}
			secs = int(f)
		}
	}
	session, _ := body["session"].(map[string]any)
	legacy := r.URL.Path != "/v1/realtime/client_secrets"
	if legacy {
		session = body
	}
	if session == nil {
		session = map[string]any{}
	}
	typ, _ := session["type"].(string)
	if typ == "" {
		typ = "realtime"
		if r.URL.Path == "/v1/realtime/transcription_sessions" {
			typ = "transcription"
		}
	}
	model, _ := session["model"].(string)
	if inst := ws.findInstance(model); inst == nil {
		model = ""
	} else if !keyAllows(r.Context(), inst.Conf.Name) {
		noAccess(model).write(w)
		return
	}
	now := time.Now()
	ws.Ephemeral.Range(func(k, v any) bool {
		if now.After(v.(EphemeralKey).Expires) {
			ws.Ephemeral.Delete(k)
		}
		return true
	})
	value := "ek_" + randHex(24)
	expires := now.Add(time.Duration(secs) * time.Second)
	owner := ""
	if k := requestKey(r); k.Key != "" {
		owner = KeyID(k.Key)
	}
	ws.Ephemeral.Store(value, EphemeralKey{Expires: expires, model: model, owner: owner})
	out := map[string]any{}
	for k, v := range session {
		out[k] = v
	}
	out["id"], out["type"], out["object"] = "sess_"+randHex(12), typ, "realtime.session"
	secret := map[string]any{"value": value, "expires_at": expires.Unix()}
	if legacy {
		out["client_secret"] = secret
		httpx.WriteJSON(w, http.StatusOK, out)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"value": value, "expires_at": expires.Unix(), "session": out})
}

// listedModel is a model as /v1/models shows it: with load on request on,
// with its state, so a client can tell a model that loads first.
func (ws *V1API) listedModel(inst *supervisor.Instance, onDemand bool) V1Model {
	m := modelOf(inst)
	if onDemand {
		switch inst.State() {
		case supervisor.StateRunning, supervisor.StateUnhealthy:
			m.State = "loaded"
		case supervisor.StateStarting, supervisor.StateRestarting:
			m.State = "loading"
		default:
			m.State = "unloaded"
		}
	}
	return m
}

// handleV1Health answers like llama-server's /health: 200 {"status":"ok"}
// while the manager runs. With ?model=<name> it is that model's readiness:
// 200 when it is running, 503 while it loads or after a crash, 404 when it
// is stopped or unknown. With load on request on, a model that a request
// would get (loaded first if need be) answers 200 with "loaded".
func (ws *V1API) handleV1Health(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	if name := r.URL.Query().Get("model"); name != "" {
		inst := ws.findInstance(name)
		if inst == nil {
			WriteAPIError(w, http.StatusNotFound, "model_not_found", "model", fmt.Sprintf("The model `%s` does not exist", name))
			return
		}
		if ws.Mgr.Cfg.OnDemandParams().Enabled && ws.Mgr.Sched.Usable(inst) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "loaded": inst.State() == supervisor.StateRunning})
			return
		}
		if e := readyErr(inst); e != nil {
			e.write(w)
			return
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// handleV1Models lists the models the key may use; each one's id is its
// name. Those are the running ones, and with load on request on also those
// a request loads first.
func (ws *V1API) handleV1Models(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	od := ws.Mgr.Cfg.OnDemandParams().Enabled
	models := []V1Model{}
	for _, inst := range ws.Mgr.Instances() {
		if ws.Mgr.Sched.Usable(inst) && keyAllows(r.Context(), inst.Conf.Name) {
			models = append(models, ws.listedModel(inst, od))
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"object": "list", "data": models})
}

func (ws *V1API) handleV1Model(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodGet, http.MethodHead) {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/v1/models/")
	inst := ws.Mgr.Get(id)
	if (inst == nil && keyRestricted(r.Context())) || (inst != nil && !keyAllows(r.Context(), id)) {
		noAccess(id).write(w)
		return
	}
	if inst == nil || !ws.Mgr.Sched.Usable(inst) {
		WriteAPIError(w, http.StatusNotFound, "model_not_found", "model", fmt.Sprintf("The model `%s` does not exist or isn't running", id))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, ws.listedModel(inst, ws.Mgr.Cfg.OnDemandParams().Enabled))
}

// runningNames lists the models the request's key may use: the running
// ones, and with load on request on those loaded when asked for.
func (ws *V1API) runningNames(ctx context.Context) string {
	var names []string
	for _, inst := range ws.Mgr.Instances() {
		if ws.Mgr.Sched.Usable(inst) && keyAllows(ctx, inst.Conf.Name) {
			names = append(names, inst.Conf.Name)
		}
	}
	if len(names) == 0 {
		return "none"
	}
	return strings.Join(names, ", ")
}

// findInstance matches name exactly, then ignoring case.
func (ws *V1API) findInstance(name string) *supervisor.Instance {
	if name == "" {
		return nil
	}
	if inst := ws.Mgr.Get(name); inst != nil {
		return inst
	}
	for _, inst := range ws.Mgr.Instances() {
		if strings.EqualFold(inst.Conf.Name, name) {
			return inst
		}
	}
	return nil
}

func (ws *V1API) defaultModel() string {
	ws.Cfg.Mu.RLock()
	defer ws.Cfg.Mu.RUnlock()
	return ws.Cfg.DefaultModel
}

// llamaInstance finds the llama-server a request's "model" names. An
// unknown or missing name goes to the fallback model when one is set. Only
// models the request's key may use are found, and only ones that would
// serve: running, or (load on request) starting or loaded when asked for.
// It doesn't wait or load: holdModel does, after the request is checked.
func (ws *V1API) llamaInstance(ctx context.Context, name string) (*supervisor.Instance, *apiError) {
	inst := ws.findInstance(name)
	if inst != nil && !keyAllows(ctx, inst.Conf.Name) {
		return nil, noAccess(name)
	}
	defer func() {
		if inst != nil {
			noteModel(ctx, inst.Conf.Name)
		}
	}()
	if inst == nil {
		dm := ws.defaultModel()
		switch {
		case dm != "" && !keyAllows(ctx, dm):
			if name == "" {
				return nil, &apiError{status: http.StatusBadRequest, param: "model", msg: "you must provide a model parameter: the name of a running instance (GET /v1/models lists them)"}
			}
			return nil, noAccess(name)
		case dm != "":
			if inst = ws.Mgr.Get(dm); inst == nil {
				return nil, apiErrf(http.StatusNotFound, "model_not_found", "the fallback model %s (Settings > OpenAI API) doesn't exist", dm)
			}
		case name == "":
			return nil, &apiError{status: http.StatusBadRequest, param: "model", msg: "you must provide a model parameter: the name of a running instance (GET /v1/models lists them)"}
		case keyRestricted(ctx):
			return nil, noAccess(name)
		default:
			return nil, &apiError{status: http.StatusNotFound, code: "model_not_found", param: "model", msg: fmt.Sprintf(
				"The model `%s` does not exist or isn't running here. Running models: %s. To answer requests for other model names, pick a fallback model in Settings > OpenAI API.", name, ws.runningNames(ctx))}
		}
	}
	switch inst.Conf.Role {
	case config.RoleImageGen:
		return nil, apiErrf(http.StatusBadRequest, "model_not_supported", "%s makes images; send its requests to /v1/images/generations", inst.Conf.Name)
	case config.RoleSpeech:
		return nil, apiErrf(http.StatusBadRequest, "model_not_supported", "%s reads text aloud; send its requests to /v1/audio/speech", inst.Conf.Name)
	}
	if !ws.Mgr.Sched.Usable(inst) {
		return nil, readyErr(inst)
	}
	return inst, nil
}

// useLlama is llamaInstance and holdModel in one, for requests with nothing
// to check in between.
func (ws *V1API) useLlama(w http.ResponseWriter, r *http.Request, name, sse string) (*supervisor.Instance, func(), *apiError) {
	inst, aerr := ws.llamaInstance(r.Context(), name)
	if aerr != nil {
		return nil, nil, aerr
	}
	release, aerr := ws.holdModel(w, r, inst, sse)
	if aerr != nil {
		return nil, nil, aerr
	}
	return inst, release, nil
}

// holdModel reserves inst for the request until release is called, after
// the answer is relayed. An on-request model that isn't loaded is loaded
// first (load on request), making room if need be; the request waits up to
// on_demand.load_timeout. A streamed request (sse names its shape) that
// waits longer than keepAliveAfter gets 200 with event-stream headers and a
// ": loading …" comment every keepAliveEvery, which OpenAI's SDKs skip;
// an error after that is sent in-band. Others wait without a byte.
func (ws *V1API) holdModel(w http.ResponseWriter, r *http.Request, inst *supervisor.Instance, sse string) (func(), *apiError) {
	ctx := r.Context()
	src := infoFrom(ctx).src
	if src == "" {
		src = supervisor.SrcLAN
	}
	ew, _ := w.(*apiErrorWriter)
	if sse == "" || ew == nil || ew.wrote || !ws.Mgr.Cfg.OnDemandParams().Enabled {
		release, err := ws.useModel(ctx, inst, src, nil)
		if err != nil {
			return nil, ws.useErr(ctx, inst, err)
		}
		return release, nil
	}
	type result struct {
		release func()
		err     error
	}
	done := make(chan result, 1)
	var mu sync.Mutex
	text := ""
	go func() {
		rel, err := ws.useModel(ctx, inst, src, func(s supervisor.LoadStatus) {
			mu.Lock()
			text = s.Text
			mu.Unlock()
		})
		done <- result{rel, err}
	}()
	t := time.NewTimer(KeepAliveAfter)
	defer t.Stop()
	for {
		select {
		case res := <-done:
			if res.err != nil {
				return nil, ws.useErr(ctx, inst, res.err)
			}
			return res.release, nil
		case <-t.C:
			ew.commitSSE(sse)
			mu.Lock()
			line := text
			mu.Unlock()
			if line == "" {
				line = "loading " + inst.Conf.Name
			}
			line = strings.NewReplacer("\r", " ", "\n", " ").Replace(line)
			_, _ = io.WriteString(ew, ": "+line+"\n\n")
			ew.Flush()
			t.Reset(KeepAliveEvery)
		}
	}
}

// useModel is sched.Use for a /v1 request: the time it waited, also when
// the wait failed, goes to the request's statistics.
func (ws *V1API) useModel(ctx context.Context, inst *supervisor.Instance, src string, progress func(supervisor.LoadStatus)) (func(), error) {
	begin := time.Now()
	release, waited, err := ws.Mgr.Sched.Use(ctx, inst, src, progress)
	if err != nil {
		waited = time.Since(begin)
	}
	infoFrom(ctx).waitMs.Add(supervisor.WaitMs(waited))
	return release, err
}

// useErr answers a request whose model couldn't be had (sched.Use failed).
func (ws *V1API) useErr(ctx context.Context, inst *supervisor.Instance, err error) *apiError {
	var (
		notUsable *supervisor.NotUsableError
		noRoom    *supervisor.NoRoomError
		failed    *supervisor.LoadFailedError
		timeout   *supervisor.LoadTimeoutError
		crowd     *supervisor.TooManyWaitingError
	)
	notReady := func() *apiError { return apiErrf(http.StatusServiceUnavailable, "model_not_ready", "%s", err.Error()) }
	switch {
	case errors.As(err, &notUsable):
		return readyErr(inst)
	case errors.As(err, &noRoom), errors.As(err, &failed):
		return notReady()
	case errors.As(err, &timeout), errors.As(err, &crowd):
		e := notReady()
		e.retryAfter = 10
		if left := ws.Mgr.Status(inst).LoadingETASec; left != nil && *left > 10 {
			e.retryAfter = int(*left)
		}
		return e
	case ctx.Err() != nil:
		return apiErrf(statusClientGone, "", "the request was cancelled while %s loaded", inst.Conf.Name)
	}
	// Stopped by an admin, shutting down, changed or removed meanwhile.
	return notReady()
}

// handleV1Llama forwards a llama-server route (messages, count_tokens,
// rerank) to the instance its body names.
func (ws *V1API) handleV1Llama(w http.ResponseWriter, r *http.Request) {
	if !allowMethods(w, r, http.MethodPost) {
		return
	}
	body, aerr := readAPIBody(w, r, MaxAPIBody)
	if aerr != nil {
		aerr.write(w)
		return
	}
	var probe struct {
		Model  any  `json:"model"`
		Stream bool `json:"stream"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		WriteAPIError(w, http.StatusBadRequest, "", "", "We could not parse the JSON body of your request: "+err.Error())
		return
	}
	name, _ := probe.Model.(string)
	sse := ""
	if probe.Stream && r.URL.Path == "/v1/messages" {
		sse = sseMessages
	}
	inst, release, aerr := ws.useLlama(w, r, name, sse)
	if aerr != nil {
		aerr.write(w)
		return
	}
	defer release()
	relayLlama(w, r, inst, r.URL.Path, body, relayTx{})
}

func (ws *V1API) handleV1Unknown(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/v1/")
	seg, _, _ := strings.Cut(rest, "/")
	what, cloud := cloudOnly[seg]
	for k, v := range cloudOnly {
		if strings.Contains(k, "/") && (rest == k || strings.HasPrefix(rest, k+"/")) {
			what, cloud, seg = v, true, k
		}
	}
	if cloud {
		WriteAPIError(w, http.StatusNotFound, "unsupported_endpoint", "", fmt.Sprintf(
			"AI Hub doesn't offer %s (/v1/%s): it is an OpenAI cloud service. It serves models, chat/completions, completions, responses, conversations, embeddings, rerank, messages, images, audio/speech, audio/transcriptions, audio/translations and realtime.", what, seg))
		return
	}
	WriteAPIError(w, http.StatusNotFound, "", "", fmt.Sprintf("Invalid URL (%s %s)", r.Method, r.URL.Path))
}

// speechOnLlama is true for a voice model that runs in llama-server.
func (ws *V1API) speechOnLlama(name string) bool {
	if ws.Speech == nil {
		return false
	}
	e, ok := ws.Speech.Pick(name)
	return ok && e.Name == name && e.Preset.Engine != config.EngineAudioCpp
}

// handleV1Realtime relays a Realtime API WebSocket (?model=) to llama-server's
// own /v1/realtime. Without a known model it goes to the fallback model, else
// the first running model that hears audio.
func (ws *V1API) handleV1Realtime(w http.ResponseWriter, r *http.Request) {
	if !IsWebSocket(r) {
		WriteAPIError(w, http.StatusBadRequest, "", "", "/v1/realtime takes a WebSocket connection")
		return
	}
	model := r.URL.Query().Get("model")
	if ek, ok := ws.ephemeralFor(r); ok && ws.findInstance(model) == nil && ek.model != "" {
		model = ek.model
	}
	inst, aerr := ws.realtimeInstance(r.Context(), model)
	if aerr != nil {
		aerr.write(w)
		return
	}
	noteModel(r.Context(), inst.Conf.Name)
	// Loaded before the upgrade, and held for the whole session.
	release, aerr := ws.holdModel(w, r, inst, "")
	if aerr != nil {
		aerr.write(w)
		return
	}
	defer release()
	target, err := url.Parse(inst.BaseURL())
	if err != nil {
		WriteAPIError(w, http.StatusInternalServerError, "", "", err.Error())
		return
	}
	offered := websocketProtocols(r)
	var keep []string
	for _, p := range offered {
		if !strings.HasPrefix(p, wsKeyProtocol) {
			keep = append(keep, p)
		}
	}
	rp := &httputil.ReverseProxy{
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			pr.Out.URL.Path, pr.Out.URL.RawPath = "/v1/realtime", ""
			for _, h := range []string{"Authorization", "X-Api-Key", "Api-Key", "Cookie", "Origin"} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Del("Sec-Websocket-Protocol")
			if len(keep) > 0 {
				pr.Out.Header.Set("Sec-WebSocket-Protocol", strings.Join(keep, ", "))
			}
		},
		// A browser that offered subprotocols drops a connection that picks
		// none; answer with the first it offered when llama-server picks none.
		ModifyResponse: func(resp *http.Response) error {
			if resp.StatusCode == http.StatusSwitchingProtocols && resp.Header.Get("Sec-WebSocket-Protocol") == "" && len(offered) > 0 {
				resp.Header.Set("Sec-WebSocket-Protocol", pickProtocol(offered))
			}
			return nil
		},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			WriteAPIError(w, http.StatusBadGateway, "", "", fmt.Sprintf("couldn't reach %s: %v", inst.Conf.Name, err))
		},
	}
	rp.ServeHTTP(w, r)
}

func (ws *V1API) realtimeInstance(ctx context.Context, name string) (*supervisor.Instance, *apiError) {
	if inst := ws.findInstance(name); inst != nil {
		if !keyAllows(ctx, inst.Conf.Name) {
			return nil, noAccess(name)
		}
		if inst.Conf.Role == config.RoleImageGen || (inst.Conf.Role == config.RoleSpeech && !ws.speechOnLlama(inst.Conf.Name)) {
			return nil, apiErrf(http.StatusBadRequest, "model_not_supported", "%s doesn't serve /v1/realtime: it doesn't run in llama-server", inst.Conf.Name)
		}
		if !ws.Mgr.Sched.Usable(inst) {
			return nil, readyErr(inst)
		}
		return inst, nil
	}
	return ws.audioInstance(ctx, "")
}
