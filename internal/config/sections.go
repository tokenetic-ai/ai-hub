package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
)

// A section is a part of config.yaml an admin edits as a whole in Settings:
// an add-on (the image reader, voices, Docs...), the network, the programs
// AI Hub runs. The features they set up are made when AI Hub starts, so a
// change applies after a restart, which Settings offers.
type section struct {
	get func(c *Config) any
	set func(c *Config, raw []byte) error
	// sensitive says why a change from old to c needs the admin's password
	// again: it makes AI Hub run another program or start one with other
	// arguments, or lets more of the network or the internet in. "" when it
	// doesn't.
	sensitive func(old, c *Config) string
	// programs checks the program paths the change sets, when they changed.
	programs func(old, c *Config) error
}

// group makes a section of the value get reads and put writes back.
func group[T any](get func(c *Config) T, put func(c *Config, v T), sens func(old, c T) string, programs func(old, c T) error) section {
	return section{
		get: func(c *Config) any { return get(c) },
		set: func(c *Config, raw []byte) error {
			var v T
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&v); err != nil {
				return err
			}
			put(c, v)
			return nil
		},
		sensitive: func(old, c *Config) string {
			if sens == nil {
				return ""
			}
			return sens(get(old), get(c))
		},
		programs: func(old, c *Config) error {
			if programs == nil {
				return nil
			}
			return programs(get(old), get(c))
		},
	}
}

// ProgramsSection is the program that runs the models, and more folders to
// find model files in.
type ProgramsSection struct {
	ServerBin string   `json:"server_bin"`
	ModelDirs []string `json:"model_dirs"`
}

// NetworkSection is the port AI Hub answers on, and which host names and web
// pages may reach it.
type NetworkSection struct {
	ManagerPort  int      `json:"manager_port"`
	AllowedHosts []string `json:"allowed_hosts"`
	CORSOrigins  []string `json:"cors_origins"`
}

// HealthSection is how long a health check may take and how many may fail
// before a model counts as unhealthy.
type HealthSection struct {
	HealthCheckTimeout Duration `json:"health_check_timeout"`
	UnhealthyAfter     int      `json:"unhealthy_after"`
}

// remoteURLChange is why when c is a new address on another machine: a
// service on this one (localhost, 127.0.0.1, ::1), like the ones Settings
// starts with Docker, needs no password.
func remoteURLChange(old, c, why string) string {
	if c == "" || c == old {
		return ""
	}
	u, err := url.Parse(c)
	if err != nil {
		return why
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" || strings.HasSuffix(h, ".localhost") {
		return ""
	}
	if ip := net.ParseIP(h); ip != nil && ip.IsLoopback() {
		return ""
	}
	return why
}

