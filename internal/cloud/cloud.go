// Package cloud lets a chat use the models of an OpenAI-compatible cloud
// (Tokenetic AI Cloud, which follows OpenRouter's API) next to the local
// ones: one key per server, set by an admin and kept in chats.db; which
// accounts and which models; token budgets per day, week or month.
//
// A cloud model is not an instance of the supervisor: a reply gets a
// supervisor.Remote for it (Target), whose HTTP client is this package's
// (transport.go). So the key, the request's form, the budget check and the
// counting are all in one place, and the reply path stays the local one.
package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// Prefix marks a chat's model as a cloud model: "cloud:glm-5". An instance
// name can't hold a colon, so the two never collide.
const Prefix = "cloud:"

const (
	modelsTTL     = 10 * time.Minute
	usageKeepDays = 400
	// minReplyTokens is the least a reply is given when a budget is nearly
	// used up: a reply cut after a few words helps nobody.
	minReplyTokens   = 256
	defaultContext   = 32768
	maxModels        = 500
	stateOK          = "ok"
	stateRefused     = "refused"
	stateUnreachable = "unreachable"
)

var (
	modelIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@+-]{0,199}$`)
	keyRe     = regexp.MustCompile(`^[\x21-\x7e]{8,300}$`)

	ErrOff          = errors.New("the cloud is turned off on this server")
	ErrNotConnected = errors.New("the cloud isn't connected: an admin sets its key with the cloud button")
	// ErrNoAccess is the one answer for a model that isn't there and one
	// the account may not use, so names can't be probed.
	ErrNoAccess = errors.New("this cloud model isn't available to you")
)

// BudgetError says a budget is used up; the reply isn't started.
type BudgetError struct{ Msg string }

func (e *BudgetError) Error() string { return e.Msg }

// Who is the account a cloud request is for. Without accounts everyone is
// an admin with the ID "".
type Who struct {
	ID    string
	Admin bool
}

// Model is one cloud model as the cloud lists it.
type Model struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Context   int    `json:"context"`
	MaxOutput int    `json:"max_output,omitempty"`
	Vision    bool   `json:"vision"`
	Tools     bool   `json:"tools"`
	Reasoning bool   `json:"reasoning"`
	// Users: accounts with access may pick it (admins always may).
	Users bool `json:"users"`
}

type Service struct {
	conf config.CloudConf
	st   *store.ChatStore
	hc   *http.Client
	sem  chan struct{}
	// Now is the clock of the budgets' periods; tests set it.
	Now func() time.Time
	// Event tells the activity feed; nil in tests.
	Event func(msg string)

	mu      sync.Mutex
	key     string
	models  []Model
	fetched time.Time
	state   string // "", ok, refused, unreachable
	checked time.Time
	// fetching makes concurrent list reads share one request.
	fetching chan struct{}
}

// New is nil when the cloud is off in the config.
func New(conf config.CloudConf, st *store.ChatStore) *Service {
	if !conf.On() || st == nil {
		return nil
	}
	s := &Service{conf: conf, st: st, Now: time.Now, sem: make(chan struct{}, conf.Concurrent())}
	s.hc = &http.Client{
		Transport: &http.Transport{
			// The key goes only where the config file says: no proxy from
			// the environment, and no redirect is ever followed.
			Proxy:                 nil,
			DialContext:           (&net.Dialer{Timeout: 15 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 5 * time.Minute,
			IdleConnTimeout:       90 * time.Second,
			MaxIdleConnsPerHost:   8,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if a, err := st.CloudAccount(); err != nil {
		log.Printf("cloud: reading the account: %v", err)
	} else {
		s.key = a.Key
	}
	if err := st.PruneCloudUsage(store.CloudDay(time.Now().AddDate(0, 0, -usageKeepDays))); err != nil {
		log.Printf("cloud: pruning usage: %v", err)
	}
	return s
}

func (s *Service) Connected() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.key != ""
}

func (s *Service) event(format string, a ...any) {
	if s.Event != nil {
		s.Event(fmt.Sprintf(format, a...))
	}
}

// maskKey shows a key's ends only: ai-1234…cdef.
func maskKey(k string) string {
	if len(k) < 12 {
		return "…"
	}
	return k[:7] + "…" + k[len(k)-4:]
}

// fetchModels reads the cloud's model list with key. refused: the cloud
// answered that the key isn't valid.
func (s *Service) fetchModels(ctx context.Context, key string) (models []Model, refused bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.conf.URL()+"/v1/models", nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("User-Agent", userAgent)
	resp, err := s.hc.Do(req)
	if err != nil {
		log.Printf("cloud: reading the model list: %v", scrub(err, key))
		return nil, false, errors.New("the cloud didn't answer")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, true, errors.New("the cloud doesn't accept this key")
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("the cloud answered %d to the model list", resp.StatusCode)
	}
	var out struct {
		Data []struct {
			ID            string `json:"id"`
			Name          string `json:"name"`
			ContextLength int    `json:"context_length"`
			MaxCompletion int    `json:"max_completion_tokens"`
			TopProvider   struct {
				MaxCompletion int `json:"max_completion_tokens"`
			} `json:"top_provider"`
			Architecture struct {
				Input []string `json:"input_modalities"`
			} `json:"architecture"`
			Supported *[]string `json:"supported_parameters"`
		} `json:"data"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out); err != nil {
		return nil, false, errors.New("the cloud sent a model list AI Hub can't read")
	}
	for _, d := range out.Data {
		if !modelIDRe.MatchString(d.ID) || len(models) >= maxModels {
			continue
		}
		m := Model{ID: d.ID, Name: textx.TruncateRunes(strings.TrimSpace(d.Name), 100), Context: d.ContextLength, MaxOutput: d.MaxCompletion}
		if m.Name == "" {
			m.Name = d.ID
		}
		if m.Context <= 0 {
			m.Context = defaultContext
		}
		if m.MaxOutput <= 0 {
			m.MaxOutput = d.TopProvider.MaxCompletion
		}
		for _, in := range d.Architecture.Input {
			m.Vision = m.Vision || in == "image"
		}
		// A list that doesn't say what a model supports: no tools (a call
		// it can't make would fail the reply), the thinking switch shown.
		m.Reasoning = d.Supported == nil
		if d.Supported != nil {
			for _, p := range *d.Supported {
				m.Tools = m.Tools || p == "tools"
				m.Reasoning = m.Reasoning || p == "reasoning"
			}
		}
		models = append(models, m)
	}
	sort.SliceStable(models, func(i, j int) bool { return strings.ToLower(models[i].Name) < strings.ToLower(models[j].Name) })
	return models, false, nil
}

