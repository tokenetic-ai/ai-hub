package fakes

import (
	"cmp"
	"encoding/json"
	"fmt"
	"html"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake llama-server: TestMain sets fakeServerEnv
// for every child the tests spawn, so a Config whose ServerBin is the test
// binary launches runFakeServer instead of the test suite. Behaviour is chosen
// with --fake-* flags passed through the instance's extra_args.
const FakeServerEnv = "AI_HUB_FAKE_SERVER"

func fakeArg(args []string, name, def string) string {
	for i := 0; i < len(args)-1; i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return def
}

// RunFakeServer modes:
//
//	healthy            /health always 200
//	never-ready        /health always 503 (model still loading)
//	wedge-after-ready  first /health 200, later requests hang forever
//	slow-health        first /health 200, later requests take 2s
//	long-line          print a 200 KiB line, then "after-long-line", then healthy
//	ignore-term        ignore SIGTERM, otherwise healthy
//	crash-after        healthy, then exit 1 after --fake-crash-after (default 100ms)
//	oom                print an out-of-memory line while loading, exit 1
//	fit-warn           print --fit's "failed to fit params" warning, then healthy
//	fit-warn-crash     print that warning, then exit 1 while loading
//	oom-once           like oom the first time (no --fake-flag file yet; it
//	                   writes it), then healthy
//	unknown-arch       print llama.cpp's "unknown model architecture", exit 1
//
// --fake-load-delay <dur> makes /health answer 503 (loading) for that long
// after the start, like a model being loaded.
//
// VRAM (vram_test.go): `--version` prints a build number (fakeBuild, or
// AI_HUB_FAKE_BUILD). In the router's measure role
// (LLAMA_SERVER_CHILD_ROLE=measure) it prints the measurement line made from
// --fake-mem model=MiB,ctx=MiB,compute=MiB[,fail=msg][,old][,hang] (split over
// the GPUs in the visibility variable) and exits; "old" behaves like a build
// without the role (it starts serving), "hang" never answers. Without
// --fake-mem it prints nothing and exits. --fake-kfd <dir> writes
// <dir>/proc/<pid>/vram_<gpu_id> (gpu_ids from <dir>/topology) with those
// sizes while it runs.
//
// With --fake-reply-file <path> it also answers /v1/chat/completions with that
// file's text (streamed in small pieces every --fake-reply-delay, default
// 15ms, when asked to stream), /props and /tokenize, so the real UI can be
// pointed at it; a query plan request (planPrompt) gets fakeQueryPlan's
// answer after --fake-plan-delay, a passage's description request
// (docctx.go) fakePassageContext's after --fake-context-delay. With --fake-ctx <tokens> /props says that
// context and a chat request longer than it (about four bytes a token) is
// refused the way llama-server 0.8.0 refuses one (fakeOverflow).
// --fake-check '<json>' answers AI Hub's capability check as a FakeCheck.
// With --fake-hears <text> as well, /props says the model hears audio and
// /v1/audio/transcriptions answers with that text (the chat's microphone).
// --fake-tools <script.json> answers instead from a fakeToolScript: it calls
// tools and answers with their results (chattools_fake_test.go).
//
// --fake-embed <dims> serves /v1/embeddings and --fake-rerank /v1/rerank
// (fake_docs_test.go): vectors and scores from the words of the text.
func RunFakeServer(args []string) {
	if len(args) > 0 && (args[0] == "funnel" || args[0] == "status") {
		runFakeTailscale(args)
		return
	}
	if fakeArg(args, "--listen-port", "") != "" {
		runFakeSDServer(args)
		return
	}
	if conf := fakeArg(args, "--config", ""); conf != "" {
		runFakeAudioCpp(conf)
		return
	}
	if len(args) == 1 && args[0] == "--version" {
		build := os.Getenv("AI_HUB_FAKE_BUILD")
		if build == "" {
			build = strconv.Itoa(FakeBuild)
		}
		fmt.Fprintf(os.Stderr, "version: 0.8.1 (build %s, commit fake)\nbuilt with fake for test\n", build)
		return
	}
	mem := parseFakeMem(fakeArg(args, "--fake-mem", ""))
	if os.Getenv("LLAMA_SERVER_CHILD_ROLE") == "measure" && !mem.old {
		runFakeMeasure(mem)
		return
	}
	mode := fakeArg(args, "--fake-mode", "healthy")
	port := fakeArg(args, "--port", "0")
	pidDir := fakeArg(args, "--fake-pid-dir", "")
	termDelay, _ := time.ParseDuration(fakeArg(args, "--fake-term-delay", "0s"))

	sigCh := make(chan os.Signal, 1)
	if mode == "ignore-term" {
		signal.Ignore(syscall.SIGTERM)
	} else {
		signal.Notify(sigCh, syscall.SIGTERM)
	}
	go func() {
		<-sigCh
		if dir := fakeArg(args, "--fake-kfd", ""); dir != "" {
			_ = os.RemoveAll(filepath.Join(dir, "proc", strconv.Itoa(os.Getpid())))
		}
		if pidDir != "" {
			_ = os.WriteFile(filepath.Join(pidDir, strconv.Itoa(os.Getpid())+".term"), nil, 0o644)
		}
		time.Sleep(termDelay)
		os.Exit(0)
	}()
	// Written only once signal handling is set up, so tests that wait for the
	// pid file can rely on SIGTERM being observed.
	if pidDir != "" {
		_ = os.WriteFile(filepath.Join(pidDir, strconv.Itoa(os.Getpid())), nil, 0o644)
	}

	if mode == "unknown-arch" {
		// What a llama-server too old for the model prints.
		fmt.Fprintln(os.Stderr, "llama_model_load: error loading model: error loading model architecture: unknown model architecture: 'newarch'")
		os.Exit(1)
	}
	if mode == "crash-after" {
		d, _ := time.ParseDuration(fakeArg(args, "--fake-crash-after", "100ms"))
		go func() {
			time.Sleep(d)
			os.Exit(1)
		}()
	}

	if mode == "long-line" {
		fmt.Fprintln(os.Stderr, strings.Repeat("x", 200*1024))
		fmt.Fprintln(os.Stderr, "after-long-line")
	}
	if mode == "oom-once" {
		flag := fakeArg(args, "--fake-flag", "")
		if _, err := os.Stat(flag); err != nil {
			_ = os.WriteFile(flag, nil, 0o644)
			mode = "oom"
		}
	}
	switch mode {
	case "oom":
		fmt.Fprintln(os.Stderr, "load_tensors: loading model tensors, this can take a while...")
		fmt.Fprintln(os.Stderr, "ggml_backend_cuda_buffer_type_alloc_buffer: allocating 18944.00 MiB on device 0: cudaMalloc failed: out of memory")
		fmt.Fprintln(os.Stderr, "llama_model_load: error loading model: unable to allocate ROCm0 buffer")
		time.Sleep(50 * time.Millisecond)
		os.Exit(1)
	case "fit-warn", "fit-warn-crash":
		fmt.Fprintln(os.Stderr, "common_fit_params: failed to fit params to free device memory: n_gpu_layers already set by user to 99, abort")
		if mode == "fit-warn-crash" {
			time.Sleep(50 * time.Millisecond)
			os.Exit(1)
		}
	}
	if dir := fakeArg(args, "--fake-kfd", ""); dir != "" {
		writeFakeKFD(dir, mem)
	}

	var hits atomic.Int64
	loadDelay, _ := time.ParseDuration(fakeArg(args, "--fake-load-delay", "0s"))
	started := time.Now()
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, r *http.Request) {
		if time.Since(started) < loadDelay {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		n := hits.Add(1)
		switch mode {
		case "never-ready":
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		case "wedge-after-ready":
			if n > 1 {
				select {}
			}
		case "slow-health":
			if n > 1 {
				time.Sleep(2 * time.Second)
			}
		}
		w.WriteHeader(http.StatusOK)
	})
	fakeDocModels(mux, args)
	if script := fakeArg(args, "--fake-tools", ""); script != "" {
		fakeToolRepliesFromFile(mux, script)
	} else if file := fakeArg(args, "--fake-reply-file", ""); file != "" {
		delay, _ := time.ParseDuration(fakeArg(args, "--fake-reply-delay", "15ms"))
		planDelay, _ := time.ParseDuration(fakeArg(args, "--fake-plan-delay", "0s"))
		nctx, _ := strconv.Atoi(fakeArg(args, "--fake-ctx", "0"))
		ctxDelay, _ := time.ParseDuration(fakeArg(args, "--fake-context-delay", "0s"))
		fakeReplies(mux, file, delay, planDelay, ctxDelay, nctx, fakeArg(args, "--fake-hears", ""))
	}
	var handler http.Handler = mux
	if spec := fakeArg(args, "--fake-check", ""); spec != "" {
		// AI Hub's capability check gets the abilities spec says; the
		// rest goes on as before.
		var fc FakeCheck
		if err := json.Unmarshal([]byte(spec), &fc); err != nil {
			fmt.Fprintln(os.Stderr, "fake check:", err)
			os.Exit(1)
		}
		handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v1/chat/completions" && IsCheck(r) {
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				fc.Answer(w, r, body)
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(fakeArg(args, "--host", "127.0.0.1"), port))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake server listen:", err)
		os.Exit(1)
	}
	_ = http.Serve(ln, handler)
}