// hostNameRe is a host name: letters, digits and dashes, dot-separated.
var hostNameRe = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?(\.[A-Za-z0-9]([A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*$`)

// validHost is a host the model servers may listen on: an IP address or a
// host name.
func validHost(h string) bool { return net.ParseIP(h) != nil || hostNameRe.MatchString(h) }

// hostChange is why a new host for the model servers needs the password:
// anything but this machine lets the network use the models directly,
// without signing in or an API key. "" when it stays here or is unchanged.
func hostChange(old, c string) string {
	if c == "" || c == old {
		return ""
	}
	if ip := net.ParseIP(c); c == "localhost" || (ip != nil && ip.IsLoopback()) {
		return ""
	}
	return "it lets other machines use the models directly, without signing in"
}

// changed is why when c sets a new value: clearing one (turning the
// feature off, or back to its default) needs no password.
func changed(old, c string, why string) string {
	if c != "" && old != c {
		return why
	}
	return ""
}

var sections = map[string]section{
	"programs": group(
		func(c *Config) ProgramsSection {
			return ProgramsSection{ServerBin: c.ServerBin, ModelDirs: append([]string{}, c.ModelDirs...)}
		},
		func(c *Config, v ProgramsSection) { c.ServerBin, c.ModelDirs = v.ServerBin, v.ModelDirs },
		func(old, c ProgramsSection) string {
			return changed(old.ServerBin, c.ServerBin, "it changes the program that runs the models")
		},
		func(old, c ProgramsSection) error {
			if old.ServerBin == c.ServerBin {
				return nil
			}
			return checkProgram("server_bin", c.ServerBin)
		}),
	"network": group(
		func(c *Config) NetworkSection {
			return NetworkSection{ManagerPort: c.ManagerPort, AllowedHosts: append([]string{}, c.AllowedHosts...), CORSOrigins: append([]string{}, c.CORSOrigins...)}
		},
		func(c *Config, v NetworkSection) {
			c.ManagerPort, c.AllowedHosts, c.CORSOrigins = v.ManagerPort, v.AllowedHosts, v.CORSOrigins
		},
		func(old, c NetworkSection) string {
			if !slices.Equal(old.AllowedHosts, c.AllowedHosts) || !slices.Equal(old.CORSOrigins, c.CORSOrigins) {
				return "it lets more host names or web pages reach AI Hub"
			}
			return ""
		}, nil),
	"health": group(
		func(c *Config) HealthSection {
			return HealthSection{HealthCheckTimeout: c.HealthCheckTimeout, UnhealthyAfter: c.UnhealthyAfter}
		},
		func(c *Config, v HealthSection) {
			c.HealthCheckTimeout, c.UnhealthyAfter = v.HealthCheckTimeout, v.UnhealthyAfter
		},
		nil, nil),
	"public_api": group(
		func(c *Config) PublicAPIConf { return c.PublicAPI },
		func(c *Config, v PublicAPIConf) { c.PublicAPI = v },
		func(old, c PublicAPIConf) string {
			if c.TailscaleFunnel && old != c {
				return "it decides whether AI Hub's API is open to the internet"
			}
			return ""
		},
		func(old, c PublicAPIConf) error {
			if old.TailscaleBin == c.TailscaleBin || c.TailscaleBin == "" {
				return nil
			}
			return checkProgram("public_api.tailscale_bin", c.TailscaleBin)
		}),
	"mcp": group(
		func(c *Config) MCPConf { return c.MCP },
		func(c *Config, v MCPConf) { c.MCP = v },
		func(old, c MCPConf) string {
			if mcpAdds(old, c) {
				return "MCP servers run programs or connect to services, and get the chats' tool calls"
			}
			return ""
		},
		func(old, c MCPConf) error {
			before := old.All()
			for _, id := range c.Ids() {
				s := c.All()[id]
				if s.Command == "" || before[id].Command == s.Command {
					continue
				}
				if err := checkProgram("mcp server "+id+" command", s.Command); err != nil {
					return err
				}
			}
			return nil
		}),
	"image_generation": group(
		func(c *Config) ImageGenConf { return c.ImageGeneration },
		func(c *Config, v ImageGenConf) { c.ImageGeneration = v },
		func(old, c ImageGenConf) string {
			return firstReason(changed(old.ServerBin, c.ServerBin, "it changes the program that makes images"), argsChange(old.args(), c.args()))
		},
		func(old, c ImageGenConf) error {
			if old.ServerBin == c.ServerBin || c.ServerBin == "" {
				return nil
			}
			return checkProgram("image_generation.server_bin", c.ServerBin)
		}),
	"text_to_speech": group(
		func(c *Config) SpeechConf { return c.TextToSpeech },
		func(c *Config, v SpeechConf) { c.TextToSpeech = v },
		func(old, c SpeechConf) string {
			return firstReason(changed(old.ServerBin, c.ServerBin, "it changes the program that reads replies aloud"), argsChange(old.args(), c.args()))
		},
		func(old, c SpeechConf) error {
			if old.ServerBin == c.ServerBin || c.ServerBin == "" {
				return nil
			}
			return checkProgram("text_to_speech.server_bin", c.ServerBin)
		}),
	"cloud": group(
		func(c *Config) CloudConf { return c.Cloud },
		func(c *Config, v CloudConf) { c.Cloud = v },
		func(old, c CloudConf) string {
			return changed(old.BaseURL, c.BaseURL, "it changes where cloud chats and the cloud key are sent")
		}, nil),
	"image_recognition": group(
		func(c *Config) ImageRecConf { return c.ImageRecognition },
		func(c *Config, v ImageRecConf) { c.ImageRecognition = v },
		func(old, c ImageRecConf) string { return argsChange(old.args(), c.args()) }, nil),
	"prompt_enhancer": group(
		func(c *Config) PromptEnhancerConf { return c.PromptEnhancer },
		func(c *Config, v PromptEnhancerConf) { c.PromptEnhancer = v },
		func(old, c PromptEnhancerConf) string { return argsChange(old.args(), c.args()) }, nil),
	"docs": group(
		func(c *Config) DocsConf { return c.Docs },
		func(c *Config, v DocsConf) { c.Docs = v },
		func(old, c DocsConf) string { return argsChange(old.args(), c.args()) }, nil),
	"tika": group(
		func(c *Config) TikaConf { return c.Tika },
		func(c *Config, v TikaConf) { c.Tika = v },
		func(old, c TikaConf) string {
			return remoteURLChange(old.URL, c.URL, "it sends attached documents to another machine")
		}, nil),
	"crawler": group(
		func(c *Config) CrawlerConf { return c.Crawler },
		func(c *Config, v CrawlerConf) { c.Crawler = v },
		crawlerChange, checkCrawlerPrograms),
	"web_tools": group(
		func(c *Config) WebToolsConf { return c.WebTools },
		func(c *Config, v WebToolsConf) { c.WebTools = v },
		func(old, c WebToolsConf) string {
			if !slices.Equal(old.Fetch.AllowHosts, c.Fetch.AllowHosts) {
				return "it lets page reading open addresses on your private network"
			}
			return remoteURLChange(old.Search.URL, c.Search.URL, "it sends the chats' web searches to another machine")
		}, nil),
}

// SectionNames are the sections Settings edits, sorted.
func SectionNames() []string {
	out := make([]string, 0, len(sections))
	for k := range sections {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// Sections are every section's current value, by name.
func (cfg *Config) Sections() map[string]any {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	out := make(map[string]any, len(sections))
	for k, s := range sections {
		out[k] = s.get(cfg)
	}
	return out
}

// SectionsSig sums every section, so a change since AI Hub started (that a
// restart has yet to apply) shows.
func (cfg *Config) SectionsSig() string {
	b, _ := json.Marshal(cfg.Sections()) // map keys come out sorted
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var (
	// ErrUnknownSection is a section name Settings doesn't edit.
	ErrUnknownSection = errors.New("no such settings section")
	// ErrConfirmNeeded means the change needs the admin's password again;
	// SetSection returns why with it, and changes nothing.
	ErrConfirmNeeded = errors.New("confirm this change with your password")
)

// SetSection replaces one section with raw (its JSON, every field), checks
// the whole config as a load would, checks the program paths it changes and
// saves it. A sensitive change (see section.sensitive) is made only when
// confirmed (the caller checked the admin's password); otherwise it returns
// the reason with ErrConfirmNeeded and changes nothing. The change applies
// after a restart.
func (cfg *Config) SetSection(name string, raw []byte, confirmed bool) (reason string, err error) {
	s, ok := sections[name]
	if !ok {
		return "", ErrUnknownSection
	}
	cfg.Mu.Lock()
	defer cfg.Mu.Unlock()
	prev := cfg.snapshotLocked()
	next := cfg.snapshotLocked()
	if err := s.set(next, raw); err != nil {
		return "", fmt.Errorf("invalid %s settings: %w", name, err)
	}
	// Rejoin the legacy spellings a load folds, so a section reads the same
	// whichever way the file had it.
	for i := range next.Instances {
		next.Instances[i].GPUID = nil
	}
	if err := next.Validate(); err != nil {
		return "", err
	}
	if err := s.programs(prev, next); err != nil {
		return "", err
	}
	reason = s.sensitive(prev, next)
	if reason != "" && !confirmed {
		return reason, ErrConfirmNeeded
	}
	cfg.ApplyLocked(next)
	if err := cfg.saveOrRollbackLocked(prev); err != nil {
		return "", err
	}
	return reason, nil
}

// SensitiveChanges lists why importing n instead of cfg needs the admin's
// password again: one reason per section whose change is sensitive, then a
// host off this machine, a new API key, another backup folder and changed
// extra arguments of the global settings and the instances.
func (cfg *Config) SensitiveChanges(n *Config) []string {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	var out []string
	for _, name := range SectionNames() {
		if r := sections[name].sensitive(cfg, n); r != "" {
			out = append(out, name+": "+r)
		}
	}
	if r := hostChange(cfg.Host, n.Host); r != "" {
		out = append(out, "host: "+r)
	}
	if keysAdded(cfg.APIKeys, n.APIKeys) {
		out = append(out, "api_keys: "+whyKey)
	}
	if r := backupDirChange(cfg.Backup, n.Backup); r != "" {
		out = append(out, "backup: "+r)
	}
	return append(out, instanceArgsChanges(cfg, n)...)
}

// CheckChangedPrograms checks the program paths importing n would change.
func (cfg *Config) CheckChangedPrograms(n *Config) error {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	for _, name := range SectionNames() {
		if err := sections[name].programs(cfg, n); err != nil {
			return err
		}
	}
	return nil
}

// checkProgram accepts a program AI Hub may run: an executable file, by its
// full path or found on PATH.
func checkProgram(field, p string) error {
	if p == "" {
		return fmt.Errorf("%s: choose the program", field)
	}
	if !filepath.IsAbs(p) {
		if _, err := exec.LookPath(p); err != nil {
			return fmt.Errorf("%s: %q isn't a program on this machine's PATH; give its full path", field, p)
		}
		return nil
	}
	st, err := os.Stat(p)
	switch {
	case err != nil:
		return fmt.Errorf("%s: there is no %s on this machine", field, p)
	case !st.Mode().IsRegular():
		return fmt.Errorf("%s: %s isn't a file", field, p)
	case st.Mode().Perm()&0o111 == 0:
		return fmt.Errorf("%s: %s isn't executable", field, p)
	}
	return nil
}

// PresetInfo is one built-in model a section can pick by name.
type PresetInfo struct {
	Name   string `json:"name"`
	Label  string `json:"label"`
	Engine string `json:"engine,omitempty"`
}

// SectionPresets are the built-in models Settings offers, by what they are
// for: image_reader, image_generation, text_to_speech, docs_embed and
// docs_rerank. Each list is sorted by name.
func SectionPresets() map[string][]PresetInfo {
	out := map[string][]PresetInfo{}
	for name, p := range readerModels {
		out["image_reader"] = append(out["image_reader"], PresetInfo{Name: name, Label: p.Label})
	}
	for name, p := range ImagePresets {
		out["image_generation"] = append(out["image_generation"], PresetInfo{Name: name, Label: p.Label})
	}
	for name, p := range SpeechPresets {
		out["text_to_speech"] = append(out["text_to_speech"], PresetInfo{Name: name, Label: p.Label, Engine: string(p.Engine)})
	}
	for name, p := range DocModelPresets {
		out["docs_"+p.Kind] = append(out["docs_"+p.Kind], PresetInfo{Name: name, Label: p.Label})
	}
	for k := range out {
		sort.Slice(out[k], func(i, j int) bool { return out[k][i].Name < out[k][j].Name })
	}
	return out
}

// mcpAdds is true when c adds an MCP server or changes one; only removing
// servers needs no password.
func mcpAdds(old, c MCPConf) bool {
	before := old.All()
	for id, s := range c.All() {
		if o, ok := before[id]; !ok || !reflect.DeepEqual(o, s) {
			return true
		}
	}
	return false
}
