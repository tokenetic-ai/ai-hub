package store

import (
	"database/sql"
	"time"
)

// Cloud periods a budget runs over, in server time.
const (
	PeriodDay   = "day"
	PeriodWeek  = "week"
	PeriodMonth = "month"
)

func ValidPeriod(p string) bool { return p == PeriodDay || p == PeriodWeek || p == PeriodMonth }

// CloudDay is the day a cloud request is counted under.
func CloudDay(t time.Time) string { return t.Format("2006-01-02") }

// PeriodStart is the first moment of the period t is in: midnight, Monday
// or the 1st.
func PeriodStart(period string, t time.Time) time.Time {
	d := time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
	switch period {
	case PeriodWeek:
		return d.AddDate(0, 0, -((int(d.Weekday()) + 6) % 7))
	case PeriodMonth:
		return time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, t.Location())
	}
	return d
}

// PeriodEnd is when the period t is in ends and the next begins.
func PeriodEnd(period string, t time.Time) time.Time {
	s := PeriodStart(period, t)
	switch period {
	case PeriodWeek:
		return s.AddDate(0, 0, 7)
	case PeriodMonth:
		return s.AddDate(0, 1, 0)
	}
	return s.AddDate(0, 0, 1)
}

// CloudAccount is the server's cloud key and budgets.
type CloudAccount struct {
	Key         string
	AddedAt     int64
	AddedBy     string
	LimitTokens int64 // the whole server's, per LimitPeriod; 0 = none
	LimitPeriod string
	UserTokens  int64 // what a newly enabled account gets
	UserPeriod  string
}

func (s *ChatStore) CloudAccount() (CloudAccount, error) {
	a := CloudAccount{LimitPeriod: PeriodMonth, UserTokens: 100000, UserPeriod: PeriodWeek}
	err := s.Db.QueryRow(`SELECT key, added_at, added_by, limit_tokens, limit_period, user_tokens, user_period FROM cloud_account WHERE id = 1`).
		Scan(&a.Key, &a.AddedAt, &a.AddedBy, &a.LimitTokens, &a.LimitPeriod, &a.UserTokens, &a.UserPeriod)
	if err == sql.ErrNoRows {
		return a, nil
	}
	return a, err
}

// SetCloudKey stores the key (” disconnects); budgets and access stay.
func (s *ChatStore) SetCloudKey(key, by string) error {
	at := time.Now().Unix()
	if key == "" {
		at, by = 0, ""
	}
	_, err := s.Db.Exec(`INSERT INTO cloud_account (id, key, added_at, added_by) VALUES (1, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET key = excluded.key, added_at = excluded.added_at, added_by = excluded.added_by`, key, at, by)
	return err
}

func (s *ChatStore) SetCloudBudget(limit int64, period string, userTokens int64, userPeriod string) error {
	_, err := s.Db.Exec(`INSERT INTO cloud_account (id, limit_tokens, limit_period, user_tokens, user_period) VALUES (1, ?, ?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET limit_tokens = excluded.limit_tokens, limit_period = excluded.limit_period,
			user_tokens = excluded.user_tokens, user_period = excluded.user_period`, limit, period, userTokens, userPeriod)
	return err
}

// CloudUserModels are the cloud models the user role may pick.
func (s *ChatStore) CloudUserModels() (map[string]bool, error) {
	rows, err := s.Db.Query(`SELECT model FROM cloud_models WHERE users = 1`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]bool{}
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out[m] = true
	}
	return out, rows.Err()
}

func (s *ChatStore) SetCloudUserModels(set map[string]bool) error {
	return s.tx(func(tx *sql.Tx) error {
		for m, on := range set {
			if _, err := tx.Exec(`INSERT INTO cloud_models (model, users) VALUES (?, ?) ON CONFLICT(model) DO UPDATE SET users = excluded.users`, m, on); err != nil {
				return err
			}
		}
		return nil
	})
}

// CloudAccess is one account's right to use the cloud.
type CloudAccess struct {
	UserID      string `json:"user_id"`
	Enabled     bool   `json:"enabled"`
	LimitTokens int64  `json:"limit_tokens"`
	LimitPeriod string `json:"limit_period"`
	ChangedAt   int64  `json:"changed_at,omitempty"`
}