// scrub keeps a key out of an error's text.
func scrub(err error, key string) string {
	if key == "" {
		return err.Error()
	}
	return strings.ReplaceAll(err.Error(), key, "[key]")
}

// Connect checks key against the cloud's model list and stores it. A key
// the cloud refuses, or that can't be checked, isn't stored.
func (s *Service) Connect(ctx context.Context, key, by string) error {
	key = strings.TrimSpace(key)
	if !keyRe.MatchString(key) {
		return errors.New("that doesn't look like an API key")
	}
	models, _, err := s.fetchModels(ctx, key)
	if err != nil {
		return err
	}
	if err := s.st.SetCloudKey(key, by); err != nil {
		return err
	}
	s.mu.Lock()
	s.key, s.models, s.fetched, s.state, s.checked = key, models, time.Now(), stateOK, time.Now()
	s.mu.Unlock()
	s.event("cloud connected (%d models)", len(models))
	return nil
}

// Disconnect forgets the key; budgets, access and usage stay.
func (s *Service) Disconnect() error {
	if err := s.st.SetCloudKey("", ""); err != nil {
		return err
	}
	s.mu.Lock()
	s.key, s.models, s.fetched, s.state = "", nil, time.Time{}, ""
	s.mu.Unlock()
	s.event("cloud disconnected")
	return nil
}

// Refresh reads the model list again now.
func (s *Service) Refresh(ctx context.Context) error {
	_, err := s.list(ctx, true)
	return err
}