// fakeSourceGuide is a source's summary and questions as the fake writes
// them: from the document's title and outline in the prompt.
func fakeSourceGuide(prompt string) string {
	title := "the document"
	if _, rest, ok := strings.Cut(prompt, `<document title="`); ok {
		title, _, _ = strings.Cut(rest, `"`)
		title = html.UnescapeString(title)
	}
	var heads []string
	if _, rest, ok := strings.Cut(prompt, "Outline:\n"); ok {
		block, _, _ := strings.Cut(rest, "\n\n")
		for _, l := range strings.Split(block, "\n") {
			if h := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(l), "- ")); h != "" && len(heads) < 3 {
				heads = append(heads, h)
			}
		}
	}
	sum := fmt.Sprintf("%s is a document from the project. It is summarized here by the fake model, which only reads its title and headings.", title)
	if len(heads) > 0 {
		sum += " It covers " + strings.Join(heads, ", ") + "."
	}
	qs := []string{"What is " + title + " about?", "Who is " + title + " written for?", "What are the main points of " + title + "?"}
	for i, h := range heads {
		qs[i] = "What does it say about " + strings.ToLower(h) + "?"
	}
	b, _ := json.Marshal(map[string]any{"summary": sum, "questions": qs})
	return string(b)
}

// FakeOverflow refuses a request over the context as llama-server 0.8.0
// does (checked against /opt/homebrew/bin/llama-server, stream or not).
func FakeOverflow(w http.ResponseWriter, prompt, nctx int) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadRequest)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": 400, "type": OverflowTypeFake, "n_prompt_tokens": prompt, "n_ctx": nctx,
		"message": fmt.Sprintf("request (%d tokens) exceeds the available context size (%d tokens), try increasing it", prompt, nctx)}})
}