func (s *ChatStore) CloudAccessOf(userID string) (CloudAccess, error) {
	a := CloudAccess{UserID: userID, LimitPeriod: PeriodWeek}
	err := s.Db.QueryRow(`SELECT enabled, limit_tokens, limit_period, changed_at FROM cloud_access WHERE user_id = ?`, userID).
		Scan(&a.Enabled, &a.LimitTokens, &a.LimitPeriod, &a.ChangedAt)
	if err == sql.ErrNoRows {
		return a, nil
	}
	return a, err
}

func (s *ChatStore) CloudAccessList() (map[string]CloudAccess, error) {
	rows, err := s.Db.Query(`SELECT user_id, enabled, limit_tokens, limit_period, changed_at FROM cloud_access`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]CloudAccess{}
	for rows.Next() {
		var a CloudAccess
		if err := rows.Scan(&a.UserID, &a.Enabled, &a.LimitTokens, &a.LimitPeriod, &a.ChangedAt); err != nil {
			return nil, err
		}
		out[a.UserID] = a
	}
	return out, rows.Err()
}

func (s *ChatStore) SetCloudAccess(a CloudAccess) error {
	_, err := s.Db.Exec(`INSERT INTO cloud_access (user_id, enabled, limit_tokens, limit_period, changed_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(user_id) DO UPDATE SET enabled = excluded.enabled, limit_tokens = excluded.limit_tokens,
			limit_period = excluded.limit_period, changed_at = excluded.changed_at`, a.UserID, a.Enabled, a.LimitTokens, a.LimitPeriod, time.Now().Unix())
	return err
}

// AddCloudUsage counts one cloud request for the account on that day.
func (s *ChatStore) AddCloudUsage(userID, day, model string, in, out int64) error {
	_, err := s.Db.Exec(`INSERT INTO cloud_usage (user_id, day, model, requests, input_tokens, output_tokens) VALUES (?, ?, ?, 1, ?, ?)
		ON CONFLICT(user_id, day, model) DO UPDATE SET requests = requests + 1,
			input_tokens = input_tokens + excluded.input_tokens, output_tokens = output_tokens + excluded.output_tokens`, userID, day, model, in, out)
	return err
}

// CloudUsed is the tokens counted from day on: one account's, or with all
// set everyone's.
func (s *ChatStore) CloudUsed(userID string, all bool, fromDay string) (int64, error) {
	var n sql.NullInt64
	var err error
	if all {
		err = s.Db.QueryRow(`SELECT SUM(input_tokens + output_tokens) FROM cloud_usage WHERE day >= ?`, fromDay).Scan(&n)
	} else {
		err = s.Db.QueryRow(`SELECT SUM(input_tokens + output_tokens) FROM cloud_usage WHERE user_id = ? AND day >= ?`, userID, fromDay).Scan(&n)
	}
	return n.Int64, err
}

// CloudUsageRow is what one account used of one model since a day.
type CloudUsageRow struct {
	UserID   string `json:"user_id"`
	Model    string `json:"model"`
	Requests int64  `json:"requests"`
	In       int64  `json:"input_tokens"`
	Out      int64  `json:"output_tokens"`
}

func (s *ChatStore) CloudUsage(fromDay string) ([]CloudUsageRow, error) {
	rows, err := s.Db.Query(`SELECT user_id, model, SUM(requests), SUM(input_tokens), SUM(output_tokens) FROM cloud_usage
		WHERE day >= ? GROUP BY user_id, model ORDER BY SUM(input_tokens + output_tokens) DESC`, fromDay)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []CloudUsageRow{}
	for rows.Next() {
		var r CloudUsageRow
		if err := rows.Scan(&r.UserID, &r.Model, &r.Requests, &r.In, &r.Out); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *ChatStore) PruneCloudUsage(beforeDay string) error {
	_, err := s.Db.Exec(`DELETE FROM cloud_usage WHERE day < ?`, beforeDay)
	return err
}
