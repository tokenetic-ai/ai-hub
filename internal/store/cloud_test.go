package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// v16Schema is ChatSchema as it was at v16: no cloud tables.
func v16Schema(t *testing.T) string {
	t.Helper()
	i := strings.Index(ChatSchema, "-- Cloud (v17)")
	if i < 0 {
		t.Fatal("schema has no cloud section")
	}
	return ChatSchema[:i]
}

func TestChatStoreMigratesSchemaV16(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{v16Schema(t), `PRAGMA user_version = 16`,
		`INSERT INTO chats (id, title, instance, created_at, updated_at) VALUES ('c10000000000000001', 'Old', 'qwen', 1, 1)`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%.60s: %v", q, err)
		}
	}
	db.Close()
	s, err := OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var v int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
	if v != ChatSchemaVersion || v < 17 {
		t.Errorf("user_version = %d", v)
	}
	if c, err := s.GetChat("c10000000000000001"); err != nil || c.Title != "Old" {
		t.Errorf("old chat: %+v %v", c, err)
	}
	a, err := s.CloudAccount()
	if err != nil || a.Key != "" || a.LimitPeriod != PeriodMonth || a.UserTokens != 100000 || a.UserPeriod != PeriodWeek {
		t.Errorf("account defaults: %+v %v", a, err)
	}
	if err := s.SetCloudBudget(5000, PeriodDay, 100, PeriodMonth); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCloudKey("ai-key", "root"); err != nil {
		t.Fatal(err)
	}
	if a, _ = s.CloudAccount(); a.Key != "ai-key" || a.AddedBy != "root" || a.LimitTokens != 5000 || a.LimitPeriod != PeriodDay || a.UserTokens != 100 {
		t.Errorf("the key must not reset the budget: %+v", a)
	}
}

func TestCloudPeriodsAndUsage(t *testing.T) {
	// Thursday 12 November 2026.
	now := time.Date(2026, 11, 12, 15, 4, 5, 0, time.Local)
	for period, want := range map[string][2]string{
		PeriodDay:   {"2026-11-12", "2026-11-13"},
		PeriodWeek:  {"2026-11-09", "2026-11-16"},
		PeriodMonth: {"2026-11-01", "2026-12-01"},
	} {
		if s, e := CloudDay(PeriodStart(period, now)), CloudDay(PeriodEnd(period, now)); s != want[0] || e != want[1] {
			t.Errorf("%s: %s to %s", period, s, e)
		}
	}
	// A Sunday belongs to the week that began the Monday before, a Monday starts one.
	if s := CloudDay(PeriodStart(PeriodWeek, time.Date(2026, 11, 15, 23, 59, 0, 0, time.Local))); s != "2026-11-09" {
		t.Errorf("Sunday's week starts %s", s)
	}
	if s := CloudDay(PeriodStart(PeriodWeek, time.Date(2026, 11, 16, 0, 0, 0, 0, time.Local))); s != "2026-11-16" {
		t.Errorf("Monday's week starts %s", s)
	}

	s, err := OpenChatStore(filepath.Join(t.TempDir(), "chats.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	for _, u := range []struct {
		user, day, model string
		in, out          int64
	}{{"u1", "2026-11-02", "glm-5", 100, 10}, {"u1", "2026-11-10", "glm-5", 200, 20}, {"u1", "2026-11-12", "glm-5", 300, 30}, {"u1", "2026-11-12", "glm-5", 1, 1},
		{"u2", "2026-11-12", "kimi", 1000, 0}, {"u1", "2025-01-01", "glm-5", 9, 9}} {
		if err := s.AddCloudUsage(u.user, u.day, u.model, u.in, u.out); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		user string
		all  bool
		from string
		want int64
	}{{"u1", false, "2026-11-12", 332}, {"u1", false, "2026-11-09", 552}, {"u1", false, "2026-11-01", 662}, {"", true, "2026-11-12", 1332}, {"u3", false, "2026-11-01", 0}} {
		if n, err := s.CloudUsed(c.user, c.all, c.from); err != nil || n != c.want {
			t.Errorf("used by %q all=%v from %s: %d %v, want %d", c.user, c.all, c.from, n, err, c.want)
		}
	}
	rows, err := s.CloudUsage("2026-11-12")
	if err != nil || len(rows) != 2 || rows[0].UserID != "u2" || rows[1].Requests != 2 {
		t.Errorf("usage rows: %+v %v", rows, err)
	}
	if err := s.PruneCloudUsage("2026-01-01"); err != nil {
		t.Fatal(err)
	}
	if n, _ := s.CloudUsed("u1", false, "2000-01-01"); n != 662 {
		t.Errorf("after pruning: %d", n)
	}
}
