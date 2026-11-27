package config

// The chat's built-in web tools (web_tools in config.yaml): web_search,
// which asks a SearXNG server the admin runs (Settings can start one with
// Docker), the fetch_url page reader (webfetch.go), their composer switches
// and the admin status at GET /api/webtools.

import (
	"fmt"
	"net/url"
)

// WebToolsConf is config.yaml's web_tools section.
type WebToolsConf struct {
	// MaxRounds caps the rounds of tool calls in one chat reply, for every
	// tool (0: 10; at most 25).
	MaxRounds int           `yaml:"max_rounds,omitempty" json:"max_rounds"`
	Search    WebSearchConf `yaml:"search,omitempty" json:"search"`
	// Fetch is the fetch_url tool (webfetch.go), on by default.
	Fetch WebFetchConf `yaml:"fetch,omitempty" json:"fetch"`
}

// WebSearchConf is the web_search tool. Searches go to a SearXNG server,
// through its JSON API: SearXNG asks the search engines (Brave with an API
// key too, if set up there), merges and ranks their results.
type WebSearchConf struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// URL is the SearXNG server, e.g. http://127.0.0.1:8888. Its
	// settings.yml must list json in search.formats (the one in deploy/ does).
	URL string `yaml:"url,omitempty" json:"url"`
	// SafeSearch is off, moderate (default) or strict.
	SafeSearch string `yaml:"safe_search,omitempty" json:"safe_search"`
	// Approve is auto (default) or ask: every search waits for the user.
	Approve string `yaml:"approve,omitempty" json:"approve"`
	// Users lets accounts with the user role search (default true).
	Users *bool `yaml:"users,omitempty" json:"users,omitempty"`

	// The keys of the engines AI Hub used to ask itself, read only to say
	// what replaced them.
	OldEngines   []string `yaml:"engines,omitempty" json:"-"`
	OldBraveEnv  string   `yaml:"brave_api_key_env,omitempty" json:"-"`
	OldSuspended string   `yaml:"max_suspend,omitempty" json:"-"`
}

// DefaultSearXNGURL is where deploy/docker-compose.yml's SearXNG answers.
const DefaultSearXNGURL = "http://127.0.0.1:8888"

func (w WebToolsConf) Check() error {
	if w.MaxRounds < 0 || w.MaxRounds > MaxToolRounds {
		return fmt.Errorf("web_tools.max_rounds must be from 1 to %d (0 means %d)", MaxToolRounds, DefaultToolRounds)
	}
	s := w.Search
	if len(s.OldEngines) > 0 || s.OldBraveEnv != "" || s.OldSuspended != "" {
		return fmt.Errorf("web_tools.search: engines, brave_api_key_env and max_suspend are gone, because web search asks SearXNG now: remove them and set url to your SearXNG, like %s (Settings, Web tools can start one with Docker)", DefaultSearXNGURL)
	}
	if s.Enabled && s.URL == "" {
		return fmt.Errorf("web_tools.search.url is required: the address of your SearXNG server, like %s", DefaultSearXNGURL)
	}
	if s.URL != "" {
		u, err := url.Parse(s.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return fmt.Errorf("web_tools.search.url %q must be an http(s) address like %s", s.URL, DefaultSearXNGURL)
		}
	}
	switch s.SafeSearch {
	case "", "off", "moderate", "strict":
	default:
		return fmt.Errorf("web_tools.search.safe_search must be off, moderate or strict")
	}
	switch s.Approve {
	case "", ApproveAuto, ApproveAsk:
	default:
		return fmt.Errorf("web_tools.search.approve must be auto or ask")
	}
	return w.Fetch.check()
}

// SafeLevel is SearXNG's safesearch parameter: 0 off, 1 moderate, 2 strict.
func (s WebSearchConf) SafeLevel() int {
	switch s.SafeSearch {
	case "off":
		return 0
	case "strict":
		return 2
	}
	return 1
}

func (s WebSearchConf) UsersMay() bool { return s.Users == nil || *s.Users }

const ApproveAuto = "auto"

const ApproveAsk = "ask"

const DefaultToolRounds = 10

const MaxToolRounds = 25
