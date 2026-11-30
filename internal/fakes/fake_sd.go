package fakes

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// FakeSD is enough of sd-server for the manager: model status, native jobs
// that step through previews, cancel, and the OpenAI endpoint.
type FakeSD struct {
	Mu      sync.Mutex
	steps   int
	Outcome string // "" completes, "failed", "hang"
	// State is models/status: "" is "ready", a build that loaded the model
	// at start; "configured" is a newer one, which loads it for a picture.
	State   string
	FailLog io.Writer // gets an out-of-memory line when a job fails
	Hold    chan struct{}
	bodies  []map[string]any
	Polls   map[string]int
	cancels []string
	Openai  []map[string]any
	Edits   []map[string]any // /v1/images/edits: prompt, size and file counts
	LoraDir string           // like sd-server's --lora-model-dir: lora paths must be files in it
}

// badLoRA mimics sd-server's lookup: a request's lora path must be a file's
// path inside the LoRA folder, extension included, or the request fails.
func (f *FakeSD) badLoRA(body map[string]any) bool {
	items, _ := body["lora"].([]any)
	for _, it := range items {
		p, _ := it.(map[string]any)["path"].(string)
		if f.LoraDir == "" || p == "" || filepath.IsAbs(p) || strings.Contains(p, "..") {
			return true
		}
		if fi, err := os.Lstat(filepath.Join(f.LoraDir, filepath.FromSlash(p))); err != nil || !fi.Mode().IsRegular() {
			return true
		}
	}
	return false
}

func NewFakeSD() *FakeSD { return &FakeSD{steps: 2, Polls: map[string]int{}} }

func TinyPNG() []byte {
	var b bytes.Buffer
	_ = png.Encode(&b, image.NewRGBA(image.Rect(0, 0, 2, 2)))
	return b.Bytes()
}

func (f *FakeSD) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	pic := base64.StdEncoding.EncodeToString(TinyPNG())
	if r.Method == http.MethodPost && r.URL.Path == "/v1/images/edits" {
		if err := r.ParseMultipartForm(32 << 20); err != nil {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": err.Error()})
			return
		}
		f.Mu.Lock()
		f.Edits = append(f.Edits, map[string]any{"prompt": r.FormValue("prompt"), "size": r.FormValue("size"), "n": r.FormValue("n"),
			"images": len(r.MultipartForm.File["image[]"]), "mask": len(r.MultipartForm.File["mask"]), "fields": len(r.MultipartForm.Value)})
		f.Mu.Unlock()
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"created": 2, "data": []map[string]any{{"b64_json": pic}}})
		return
	}
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch {
	case r.URL.Path == "/sdcpp/v1/models/status":
		f.Mu.Lock()
		st := f.State
		f.Mu.Unlock()
		if st == "" {
			st = "ready"
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"state": st})
	case r.Method == http.MethodPost && r.URL.Path == "/sdcpp/v1/img_gen":
		f.Mu.Lock()
		if f.badLoRA(body) {
			f.Mu.Unlock()
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid generation parameters"})
			return
		}
		f.bodies = append(f.bodies, body)
		id := fmt.Sprintf("job_%d", len(f.bodies))
		f.Polls[id] = 0
		f.Mu.Unlock()
		httpx.WriteJSON(w, http.StatusAccepted, map[string]any{"id": id, "status": "queued", "poll_url": "/sdcpp/v1/jobs/" + id})
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/cancel"):
		id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/sdcpp/v1/jobs/"), "/cancel")
		f.Mu.Lock()
		f.cancels = append(f.cancels, id)
		f.Polls[id] = -1
		f.Mu.Unlock()
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"id": id, "cancel_requested": true})
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/sdcpp/v1/jobs/"):
		f.Mu.Lock()
		hold := f.Hold
		f.Mu.Unlock()
		if hold != nil {
			<-hold
		}
		id := strings.TrimPrefix(r.URL.Path, "/sdcpp/v1/jobs/")
		f.Mu.Lock()
		defer f.Mu.Unlock()
		n, ok := f.Polls[id]
		if !ok {
			http.NotFound(w, r)
			return
		}
		job := map[string]any{"id": id, "status": "queued", "queue_position": 1}
		switch {
		case n < 0:
			job = map[string]any{"id": id, "status": "cancelled", "error": map[string]string{"code": "cancelled", "message": "job cancelled by client"}}
		case n == 0:
		case n <= f.steps || f.Outcome == "hang":
			job = map[string]any{"id": id, "status": "generating", "started": 1000,
				"preview": map[string]any{"pass": 1, "step": min(n, f.steps), "total_steps": f.steps, "b64_json": pic}}
		case f.Outcome == "failed":
			if f.FailLog != nil && n == f.steps+1 {
				fmt.Fprintln(f.FailLog, "ggml_backend_cuda_buffer_type_alloc_buffer: allocating 9000.00 MiB on device 0: cudaMalloc failed: out of memory")
			}
			job = map[string]any{"id": id, "status": "failed", "error": map[string]string{"code": "generation_failed", "message": "out of memory"}}
		default:
			job = map[string]any{"id": id, "status": "completed", "started": 1000, "completed": 4000,
				"result": map[string]any{"output_format": "png", "images": []map[string]any{{"index": 0, "b64_json": pic}}}}
		}
		if n >= 0 {
			f.Polls[id] = n + 1
		}
		httpx.WriteJSON(w, http.StatusOK, job)
	case r.Method == http.MethodPost && r.URL.Path == "/v1/images/generations":
		f.Mu.Lock()
		f.Openai = append(f.Openai, body)
		hold := f.Hold
		f.Mu.Unlock()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
			}
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"created": 1, "data": []map[string]any{{"b64_json": pic}}})
	default:
		http.NotFound(w, r)
	}
}

// runFakeSDServer is the fake as a process. --fake-sd-state and
// --fake-sd-outcome set State and Outcome; a failed job logs to stderr.
func runFakeSDServer(args []string) {
	ln, err := net.Listen("tcp", net.JoinHostPort(fakeArg(args, "--listen-ip", "127.0.0.1"), fakeArg(args, "--listen-port", "")))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake sd-server listen:", err)
		os.Exit(1)
	}
	f := NewFakeSD()
	f.State, f.Outcome, f.FailLog = fakeArg(args, "--fake-sd-state", ""), fakeArg(args, "--fake-sd-outcome", ""), os.Stderr
	_ = http.Serve(ln, f)
}

func (f *FakeSD) Snapshot() (bodies []map[string]any, cancels []string) {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return append([]map[string]any(nil), f.bodies...), append([]string(nil), f.cancels...)
}
