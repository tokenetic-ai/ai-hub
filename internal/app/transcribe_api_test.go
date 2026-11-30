package app

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
)

// hearingUsersRig is signed-in accounts and a running model "c" that hears
// speech (or not) and turns any recording into reply.
func hearingUsersRig(t *testing.T, hears bool, reply string) *chatAPIRig {
	t.Helper()
	rig := newChatAPIRig(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		switch r.URL.Path {
		case "/props":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"total_slots": 1, "modalities": map[string]bool{"vision": false, "audio": hears}})
		case "/v1/chat/completions":
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"choices": []map[string]any{{"message": map[string]any{"content": reply}}}})
		default:
			http.NotFound(w, r)
		}
	})
	rig.ws.users = auth.NewUserStore(rig.ws.Chats.Store.Db)
	return rig
}

// postAudio sends a recording to /api/transcribe as this browser.
func (b *browser) postAudio(query string, audio []byte) (int, string) {
	b.t.Helper()
	req, _ := http.NewRequest("POST", b.rig.srv.URL+"/api/transcribe"+query, bytes.NewReader(audio))
	req.Header.Set("Content-Type", "audio/wav")
	resp, err := b.c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

// TestTranscribeForUsers: a family member's recording becomes text, through a
// model on this machine; the status tells the chat to show the microphone.
func TestTranscribeForUsers(t *testing.T) {
	rig := hearingUsersRig(t, true, "Wie spät ist es?")
	_, bob, _ := withAdminAndUser(t, rig)
	code, out := bob.postAudio("?lang=de", fakes.TestWAV(16000, 1, 16000))
	if code != http.StatusOK {
		t.Fatalf("%d %s", code, out)
	}
	var got struct{ Text, Model string }
	json.Unmarshal([]byte(out), &got)
	if got.Text != "Wie spät ist es?" || got.Model != "c" {
		t.Errorf("got %+v", got)
	}
	var st ServerStatus
	_, b := bob.do("GET", "/api/status", nil)
	json.Unmarshal(b, &st)
	if !st.Hears {
		t.Error("the status doesn't say a model hears")
	}
}

func TestTranscribeRefuses(t *testing.T) {
	rig := hearingUsersRig(t, true, "hello")
	_, bob, _ := withAdminAndUser(t, rig)
	wav := fakes.TestWAV(16000, 1, 16000)
	for name, c := range map[string]struct {
		query string
		audio []byte
		want  int
	}{
		"not WAV":      {"", []byte("OggS\x00\x02 this is an ogg file, not a wav file at all......"), http.StatusBadRequest},
		"too short":    {"", []byte("RIFF"), http.StatusBadRequest},
		"too long":     {"", append(append([]byte{}, wav...), make([]byte, maxDictation)...), http.StatusRequestEntityTooLarge},
		"bad language": {"?lang=../../x", wav, http.StatusBadRequest},
	} {
		if code, out := bob.postAudio(c.query, c.audio); code != c.want {
			t.Errorf("%s: %d %s, want %d", name, code, out, c.want)
		}
	}
	out := rig.browser(t)
	if code, _ := out.postAudio("", wav); code != http.StatusUnauthorized {
		t.Errorf("signed out: %d, want 401", code)
	}
	if code, _ := bob.do("GET", "/api/transcribe", nil); code != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", code)
	}
}

// TestTranscribeNoHearingModel: with no model that hears, the microphone is
// hidden and a recording gets a plain answer.
func TestTranscribeNoHearingModel(t *testing.T) {
	rig := hearingUsersRig(t, false, "never")
	_, bob, _ := withAdminAndUser(t, rig)
	code, out := bob.postAudio("", fakes.TestWAV(16000, 1, 16000))
	if code != http.StatusConflict || !strings.Contains(out, "No model here can hear speech") {
		t.Errorf("%d %s", code, out)
	}
	var st ServerStatus
	_, b := bob.do("GET", "/api/status", nil)
	json.Unmarshal(b, &st)
	if st.Hears {
		t.Error("the status says a model hears")
	}
}

// TestHearsWithoutAsking: the status finds a hearing model nobody picked yet
// (it asks the model in the background, once).
func TestHearsWithoutAsking(t *testing.T) {
	rig := hearingUsersRig(t, true, "hi")
	_, bob, _ := withAdminAndUser(t, rig)
	fakes.WaitFor(t, 3*time.Second, "the status to say a model hears", func() bool {
		var st ServerStatus
		_, b := bob.do("GET", "/api/status", nil)
		json.Unmarshal(b, &st)
		return st.Hears
	})
}
