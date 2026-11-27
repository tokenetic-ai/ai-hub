package config

import (
	"encoding/json"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// APIKey is one key for the /v1 API: whose it is and how much it may use. A
// key written as a plain string in config.yaml (the older form) has no name
// and no limits.
type APIKey struct {
	Name string `yaml:"name,omitempty" json:"name"`
	Key  string `yaml:"key" json:"key"`
	// RPM is requests per minute, Concurrent requests at the same time; 0 is
	// no limit.
	RPM        int `yaml:"rpm,omitempty" json:"rpm"`
	Concurrent int `yaml:"concurrent,omitempty" json:"concurrent"`
	// Models are the instances the key may use, by name or path.Match
	// pattern ("qwen*"); none is every model.
	Models []string `yaml:"models,omitempty" json:"models,omitempty"`
	// Expires is the last day the key works (until midnight, server time),
	// or an RFC 3339 time; "" never.
	Expires string `yaml:"expires,omitempty" json:"expires,omitempty"`
	// DailyTokens caps input + output tokens per server-local day; 0 is no cap.
	DailyTokens int64 `yaml:"daily_tokens,omitempty" json:"daily_tokens,omitempty"`

	ExpiresAt time.Time `yaml:"-" json:"-"` // Expires parsed by cleanAPIKeys
	// ID is KeyID(Key), in what Settings shows instead of the whole key; a
	// key sent back with it and shortened or empty keeps its value.
	ID string `yaml:"-" json:"key_id,omitempty"`
}

const (
	maxKeyRPM         = 100000
	maxKeyConcurrent  = 1000
	maxKeyNameLen     = 64
	maxKeyModels      = 100
	maxKeyPatternLen  = 128
	maxKeyDailyTokens = 1_000_000_000_000
)

var apiKeyFields = []string{"name", "key", "rpm", "concurrent", "models", "expires", "daily_tokens"}

func (k *APIKey) UnmarshalYAML(n *yaml.Node) error {
	if n.Kind == yaml.ScalarNode {
		*k = APIKey{}
		return n.Decode(&k.Key)
	}
	if n.Kind != yaml.MappingNode {
		return fmt.Errorf("api_keys: line %d: a key is a string or {%s}", n.Line, strings.Join(apiKeyFields, ", "))
	}
	// Node.Decode doesn't inherit the file decoder's KnownFields, so check
	// here: a typo'd "rmp: 30" must not silently mean no limit.
	for i := 0; i+1 < len(n.Content); i += 2 {
		if f := n.Content[i].Value; !slices.Contains(apiKeyFields, f) {
			return fmt.Errorf("api_keys: line %d: unknown field %q (use %s)", n.Content[i].Line, f, strings.Join(apiKeyFields, ", "))
		}
	}
	type plain APIKey
	var p plain
	if err := n.Decode(&p); err != nil {
		return err
	}
	*k = APIKey(p)
	return nil
}

func (k APIKey) MarshalYAML() (any, error) {
	if k.Name == "" && k.RPM == 0 && k.Concurrent == 0 && len(k.Models) == 0 && k.Expires == "" && k.DailyTokens == 0 {
		return k.Key, nil
	}
	type plain APIKey
	return plain(k), nil
}

// UnmarshalJSON takes a plain string too, as the settings API did before keys
// had names.
func (k *APIKey) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		*k = APIKey{Key: s}
		return nil
	}
	type plain APIKey
	var p plain
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	*k = APIKey(p)
	return nil
}

// Label is how logs and messages name a key: its name, else its last four
// characters.
func (k APIKey) Label() string {
	if k.Name != "" {
		return k.Name
	}
	if len(k.Key) <= 4 {
		return "…"
	}
	return "…" + k.Key[len(k.Key)-4:]
}

var apiKeyRe = regexp.MustCompile(`^[\x21-\x7e]{1,256}$`)