// list is the cloud's models, read again when older than modelsTTL (or
// fresh is set); a list that can't be read leaves the last one standing.
func (s *Service) list(ctx context.Context, fresh bool) ([]Model, error) {
	s.mu.Lock()
	key := s.key
	if key == "" {
		s.mu.Unlock()
		return nil, ErrNotConnected
	}
	if !fresh && !s.fetched.IsZero() && time.Since(s.fetched) < modelsTTL {
		defer s.mu.Unlock()
		return s.models, nil
	}
	if wait := s.fetching; wait != nil {
		s.mu.Unlock()
		select {
		case <-wait:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.fetched.IsZero() {
			return nil, errors.New("the cloud didn't answer")
		}
		return s.models, nil
	}
	done := make(chan struct{})
	s.fetching = done
	s.mu.Unlock()

	models, refused, err := s.fetchModels(ctx, key)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.fetching = nil
	close(done)
	if s.key != key {
		return nil, ErrNotConnected
	}
	s.checked = time.Now()
	switch {
	case err == nil:
		s.models, s.fetched, s.state = models, time.Now(), stateOK
	case refused:
		s.state = stateRefused
	default:
		s.state = stateUnreachable
	}
	if err != nil && s.fetched.IsZero() {
		return nil, err
	}
	// An old list is better than none: the request itself will say what
	// is wrong.
	return s.models, nil
}

func (s *Service) noteRefused() {
	s.mu.Lock()
	s.state, s.checked = stateRefused, time.Now()
	s.mu.Unlock()
}

// ModelsFor are the models who may pick, with each one's Users switch.
func (s *Service) ModelsFor(ctx context.Context, who Who) ([]Model, error) {
	if s == nil {
		return nil, ErrOff
	}
	all, err := s.list(ctx, false)
	if err != nil {
		return nil, err
	}
	on, err := s.st.CloudUserModels()
	if err != nil {
		return nil, err
	}
	if !who.Admin {
		a, err := s.st.CloudAccessOf(who.ID)
		if err != nil || !a.Enabled {
			return nil, ErrNoAccess
		}
	}
	out := make([]Model, 0, len(all))
	for _, m := range all {
		m.Users = on[m.ID]
		if who.Admin || m.Users {
			out = append(out, m)
		}
	}
	return out, nil
}

func (s *Service) model(ctx context.Context, who Who, id string) (Model, error) {
	models, err := s.ModelsFor(ctx, who)
	if err != nil {
		return Model{}, err
	}
	for _, m := range models {
		if m.ID == id {
			return m, nil
		}
	}
	return Model{}, ErrNoAccess
}

// Budget is one limit and how much of it is used in its current period.
type Budget struct {
	Tokens int64  `json:"tokens"` // 0 = no limit
	Period string `json:"period"`
	Used   int64  `json:"used"`
	// Resets is when the period ends, Unix seconds.
	Resets int64 `json:"resets"`
}

func (b Budget) left() int64 { return b.Tokens - b.Used }

func (s *Service) budget(tokens int64, period, userID string, all bool) (Budget, error) {
	now := s.Now()
	b := Budget{Tokens: tokens, Period: period, Resets: store.PeriodEnd(period, now).Unix()}
	used, err := s.st.CloudUsed(userID, all, store.CloudDay(store.PeriodStart(period, now)))
	b.Used = used
	return b, err
}

// budgets are who's own limit (nil for an admin, who has none) and the
// server's.
func (s *Service) budgets(who Who) (own *Budget, server Budget, err error) {
	acct, err := s.st.CloudAccount()
	if err != nil {
		return nil, server, err
	}
	if server, err = s.budget(acct.LimitTokens, acct.LimitPeriod, "", true); err != nil {
		return nil, server, err
	}
	if who.Admin {
		return nil, server, nil
	}
	a, err := s.st.CloudAccessOf(who.ID)
	if err != nil {
		return nil, server, err
	}
	b, err := s.budget(a.LimitTokens, a.LimitPeriod, who.ID, false)
	return &b, server, err
}

// Left is how many tokens who may still use (limited false: no limit
// applies), or a BudgetError once a budget is used up.
func (s *Service) Left(who Who) (left int64, limited bool, err error) {
	own, server, err := s.budgets(who)
	if err != nil {
		return 0, false, err
	}
	now := s.Now()
	if own != nil && own.Tokens > 0 {
		if own.left() <= 0 {
			return 0, true, &BudgetError{fmt.Sprintf("You've used your %s cloud tokens for %s. The limit starts again %s. Local models still work.",
				kTokens(own.Tokens), periodName(own.Period, now), resetName(own.Period, now))}
		}
		left, limited = own.left(), true
	}
	if server.Tokens > 0 {
		if server.left() <= 0 {
			return 0, true, &BudgetError{fmt.Sprintf("This server's cloud budget for %s is used up. It starts again %s. Local models still work.",
				periodName(server.Period, now), resetName(server.Period, now))}
		}
		if !limited || server.left() < left {
			left, limited = server.left(), true
		}
	}
	return left, limited, nil
}

func periodName(period string, now time.Time) string {
	switch period {
	case store.PeriodDay:
		return "today"
	case store.PeriodWeek:
		return "this week"
	}
	return now.Format("January")
}

func resetName(period string, now time.Time) string {
	end := store.PeriodEnd(period, now)
	switch period {
	case store.PeriodDay:
		return "tomorrow"
	case store.PeriodWeek:
		return "on Monday"
	}
	return "on " + end.Format("2 January")
}

func kTokens(n int64) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}

// Target is the cloud model id as something a reply can run on, for who.
// It checks that who may use the model and has budget left; the name is
// Prefix + id.
func (s *Service) Target(ctx context.Context, who Who, id string) (*supervisor.Instance, error) {
	if s == nil {
		return nil, ErrOff
	}
	m, err := s.model(ctx, who, id)
	if err != nil {
		return nil, err
	}
	if _, _, err := s.Left(who); err != nil {
		return nil, err
	}
	inst := supervisor.NewRemote(Prefix+m.ID, &supervisor.Remote{
		Base:   s.conf.URL(),
		Props:  supervisor.InstanceProps{NCtx: m.Context, Slots: 1, Vision: m.Vision, Thinking: m.Reasoning, Tools: m.Tools, ParallelTools: m.Tools},
		Client: &http.Client{Transport: &transport{s: s, who: who, model: m}},
	})
	inst.Conf.Model = m.ID
	return inst, nil
}

func (s *Service) record(who Who, model string, in, out int64) {
	if in < 0 {
		in = 0
	}
	if out < 0 {
		out = 0
	}
	if err := s.st.AddCloudUsage(who.ID, store.CloudDay(s.Now()), model, in, out); err != nil {
		log.Printf("cloud: counting a request: %v", err)
	}
}
