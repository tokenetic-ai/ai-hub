package openaiapi

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestLimiterRateConcurrencyAndPublicCap(t *testing.T) {
	l := NewAPILimiter()
	now := time.Unix(1_800_000_000, 0)
	k := config.APIKey{Name: "alice", Key: "sk-a", RPM: 2}
	for i := 0; i < 2; i++ {
		rel, e := l.admit(k, false, 0, now)
		if e != nil {
			t.Fatalf("request %d: %s", i, e.msg)
		}
		rel()
	}
	_, e := l.admit(k, false, 0, now)
	if e == nil || e.retry < 29*time.Second || e.retry > 31*time.Second || !strings.Contains(e.msg, "alice") {
		t.Fatalf("third request in a minute at 2 rpm: %+v", e)
	}
	if rel, e := l.admit(k, false, 0, now.Add(30*time.Second)); e != nil {
		t.Errorf("half a minute later one request is back: %s", e.msg)
	} else {
		rel()
	}

	c := config.APIKey{Key: "sk-c", Concurrent: 1}
	rel, e := l.admit(c, false, 0, now)
	if e != nil {
		t.Fatal(e.msg)
	}
	if _, e := l.admit(c, false, 0, now); e == nil {
		t.Error("a second request at once over concurrent: 1")
	}
	rel()
	rel() // freeing twice must not free someone else's room
	rel2, e := l.admit(c, false, 0, now)
	if e != nil {
		t.Errorf("after the first finished: %s", e.msg)
	}
	if _, e := l.admit(c, false, 0, now); e == nil {
		t.Error("a double release freed an extra slot")
	}
	rel2()

	free := config.APIKey{Key: "sk-free"}
	p1, e := l.admit(free, true, 1, now)
	if e != nil {
		t.Fatal(e.msg)
	}
	if _, e := l.admit(config.APIKey{Key: "sk-other"}, true, 1, now); e == nil {
		t.Error("the internet's cap counts every key")
	}
	if rel, e := l.admit(config.APIKey{Key: "sk-other"}, false, 1, now); e != nil {
		t.Errorf("the LAN isn't under the internet's cap: %s", e.msg)
	} else {
		rel()
	}
	p1()
}

func TestMeterFindsCountsSplitAcrossWrites(t *testing.T) {
	rr := httptest.NewRecorder()
	m := &meterWriter{ResponseWriter: rr}
	m.Header().Set("Content-Type", "application/json")
	for _, part := range []string{`{"content":"\"output_tokens\": 5","usage":{"input_tok`, `ens":1`, `23,"output_tokens":4`, `5}}`} {
		m.Write([]byte(part))
	}
	if m.in != 123 || m.out != 45 || m.status != 200 {
		t.Errorf("in %d out %d status %d", m.in, m.out, m.status)
	}
	m2 := &meterWriter{ResponseWriter: httptest.NewRecorder()}
	m2.Header().Set("Content-Type", "audio/wav")
	m2.Write([]byte(`"prompt_tokens": 5`))
	if m2.in != 0 {
		t.Error("audio isn't read for counts")
	}
}