// CleanAPIKeys trims the keys and names and drops blank keys and repeats. A
// key is up to 256 printable ASCII characters without spaces, as it travels in
// a header; a name is up to 64 characters without control characters (it is
// written to the log) and unique. It checks the limits and parses expires.
func CleanAPIKeys(in []APIKey) ([]APIKey, error) {
	var out []APIKey
	names := map[string]bool{}
	for _, k := range in {
		k.Key, k.Name = strings.TrimSpace(k.Key), strings.TrimSpace(k.Name)
		if k.Key == "" || slices.ContainsFunc(out, func(o APIKey) bool { return o.Key == k.Key }) {
			continue
		}
		if !apiKeyRe.MatchString(k.Key) {
			return nil, fmt.Errorf("api_keys: a key must be 1-256 printable characters without spaces")
		}
		if utf8.RuneCountInString(k.Name) > maxKeyNameLen || strings.ContainsFunc(k.Name, unicode.IsControl) || !utf8.ValidString(k.Name) {
			return nil, fmt.Errorf("api_keys: the name %q must be up to %d characters, on one line", k.Name, maxKeyNameLen)
		}
		if k.Name != "" {
			if names[strings.ToLower(k.Name)] {
				return nil, fmt.Errorf("api_keys: two keys are named %q; give each its own name", k.Name)
			}
			names[strings.ToLower(k.Name)] = true
		}
		if k.RPM < 0 || k.RPM > maxKeyRPM {
			return nil, fmt.Errorf("api_keys: %s: rpm must be 0 (no limit) to %d", k.Label(), maxKeyRPM)
		}
		if k.Concurrent < 0 || k.Concurrent > maxKeyConcurrent {
			return nil, fmt.Errorf("api_keys: %s: concurrent must be 0 (no limit) to %d", k.Label(), maxKeyConcurrent)
		}
		if k.DailyTokens < 0 || k.DailyTokens > maxKeyDailyTokens {
			return nil, fmt.Errorf("api_keys: %s: daily_tokens must be 0 (no limit) to %d", k.Label(), int64(maxKeyDailyTokens))
		}
		models, err := cleanKeyModels(k.Models)
		if err != nil {
			return nil, fmt.Errorf("api_keys: %s: %w", k.Label(), err)
		}
		k.Models = models
		k.Expires = strings.TrimSpace(k.Expires)
		if k.ExpiresAt, err = parseKeyExpiry(k.Expires); err != nil {
			return nil, fmt.Errorf("api_keys: %s: %w", k.Label(), err)
		}
		out = append(out, k)
	}
	return out, nil
}

// cleanKeyModels trims a key's model names and patterns and drops blanks and
// repeats. A name needn't exist yet: the model may be added later.
func cleanKeyModels(in []string) ([]string, error) {
	var out []string
	for _, m := range in {
		m = strings.TrimSpace(m)
		if m == "" || slices.Contains(out, m) {
			continue
		}
		if utf8.RuneCountInString(m) > maxKeyPatternLen || strings.ContainsFunc(m, unicode.IsControl) || !utf8.ValidString(m) {
			return nil, fmt.Errorf("models: %q must be up to %d characters, on one line", m, maxKeyPatternLen)
		}
		if _, err := path.Match(m, "x"); err != nil {
			return nil, fmt.Errorf("models: %q isn't a valid pattern (use * and ?, like qwen*)", m)
		}
		out = append(out, m)
	}
	if len(out) > maxKeyModels {
		return nil, fmt.Errorf("models: at most %d names or patterns", maxKeyModels)
	}
	return out, nil
}

// parseKeyExpiry is when a key stops working: the midnight after a date
// (server time), or an RFC 3339 time; zero for "".
func parseKeyExpiry(s string) (time.Time, error) {
	if s == "" {
		return time.Time{}, nil
	}
	if d, err := time.ParseInLocation(time.DateOnly, s, time.Local); err == nil {
		return d.AddDate(0, 0, 1), nil
	}
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, nil
	}
	return time.Time{}, fmt.Errorf("expires %q must be a date (2027-01-31) or an RFC 3339 time (2027-01-31T18:00:00Z)", s)
}

// Expiry is when k stops working; zero when it doesn't.
func (k APIKey) Expiry() time.Time {
	if k.Expires != "" && k.ExpiresAt.IsZero() {
		t, _ := parseKeyExpiry(k.Expires)
		return t
	}
	return k.ExpiresAt
}

// ExpiredMsg is the 401 for an expired key.
func (k APIKey) ExpiredMsg() string {
	if _, err := time.Parse(time.DateOnly, k.Expires); err == nil {
		return "This API key expired on " + k.Expires + "."
	}
	return "This API key expired at " + k.Expires + "."
}

// Allows says whether k may use the instance name; a key without models may
// use every one. Names are matched ignoring case, as requests name them.
func (k APIKey) Allows(name string) bool {
	if len(k.Models) == 0 {
		return true
	}
	name = strings.ToLower(name)
	for _, p := range k.Models {
		if ok, _ := path.Match(strings.ToLower(p), name); ok {
			return true
		}
	}
	return false
}

// UsageCount is one key's use on one day.
type UsageCount struct {
	Requests     int64 `json:"requests"`
	InputTokens  int64 `json:"input_tokens"`
	OutputTokens int64 `json:"output_tokens"`
}

func (c *UsageCount) Add(o UsageCount) {
	c.Requests += o.Requests
	c.InputTokens += o.InputTokens
	c.OutputTokens += o.OutputTokens
}

// KeyUsage is what Settings shows for a key.
type KeyUsage struct {
	Today    UsageCount `json:"today"`
	Month    UsageCount `json:"month"` // the last 30 days, today included
	LastUsed int64      `json:"last_used,omitempty"`
}
