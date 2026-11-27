package config

import (
	"fmt"
	"net"
	"net/url"
	"strings"
)

// CloudConf is the cloud a chat may use next to the local models. It decides
// where chats and the cloud key are sent, so like tika it is set only in
// the config file: the settings API has no field for it and config import
// rejects any change. The key itself, who may use it and the budgets are
// not here: an admin sets them in the UI and they are kept in chats.db.
type CloudConf struct {
	// Enabled shows the cloud in the UI; nothing leaves the machine until an
	// admin pastes a key. Unset means on.
	Enabled *bool `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	// BaseURL is the OpenAI-compatible API, ending in /v1.
	BaseURL string `yaml:"base_url,omitempty" json:"base_url,omitempty"`
	// MaxConcurrent bounds the cloud requests in flight.
	MaxConcurrent int `yaml:"max_concurrent,omitempty" json:"max_concurrent,omitempty"`
}

const (
	DefaultCloudURL        = "https://api.tokenetic.ai/v1"
	DefaultCloudConcurrent = 4
	maxCloudConcurrent     = 64
)

func (c CloudConf) On() bool { return c.Enabled == nil || *c.Enabled }

// URL is the API's address without the trailing /v1.
func (c CloudConf) URL() string {
	u := c.BaseURL
	if u == "" {
		u = DefaultCloudURL
	}
	return strings.TrimSuffix(strings.TrimRight(u, "/"), "/v1")
}

func (c CloudConf) Concurrent() int {
	if c.MaxConcurrent <= 0 {
		return DefaultCloudConcurrent
	}
	return c.MaxConcurrent
}

func (c CloudConf) Check() error {
	if c.MaxConcurrent < 0 || c.MaxConcurrent > maxCloudConcurrent {
		return fmt.Errorf("cloud.max_concurrent must be 0-%d", maxCloudConcurrent)
	}
	if c.BaseURL == "" {
		return nil
	}
	u, err := url.Parse(c.BaseURL)
	bad := fmt.Errorf("cloud.base_url %q must be an https address ending in /v1, like %s", c.BaseURL, DefaultCloudURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/v1") {
		return bad
	}
	switch u.Scheme {
	case "https":
	case "http":
		// Plain http only to this machine (a test server).
		if ip := net.ParseIP(u.Hostname()); u.Hostname() != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return bad
		}
	default:
		return bad
	}
	return nil
}