// FakePlanReply answers a query plan request with content, or
// fakeQueryPlan's answer when content is "", with llama-server's usage and
// timings (the prompt before the request counted as cached).
func FakePlanReply(w http.ResponseWriter, body map[string]any, content string) {
	if content == "" {
		content = fakeQueryPlan(body)
	}
	b, _ := json.Marshal(body["messages"])
	in := len(b) / 4
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}, "finish_reason": "stop"}},
		"usage":   map[string]int{"prompt_tokens": in, "completion_tokens": len(content) / 4, "total_tokens": in + len(content)/4},
		"timings": map[string]int{"cache_n": in * 9 / 10, "prompt_n": in - in*9/10}})
}

// fakeReplies answers every chat request with the text in file, read anew
// each time so it can be edited while the fake runs. A request for a
// source's summary (response_format source_guide) gets fakeSourceGuide, one
// for a query plan fakeQueryPlan.
func fakeReplies(mux *http.ServeMux, file string, delay, planDelay, ctxDelay time.Duration, nctx int, hears string) {
	mux.HandleFunc("/props", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `{"default_generation_settings":{"n_ctx":%d,"params":{"temperature":0.8}},"total_slots":1,"modalities":{"vision":false,"audio":%t}}`, cmp.Or(nctx, 8192), hears != "")
	})
	if hears != "" {
		mux.HandleFunc("/v1/audio/transcriptions", func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewEncoder(w).Encode(map[string]any{"text": hears})
		})
	}
	// About four bytes a token, like English prose.
	mux.HandleFunc("/tokenize", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Content string `json:"content"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		_ = json.NewEncoder(w).Encode(map[string]any{"tokens": make([]int, len(req.Content)/4+1)})
	})
	mux.HandleFunc("/v1/chat/completions", func(w http.ResponseWriter, r *http.Request) {
		var raw map[string]any
		_ = json.NewDecoder(r.Body).Decode(&raw)
		var req struct {
			Stream   bool `json:"stream"`
			Messages []struct {
				Content any `json:"content"`
			} `json:"messages"`
			ResponseFormat *struct {
				JSONSchema struct {
					Name string `json:"name"`
				} `json:"json_schema"`
			} `json:"response_format"`
		}
		rb, _ := json.Marshal(raw)
		_ = json.Unmarshal(rb, &req)
		if mb, _ := json.Marshal(raw["messages"]); nctx > 0 && len(mb)/4 > nctx {
			FakeOverflow(w, len(mb)/4, nctx)
			return
		}
		if IsContextRequest(raw) {
			select {
			case <-time.After(ctxDelay):
			case <-r.Context().Done():
				return
			}
			FakeContextReply(w, raw, FakePassageContext(raw), "stop")
			return
		}
		if IsPlanRequest(raw) {
			select {
			case <-time.After(planDelay):
			case <-r.Context().Done():
				return
			}
			FakePlanReply(w, raw, "")
			return
		}
		b, err := os.ReadFile(file)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		text := string(b)
		if rf := req.ResponseFormat; rf != nil && rf.JSONSchema.Name == "source_guide" && len(req.Messages) == 1 {
			prompt, _ := req.Messages[0].Content.(string)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": fakeSourceGuide(prompt)}}},
				"usage": map[string]int{"prompt_tokens": len(prompt) / 4, "completion_tokens": 80, "total_tokens": len(prompt)/4 + 80}})
			return
		}
		if !req.Stream {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": "Fake reply"}}},
				"usage": map[string]int{"prompt_tokens": 12, "completion_tokens": 3, "total_tokens": 15}})
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		send := func(v any) {
			j, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", j)
			if fl != nil {
				fl.Flush()
			}
		}
		rs, n := []rune(text), 0
		for i := 0; i < len(rs); i += 6 {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(delay):
			}
			send(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{"content": string(rs[i:min(i+6, len(rs))])}}}})
			n++
		}
		send(map[string]any{"choices": []any{map[string]any{"delta": map[string]string{}, "finish_reason": "stop"}},
			"timings": map[string]any{"prompt_n": 20, "prompt_per_second": 500.0, "predicted_n": n, "predicted_per_second": 42.0}})
		fmt.Fprint(w, "data: [DONE]\n\n")
	})
}

func FakeServerBin(t *testing.T) string {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func FreePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func WaitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out after %s waiting for %s", timeout, what)
}

// Within fails the test if fn doesn't return within timeout.
func Within(t *testing.T, timeout time.Duration, what string, fn func() error) error {
	t.Helper()
	ch := make(chan error, 1)
	go func() { ch <- fn() }()
	select {
	case err := <-ch:
		return err
	case <-time.After(timeout):
		t.Fatalf("%s did not return within %s", what, timeout)
		return nil
	}
}

func WriteExec(path, script string) error {
	return os.WriteFile(path, []byte(script), 0o755)
}

// Fake tailscale CLI: the mode comes from fakeTailscaleMode in the
// environment; each run appends its arguments to <fakeTailscaleDir>/args and
// a stop signal leaves <fakeTailscaleDir>/stopped.
const (
	FakeTailscaleMode = "AI_HUB_FAKE_TAILSCALE"
	FakeTailscaleDir  = "AI_HUB_FAKE_TAILSCALE_DIR"
	FakeTailnetHost   = "fake-host.tail0000.ts.net"
)

// runFakeTailscale modes:
//
//	ok        prints the public URL like tailscale 1.104, runs until stopped
//	approval  prints the link to enable Funnel for the tailnet, runs
//	denied    prints Access denied and exits 1 (not root, no --operator)
//	quiet     prints nothing, runs (an output format we don't know)
//	crash     exits 1 at once
func runFakeTailscale(args []string) {
	if args[0] == "status" {
		fmt.Printf(`{"Self":{"DNSName":"%s.","Online":true}}`+"\n", FakeTailnetHost)
		return
	}
	dir := os.Getenv(FakeTailscaleDir)
	if dir != "" {
		f, err := os.OpenFile(filepath.Join(dir, "args"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err == nil {
			fmt.Fprintln(f, strings.Join(args, " "))
			f.Close()
		}
	}
	if dir != "" {
		_ = os.WriteFile(filepath.Join(dir, "pid"), []byte(strconv.Itoa(os.Getpid())), 0o644)
	}
	target := args[len(args)-1]
	switch os.Getenv(FakeTailscaleMode) {
	case "approval":
		fmt.Print("Funnel is not enabled on your tailnet.\nTo enable, visit:\n\n         https://login.tailscale.com/f/funnel?node=fakeNode\n\n")
	case "denied":
		fmt.Fprintln(os.Stderr, "sending serve config: Access denied: serve config denied")
		os.Exit(1)
	case "crash":
		fmt.Fprintln(os.Stderr, "boom")
		os.Exit(1)
	case "quiet":
	default:
		fmt.Printf("Available on the internet:\n\nhttps://%s/v1\n|-- proxy %s\n\nPress Ctrl+C to exit.\n", FakeTailnetHost, target)
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	<-sig
	if dir != "" {
		_ = os.WriteFile(filepath.Join(dir, "stopped"), nil, 0o644)
	}
	os.Exit(0)
}

// FakeBuild is the llama.cpp build the fake server says it is.
const FakeBuild = 12211

type fakeMem struct {
	model, ctx, compute int64 // MiB in all, split over the GPUs
	fail                string
	old, hang, set      bool
}

func parseFakeMem(s string) fakeMem {
	m := fakeMem{set: s != ""}
	for _, kv := range strings.Split(s, ",") {
		k, v, _ := strings.Cut(kv, "=")
		n, _ := strconv.ParseInt(v, 10, 64)
		switch k {
		case "model":
			m.model = n
		case "ctx":
			m.ctx = n
		case "compute":
			m.compute = n
		case "fail":
			m.fail = v
		case "old":
			m.old = true
		case "hang":
			m.hang = true
		}
	}
	return m
}

// fakeGPUCount is how many GPUs the visibility variable leaves.
func fakeGPUCount() int {
	for _, k := range []string{"HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES", "CUDA_VISIBLE_DEVICES", "GGML_VK_VISIBLE_DEVICES"} {
		if v := os.Getenv(k); v != "" {
			return len(strings.Split(v, ","))
		}
	}
	return 1
}

func runFakeMeasure(m fakeMem) {
	if !m.set {
		return
	}
	if m.hang {
		time.Sleep(time.Hour)
	}
	fmt.Fprintln(os.Stderr, "srv    load_model: measuring")
	var payload map[string]any
	if m.fail != "" {
		payload = map[string]any{"result": "failed", "error": m.fail}
	} else {
		n := int64(fakeGPUCount())
		var devs []map[string]any
		for i := int64(0); i < n; i++ {
			devs = append(devs, map[string]any{"kind": "device", "name": fmt.Sprintf("ROCm%d", i), "total": int64(32768) << 20, "free": int64(30000) << 20,
				"model": m.model / n << 20, "context": m.ctx / n << 20, "compute": m.compute / n << 20})
		}
		devs = append(devs, map[string]any{"kind": "host", "name": "Host", "model": int64(300) << 20, "context": 0, "compute": int64(20) << 20})
		rep := map[string]any{"n_ctx": 8192, "devices": devs}
		payload = map[string]any{"result": "measured", "n_ctx_train": 262144, "min": rep, "max": rep}
	}
	b, _ := json.Marshal(map[string]any{"state": "measuring", "payload": payload})
	fmt.Printf("cmd_child_to_router:state:%s\n", b)
}

// writeFakeKFD puts this process into a fake KFD tree: its VRAM on each GPU
// it was given. HIP index i is taken to be the i-th GPU node by PCI bus
// (location_id), as rocminfo numbers the cards in the fake rigs.
func writeFakeKFD(dir string, m fakeMem) {
	type node struct {
		id  string
		loc int64
	}
	var gpus []node
	ents, _ := os.ReadDir(filepath.Join(dir, "topology", "nodes"))
	for _, e := range ents {
		nd := filepath.Join(dir, "topology", "nodes", e.Name())
		b, err := os.ReadFile(filepath.Join(nd, "gpu_id"))
		id := strings.TrimSpace(string(b))
		if err != nil || id == "0" {
			continue
		}
		var loc int64
		props, _ := os.ReadFile(filepath.Join(nd, "properties"))
		for _, line := range strings.Split(string(props), "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[0] == "location_id" {
				loc, _ = strconv.ParseInt(f[1], 10, 64)
			}
		}
		gpus = append(gpus, node{id, loc})
	}
	sort.Slice(gpus, func(i, j int) bool { return gpus[i].loc < gpus[j].loc })
	var ids []string
	for _, g := range gpus {
		ids = append(ids, g.id)
	}
	vis := []string{"0"}
	for _, k := range []string{"HIP_VISIBLE_DEVICES", "ROCR_VISIBLE_DEVICES"} {
		if v := os.Getenv(k); v != "" {
			vis = strings.Split(v, ",")
		}
	}
	pdir := filepath.Join(dir, "proc", strconv.Itoa(os.Getpid()))
	_ = os.MkdirAll(pdir, 0o755)
	per := (m.model + m.ctx + m.compute) / int64(len(vis))
	for _, v := range vis {
		i, err := strconv.Atoi(v)
		if err != nil || i >= len(ids) {
			continue
		}
		_ = os.WriteFile(filepath.Join(pdir, "vram_"+ids[i]), []byte(strconv.FormatInt(per<<20, 10)+"\n"), 0o644)
	}
}

func TitleReply(w http.ResponseWriter, title string) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{"choices": []map[string]any{{"message": map[string]string{"content": title}}}})
}

// OverflowTypeFake is llama-server's error type for a request over the context
// (0.8.0: 400, "request (9120 tokens) exceeds the available context size
// (8192 tokens), try increasing it").
const OverflowTypeFake = "exceed_context_size_error"

const PlanPromptLeadFake = "(Note from the system: before this message is answered, the project's sources may be searched for it."
