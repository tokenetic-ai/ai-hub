package webtools

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// The pacer's rate, burst, in-flight cap and penalties come from the
// crawler's settings, with a burst of 1 by default so fetch_url keeps its one request a second per host.

func TestPacerSettingsComeFromTheCrawler(t *testing.T) {
	p := newHostPacer(config.CrawlerConf{})
	if p.interval != time.Second || p.burst != 1 || p.inFlight != 2 {
		t.Fatalf("defaults: %v %d %d", p.interval, p.burst, p.inFlight)
	}
	p = newHostPacer(config.CrawlerConf{HostRPS: 4, HostBurst: 3, HostInflight: 5})
	if p.interval != 250*time.Millisecond || p.burst != 3 || p.inFlight != 5 {
		t.Fatalf("set: %v %d %d", p.interval, p.burst, p.inFlight)
	}
}

func TestPacerBurstThenSpacing(t *testing.T) {
	p := newFetchPacer(100*time.Millisecond, 10)
	p.burst = 3
	start := time.Now()
	for i := 0; i < 3; i++ {
		rel, err := p.wait(context.Background(), "a.example")
		if err != nil {
			t.Fatal(err)
		}
		rel()
	}
	if d := time.Since(start); d > 50*time.Millisecond {
		t.Fatalf("a burst of 3 waited %v", d)
	}
	rel, _ := p.wait(context.Background(), "a.example")
	rel()
	if d := time.Since(start); d < 80*time.Millisecond {
		t.Fatalf("the 4th request didn't wait (%v)", d)
	}
	// Another host is independent.
	t0 := time.Now()
	rel, _ = p.wait(context.Background(), "b.example")
	rel()
	if time.Since(t0) > 50*time.Millisecond {
		t.Fatal("another host waited")
	}
}

func TestPacerBurstOneKeepsEvenSpacing(t *testing.T) {
	p := newFetchPacer(60*time.Millisecond, 10)
	start := time.Now()
	for i := 0; i < 3; i++ {
		rel, _ := p.wait(context.Background(), "h")
		rel()
	}
	if d := time.Since(start); d < 110*time.Millisecond {
		t.Fatalf("three requests in %v (want two intervals)", d)
	}
}

// A blocked host waits before its next request.
func TestPacerPenaltyAfterABlock(t *testing.T) {
	p := newFetchPacer(0, 4)
	if d := p.backoff("h", 200, 0); d != 0 {
		t.Fatalf("a 200 set a penalty: %v", d)
	}
	for status, base := range map[int]time.Duration{403: 2 * time.Second, 429: 5 * time.Second, 503: 2 * time.Second} {
		d := p.backoff("x", status, 0)
		if d < base*8/10 || d > base*12/10 {
			t.Errorf("%d: penalty %v, want about %v", status, d, base)
		}
	}
	p.backoff("slow.example", 403, 0)
	p.mu.Lock()
	p.hosts["slow.example"].penalty = time.Now().Add(150 * time.Millisecond)
	p.mu.Unlock()
	start := time.Now()
	rel, err := p.wait(context.Background(), "slow.example")
	if err != nil {
		t.Fatal(err)
	}
	rel()
	if d := time.Since(start); d < 120*time.Millisecond {
		t.Fatalf("the penalty wasn't kept (%v)", d)
	}
}

// The penalty grows with each attempt, up to 60 s. Each is 5 s << attempt,
// give or take 20%, so attempt 0 is 4-6 s and attempt 2 is 16-24 s.
func TestPacerPenaltyEscalatesAndIsCapped(t *testing.T) {
	p := newFetchPacer(0, 4)
	for range 50 {
		if d0 := p.backoff("h", 429, 0); d0 < 4*time.Second || d0 > 6*time.Second {
			t.Fatalf("attempt 0: %v, want 4-6 s", d0)
		}
		if d2 := p.backoff("h", 429, 2); d2 < 16*time.Second || d2 > 24*time.Second {
			t.Fatalf("attempt 2: %v, want 16-24 s", d2)
		}
	}
	if d := p.backoff("h", 429, 10); d > 60*time.Second {
		t.Errorf("not capped: %v", d)
	}
}

// A penalty waits at most a quarter of what is left of the request's
// deadline.
func TestPacerPenaltyNeverTakesTheDeadline(t *testing.T) {
	p := newFetchPacer(0, 4)
	p.backoff("h", 429, 3) // about 40 s
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	start := time.Now()
	rel, err := p.wait(ctx, "h")
	if err != nil {
		t.Fatalf("the penalty used the whole deadline: %v", err)
	}
	rel()
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Fatalf("waited %v of a 400ms deadline", d)
	}
}

// A host with a penalty isn't forgotten when idle.
func TestPacerKeepsPenalizedHosts(t *testing.T) {
	p := newFetchPacer(0, 4)
	p.backoff("h", 503, 0)
	for i := 0; i < 70; i++ {
		rel, _ := p.wait(context.Background(), string(rune('a'+i%26))+".example")
		rel()
	}
	p.mu.Lock()
	_, ok := p.hosts["h"]
	p.mu.Unlock()
	if !ok {
		t.Fatal("the penalized host was dropped")
	}
}

// A host's requests wait at the in-flight cap, and a cancelled one stops
// waiting.
func TestPacerInFlightCapAndCancel(t *testing.T) {
	p := newFetchPacer(0, 2)
	r1, _ := p.wait(context.Background(), "h")
	r2, _ := p.wait(context.Background(), "h")
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := p.wait(ctx, "h"); err == nil {
		t.Fatal("a third request got past a cap of 2")
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		rel, err := p.wait(context.Background(), "h")
		if err == nil {
			rel()
		}
	}()
	time.Sleep(20 * time.Millisecond)
	r1()
	wg.Wait()
	r2()
}
