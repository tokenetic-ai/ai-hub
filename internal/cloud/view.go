package cloud

import (
	"context"
	"errors"
	"net/url"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// AccessView is one account's cloud access for the admin's list.
type AccessView struct {
	Enabled bool   `json:"enabled"`
	Tokens  int64  `json:"limit_tokens"`
	Period  string `json:"limit_period"`
	Used    int64  `json:"used"`
}

// View is what GET /api/cloud shows who.
type View struct {
	// Available: who may use the cloud (or, an admin, set it up).
	Available bool `json:"available"`
	Connected bool `json:"connected"`
	Admin     bool `json:"admin,omitempty"`
	// Host is where chats on a cloud model are sent.
	Host   string  `json:"host,omitempty"`
	Models []Model `json:"models"`
	// Mine is who's own limit; nil for admins, who have none.
	Mine *Budget `json:"mine,omitempty"`
	// Low: under a tenth of a limit is left.
	Left *int64 `json:"left,omitempty"`

	// Admins only from here.
	State   string  `json:"state,omitempty"` // ok, refused, unreachable
	Checked int64   `json:"checked,omitempty"`
	Key     string  `json:"key,omitempty"` // masked
	AddedAt int64   `json:"added_at,omitempty"`
	AddedBy string  `json:"added_by,omitempty"`
	Server  *Budget `json:"server,omitempty"`
	// UserTokens and UserPeriod are what a newly enabled account gets.
	UserTokens int64                 `json:"user_tokens,omitempty"`
	UserPeriod string                `json:"user_period,omitempty"`
	Access     map[string]AccessView `json:"access,omitempty"`
}

// View never holds the key itself.
func (s *Service) View(ctx context.Context, who Who) (View, error) {
	v := View{Models: []Model{}}
	if s == nil {
		return v, nil
	}
	v.Connected = s.Connected()
	if u, err := url.Parse(s.conf.URL()); err == nil {
		v.Host = u.Host
	}
	if !who.Admin {
		a, err := s.st.CloudAccessOf(who.ID)
		if err != nil {
			return v, err
		}
		if !a.Enabled || !v.Connected {
			return View{Models: []Model{}}, nil
		}
	}
	v.Available, v.Admin = true, who.Admin
	if v.Connected {
		models, err := s.ModelsFor(ctx, who)
		if err != nil && !errors.Is(err, ErrNoAccess) && !who.Admin {
			return v, err
		}
		if models != nil {
			v.Models = models
		}
	}
	own, server, err := s.budgets(who)
	if err != nil {
		return v, err
	}
	v.Mine = own
	if left, limited, err := s.Left(who); limited {
		if err != nil {
			left = 0
		}
		v.Left = &left
	}
	if !who.Admin {
		return v, nil
	}
	acct, err := s.st.CloudAccount()
	if err != nil {
		return v, err
	}
	s.mu.Lock()
	v.State, v.Checked = s.state, s.checked.Unix()
	if s.checked.IsZero() {
		v.Checked = 0
	}
	if s.key != "" {
		v.Key = maskKey(s.key)
	}
	s.mu.Unlock()
	v.AddedAt, v.AddedBy = acct.AddedAt, acct.AddedBy
	v.Server, v.UserTokens, v.UserPeriod = &server, acct.UserTokens, acct.UserPeriod
	list, err := s.st.CloudAccessList()
	if err != nil {
		return v, err
	}
	v.Access = map[string]AccessView{}
	for id, a := range list {
		b, err := s.budget(a.LimitTokens, a.LimitPeriod, id, false)
		if err != nil {
			return v, err
		}
		v.Access[id] = AccessView{Enabled: a.Enabled, Tokens: a.LimitTokens, Period: a.LimitPeriod, Used: b.Used}
	}
	return v, nil
}

// Mine reports whether who may use the cloud now.
func (s *Service) Mine(who Who) bool {
	if s == nil || !s.Connected() {
		return false
	}
	if who.Admin {
		return true
	}
	a, err := s.st.CloudAccessOf(who.ID)
	return err == nil && a.Enabled
}

// SetModels switches which models the user role may pick.
func (s *Service) SetModels(set map[string]bool) error {
	for id := range set {
		if !modelIDRe.MatchString(id) {
			return errors.New("not a model id: " + id)
		}
	}
	return s.st.SetCloudUserModels(set)
}

const maxBudget = int64(1) << 50

func checkLimit(tokens int64, period string) error {
	if tokens < 0 || tokens > maxBudget {
		return errors.New("a token limit must be 0 (none) or more")
	}
	if !store.ValidPeriod(period) {
		return errors.New("a period is day, week or month")
	}
	return nil
}

// SetBudget sets the server's budget and what new accounts get.
func (s *Service) SetBudget(limit int64, period string, userTokens int64, userPeriod string) error {
	if err := checkLimit(limit, period); err != nil {
		return err
	}
	if err := checkLimit(userTokens, userPeriod); err != nil {
		return err
	}
	if err := s.st.SetCloudBudget(limit, period, userTokens, userPeriod); err != nil {
		return err
	}
	s.event("cloud budget changed")
	return nil
}

// SetAccess turns the cloud on or off for one account, with its limit. An
// empty period takes the default for new accounts.
func (s *Service) SetAccess(userID, name string, enabled bool, tokens *int64, period string) error {
	acct, err := s.st.CloudAccount()
	if err != nil {
		return err
	}
	a := store.CloudAccess{UserID: userID, Enabled: enabled, LimitTokens: acct.UserTokens, LimitPeriod: acct.UserPeriod}
	if tokens != nil {
		a.LimitTokens = *tokens
	}
	if period != "" {
		a.LimitPeriod = period
	}
	if err := checkLimit(a.LimitTokens, a.LimitPeriod); err != nil {
		return err
	}
	if err := s.st.SetCloudAccess(a); err != nil {
		return err
	}
	if enabled {
		s.event("cloud turned on for %s", name)
	} else {
		s.event("cloud turned off for %s", name)
	}
	return nil
}

// Usage is what each account used of each model in the current period.
func (s *Service) Usage(period string) ([]store.CloudUsageRow, error) {
	if !store.ValidPeriod(period) {
		period = store.PeriodMonth
	}
	return s.st.CloudUsage(store.CloudDay(store.PeriodStart(period, s.Now())))
}
