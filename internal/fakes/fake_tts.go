package fakes

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"sync"

	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// TestWAV is a mono 16-bit WAV of n samples, all v.
func TestWAV(rate int, v int16, n int) []byte {
	var b bytes.Buffer
	le := binary.LittleEndian
	b.WriteString("RIFF")
	binary.Write(&b, le, uint32(36+2*n))
	b.WriteString("WAVEfmt ")
	binary.Write(&b, le, uint32(16))
	binary.Write(&b, le, uint16(1))
	binary.Write(&b, le, uint16(1))
	binary.Write(&b, le, uint32(rate))
	binary.Write(&b, le, uint32(rate*2))
	binary.Write(&b, le, uint16(2))
	binary.Write(&b, le, uint16(16))
	b.WriteString("data")
	binary.Write(&b, le, uint32(2*n))
	for i := 0; i < n; i++ {
		binary.Write(&b, le, v)
	}
	return b.Bytes()
}

// FakeTTS is enough of llama-server's /tts and audiocpp_server's
// /v1/audio/speech: each answer is a WAV whose samples count the requests.
type FakeTTS struct {
	Mu     sync.Mutex
	Old    bool // no /tts, like llama.cpp before v0.8.0
	paths  []string
	bodies []map[string]any
}

func (f *FakeTTS) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body map[string]any
	_ = json.NewDecoder(r.Body).Decode(&body)
	switch {
	case r.URL.Path == "/health":
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok"})
	case r.Method == http.MethodPost && (r.URL.Path == "/tts" || r.URL.Path == "/v1/audio/speech"):
		f.Mu.Lock()
		if r.URL.Path == "/tts" && f.Old {
			f.Mu.Unlock()
			http.NotFound(w, r)
			return
		}
		f.paths = append(f.paths, r.URL.Path)
		f.bodies = append(f.bodies, body)
		n := len(f.bodies)
		f.Mu.Unlock()
		w.Header().Set("Content-Type", "audio/wav")
		w.Write(TestWAV(24000, int16(n), 100))
	default:
		http.NotFound(w, r)
	}
}

func (f *FakeTTS) Calls() []map[string]any {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return append([]map[string]any(nil), f.bodies...)
}

func (f *FakeTTS) Path(i int) string {
	f.Mu.Lock()
	defer f.Mu.Unlock()
	return f.paths[i]
}

// runFakeAudioCpp serves fakeTTS on the address audiocpp_server's config names.
func runFakeAudioCpp(confPath string) {
	var c struct {
		Host string `json:"host"`
		Port int    `json:"port"`
	}
	b, err := os.ReadFile(confPath)
	if err == nil {
		err = json.Unmarshal(b, &c)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake audiocpp_server config:", err)
		os.Exit(1)
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(c.Host, strconv.Itoa(c.Port)))
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake audiocpp_server listen:", err)
		os.Exit(1)
	}
	_ = http.Serve(ln, &FakeTTS{})
}
