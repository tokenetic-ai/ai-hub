package supervisor

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

func TestLatHistQuantile(t *testing.T) {
	var h LatHist
	if h.Quantile(.5) != -1 {
		t.Error("an empty histogram has no quantile")
	}
	for i := 0; i < 90; i++ {
		h.add(150) // 100-200 ms bucket
	}
	for i := 0; i < 10; i++ {
		h.add(4000) // 3-5 s bucket
	}
	if p := h.Quantile(.5); p < 100 || p > 200 {
		t.Errorf("p50 = %d", p)
	}
	if p := h.Quantile(.95); p < 3000 || p > 5000 {
		t.Errorf("p95 = %d", p)
	}
	h.add(10 * 60 * 1000)
	if p := h.Quantile(1); p != histBounds[len(histBounds)-1] {
		t.Errorf("slower than the last bound reads as the last bound: %d", p)
	}
}

func TestStatsPersistAcrossRestarts(t *testing.T) {
	chatStore, err := store.OpenChatStore(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer chatStore.Close()
	now := time.Now()
	ev := &EventLog{}
	s := newStatsStore(ev)
	s.Attach(chatStore.Db)
	s.Record(StatRec{At: now, Source: SrcLAN, Route: "chat", Model: "m", DurMs: 900, TTFTMs: 120, In: 10, Out: 20, Cached: 4, GenMs: 1000})
	s.Record(StatRec{At: now, Source: SrcLAN, Route: "chat", Model: "m", Outcome: OutcomeError, ErrMsg: "502 upstream down"})
	s.Record(StatRec{At: now.Add(-3 * time.Hour), Source: SrcChat, Route: "chat", Model: "m", DurMs: 100, TTFTMs: -1, Out: 5})
	s.Record(StatRec{At: now.Add(-100 * 24 * time.Hour), Source: SrcChat, Route: "chat", Model: "old"})
	s.Flush()
	ev.Attach(chatStore.Db)
	ev.Flush()

	s2 := newStatsStore(nil)
	s2.Attach(chatStore.Db)
	var tot StatAgg
	since := s2.AllTotals(func(_ StatKey, a *StatAgg) { tot.Merge(a) })
	if tot.Requests != 4 || tot.Errors != 1 || tot.In != 10 || tot.Out != 25 || tot.Cached != 4 || since != now.Add(-100*24*time.Hour).Unix() {
		t.Errorf("all-time totals after a restart: %+v since %d", tot, since)
	}
	var day StatAgg
	s2.Each(SpanFor("24h", now), func(_ int, _ StatKey, a *StatAgg) { day.Merge(a) })
	if day.Requests != 3 || day.TokS() != 20 || day.TTFT.Count() != 1 {
		t.Errorf("last day after a restart: %+v", day)
	}
	var hour StatAgg
	s2.Each(SpanFor("1h", now), func(_ int, _ StatKey, a *StatAgg) { hour.Merge(a) })
	if hour.Requests != 2 {
		t.Errorf("last hour: %+v", hour)
	}
	var month StatAgg
	s2.Each(SpanFor("30d", now), func(_ int, _ StatKey, a *StatAgg) { month.Merge(a) })
	if month.Requests != 3 {
		t.Errorf("past 90 days isn't kept per hour, but stays in the totals: %+v", month)
	}

	ev2 := &EventLog{}
	ev2.Attach(chatStore.Db)
	if es := ev2.Recent(10); len(es) != 1 || es[0].Kind != EvError || !strings.Contains(es[0].Msg, "502 upstream down") || es[0].Model != "m" {
		t.Errorf("events after a restart: %+v", es)
	}

	s2.Prune(now.Add(72 * time.Hour))
	var after StatAgg
	s2.Each(SpanFor("24h", now), func(_ int, _ StatKey, a *StatAgg) { after.Merge(a) })
	var rows int
	_ = chatStore.Db.QueryRow(`SELECT COUNT(*) FROM stats_minute`).Scan(&rows)
	if after.Requests != 0 || rows != 0 {
		t.Errorf("minutes past two days are dropped: %+v, %d rows", after, rows)
	}
}

func TestDashboardEventsFromInstances(t *testing.T) {
	has := func(mgr *Manager, kind, name string) bool {
		for _, e := range mgr.Events.Recent(MaxEvents) {
			if e.Kind == kind && e.Model == name {
				return true
			}
		}
		return false
	}
	ok := NewManager(newFakeRig(t, "healthy", "steady").cfg)
	t.Cleanup(ok.Shutdown)
	if err := ok.StartInstance("steady"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 5*time.Second, "a ready event", func() bool { return has(ok, EvReady, "steady") })
	if err := ok.StopInstance("steady"); err != nil {
		t.Fatal(err)
	}
	if !has(ok, EvStopped, "steady") {
		t.Error("no stopped event")
	}

	bad := NewManager(newFakeRig(t, "crash-after", "crashy").cfg)
	t.Cleanup(bad.Shutdown)
	if err := bad.StartInstance("crashy"); err != nil {
		t.Fatal(err)
	}
	fakes.WaitFor(t, 5*time.Second, "crash and restart events", func() bool { return has(bad, evCrash, "crashy") && has(bad, EvRestart, "crashy") })
}
