package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// MCPConf lists the MCP servers whose tools the chat can use. It names
// programs to exec and places tool calls are sent to, so adding or changing a
// server, in Settings or by an import, asks for the admin's password.
type MCPConf struct {
	Servers map[string]MCPServerConf `yaml:"servers,omitempty" json:"servers,omitempty"`
	// MCPServers is the same list in the "mcpServers" form READMEs give for
	// Claude Desktop and Cursor, so it can be pasted as is.
	MCPServers map[string]MCPServerConf `yaml:"mcpServers,omitempty" json:"mcpServers,omitempty"`
}

// MCPServerConf is one server: a program run over stdio (command) or a
// Streamable HTTP endpoint (url). ${VAR} in args, env, url and headers is
// filled in from Settings' secrets, else AI Hub's environment, when the
// server starts.
type MCPServerConf struct {
	// Type is optional, as in pasted configs: stdio, http or streamable-http.
	Type    string            `yaml:"type,omitempty" json:"type,omitempty"`
	Command string            `yaml:"command,omitempty" json:"command,omitempty"`
	Args    []string          `yaml:"args,omitempty" json:"args,omitempty"`
	Env     map[string]string `yaml:"env,omitempty" json:"env,omitempty"`
	Cwd     string            `yaml:"cwd,omitempty" json:"cwd,omitempty"`
	URL     string            `yaml:"url,omitempty" json:"url,omitempty"`
	Headers map[string]string `yaml:"headers,omitempty" json:"headers,omitempty"`
	// Timeout caps one tool call (default 60s).
	Timeout Duration `yaml:"timeout,omitempty" json:"timeout,omitempty"`
	// Tools, when set, is the only tools offered; empty offers all.
	Tools []string `yaml:"tools,omitempty" json:"tools,omitempty"`
	// Approve is ask (default), auto or readonly; Users lets the user role
	// use the server; Instructions passes the server's instructions to the
	// model. The chat applies them.
	Approve      string `yaml:"approve,omitempty" json:"approve,omitempty"`
	Users        bool   `yaml:"users,omitempty" json:"users,omitempty"`
	Instructions bool   `yaml:"instructions,omitempty" json:"instructions,omitempty"`
	// Preload starts the server with AI Hub instead of on first use.
	Preload bool `yaml:"preload,omitempty" json:"preload,omitempty"`
}

const (
	McpApproveAsk      = "ask"
	McpApproveAuto     = "auto"
	McpApproveReadonly = "readonly"

	McpStdio = "stdio"
	McpHTTP  = "http"

	defaultMCPTimeout = 60 * time.Second
)

var (
	mcpServerIDRe = regexp.MustCompile(`^[a-z0-9_-]{1,32}$`)
	mcpEnvNameRe  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	mcpVarRe      = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)
	HttpTokenRe   = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")
)

// mcpOwnHeaders are set by the client itself; config can't override them.
var mcpOwnHeaders = map[string]bool{
	"Accept": true, "Content-Type": true, "Content-Length": true, "Host": true, "Connection": true,
	"Transfer-Encoding": true, "Mcp-Session-Id": true, "Mcp-Protocol-Version": true, "Mcp-Method": true,
	"Mcp-Name": true, "Last-Event-Id": true,
}

func (cfg *Config) McpConf() MCPConf {
	cfg.Mu.RLock()
	defer cfg.Mu.RUnlock()
	return cfg.MCP
}

// All is every server, from both spellings of the list.
func (c MCPConf) All() map[string]MCPServerConf {
	out := make(map[string]MCPServerConf, len(c.Servers)+len(c.MCPServers))
	for id, s := range c.MCPServers {
		out[id] = s
	}
	for id, s := range c.Servers {
		out[id] = s
	}
	return out
}

// Ids is the server ids, sorted: the order of the status page and of tools.
func (c MCPConf) Ids() []string {
	all := c.All()
	ids := make([]string, 0, len(all))
	for id := range all {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// Equal compares what the sections mean, so an import that spells the same
// servers the same way (an empty list or none, servers or mcpServers) passes.
func (c MCPConf) Equal(o MCPConf) bool {
	a, _ := json.Marshal(c.All())
	b, _ := json.Marshal(o.All())
	return string(a) == string(b)
}

func (s MCPServerConf) Transport() string {
	if s.URL != "" {
		return McpHTTP
	}
	return McpStdio
}

func (s MCPServerConf) TimeoutOrDefault() time.Duration {
	if s.Timeout.Duration > 0 {
		return s.Timeout.Duration
	}
	return defaultMCPTimeout
}

func (s MCPServerConf) ApproveOrDefault() string {
	if s.Approve == "" {
		return McpApproveAsk
	}
	return s.Approve
}

func (c MCPConf) check() error {
	var errs []error
	for id := range c.Servers {
		if _, dup := c.MCPServers[id]; dup {
			errs = append(errs, fmt.Errorf("mcp: server %q is in both servers and mcpServers", id))
		}
	}
	all := c.All()
	for _, id := range c.Ids() {
		if err := all[id].Check(id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s MCPServerConf) Check(id string) error {
	var errs []error
	bad := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf("mcp server %s: "+format, append([]any{id}, args...)...))
	}
	if !mcpServerIDRe.MatchString(id) {
		errs = append(errs, fmt.Errorf("mcp: server id %q must be 1-32 of a-z 0-9 _ -", id))
	}
	switch strings.ToLower(s.Type) {
	case "", "stdio", "http", "streamable-http", "streamablehttp":
	case "sse":
		bad("the old HTTP+SSE transport is deprecated and not supported; use the server's Streamable HTTP endpoint (often /mcp) with type: http")
	default:
		bad("type %q must be stdio or http", s.Type)
	}
	switch {
	case s.Command == "" && s.URL == "":
		bad("set command (a program run over stdio) or url (a Streamable HTTP endpoint)")
	case s.Command != "" && s.URL != "":
		bad("set command or url, not both")
	case s.Command != "":
		if t := strings.ToLower(s.Type); t != "" && t != "stdio" {
			bad("type %s needs url, not command", s.Type)
		}
		if !filepath.IsAbs(s.Command) {
			bad("command %q must be an absolute path (for npx or uvx too: run `which npx` and use that path)", s.Command)
		}
		if strings.Contains(s.Command, "${") {
			bad("command can't use ${VAR}")
		}
		if s.Cwd != "" && !filepath.IsAbs(s.Cwd) {
			bad("cwd %q must be an absolute path", s.Cwd)
		}
		if len(s.Headers) > 0 {
			bad("headers are for url servers; a stdio server gets its secrets through env")
		}
		for name := range s.Env {
			if !mcpEnvNameRe.MatchString(name) {
				bad("env name %q must be letters, digits and _", name)
			}
		}
	default:
		if t := strings.ToLower(s.Type); t == "stdio" {
			bad("type stdio needs command, not url")
		}
		if len(s.Args) > 0 || len(s.Env) > 0 || s.Cwd != "" {
			bad("args, env and cwd are for command servers")
		}
		if err := checkMCPURL(s.URL); err != nil {
			bad("%v", err)
		}
		for name := range s.Headers {
			if !HttpTokenRe.MatchString(name) {
				bad("header name %q isn't a valid HTTP header name", name)
			} else if c := http.CanonicalHeaderKey(name); mcpOwnHeaders[c] || strings.HasPrefix(c, "Mcp-Param-") {
				bad("header %s is set by AI Hub itself", c)
			}
		}
	}
	for _, v := range s.refStrings() {
		if err := checkVarRefs(v); err != nil {
			bad("%v", err)
		}
	}
	for name, v := range s.Headers {
		if strings.ContainsAny(v, "\r\n") {
			bad("header %s has a line break", name)
		}
	}
	if s.Timeout.Duration < 0 {
		bad("timeout must be >= 0")
	}
	for _, t := range s.Tools {
		if strings.TrimSpace(t) == "" {
			bad("tools has an empty name")
		}
	}
	switch s.Approve {
	case "", McpApproveAsk, McpApproveAuto, McpApproveReadonly:
	default:
		bad("approve %q must be ask, auto or readonly", s.Approve)
	}
	return errors.Join(errs...)
}

// checkMCPURL accepts an http(s) address without credentials in it. A URL
// still holding ${VAR} is checked again when the server starts.
func checkMCPURL(raw string) error {
	low := strings.ToLower(raw)
	if !strings.HasPrefix(low, "http://") && !strings.HasPrefix(low, "https://") {
		return fmt.Errorf("url %q must start with http:// or https://", raw)
	}
	if strings.Contains(raw, "${") {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Fragment != "" {
		return fmt.Errorf("url %q isn't a valid http(s) address", raw)
	}
	if u.User != nil {
		return fmt.Errorf("url %q has a user name or password in it; put the credentials in headers", raw)
	}
	return nil
}

// refStrings is every value ${VAR} is expanded in.
func (s MCPServerConf) refStrings() []string {
	out := append([]string{s.URL}, s.Args...)
	for _, v := range s.Env {
		out = append(out, v)
	}
	for _, v := range s.Headers {
		out = append(out, v)
	}
	return out
}

// checkVarRefs makes sure every "${" starts a well-formed ${NAME}.
func checkVarRefs(v string) error {
	rest := v
	for {
		i := strings.Index(rest, "${")
		if i < 0 {
			return nil
		}
		loc := mcpVarRe.FindStringIndex(rest[i:])
		if loc == nil || loc[0] != 0 {
			end := min(len(rest), i+24)
			return fmt.Errorf("%q isn't a ${NAME} reference (letters, digits and _)", rest[i:end])
		}
		rest = rest[i+loc[1]:]
	}
}

// expandVars replaces ${NAME} with the variable's value, collecting the
// names that aren't set.
func expandVars(v string, lookup func(string) (string, bool), missing map[string]bool) string {
	return mcpVarRe.ReplaceAllStringFunc(v, func(m string) string {
		name := m[2 : len(m)-1]
		val, ok := lookup(name)
		if !ok {
			missing[name] = true
		}
		return val
	})
}

// McpResolved is a server's settings with ${VAR} filled in. It holds secrets
// and is never shown or logged.
type McpResolved struct {
	Args    []string
	Env     map[string]string
	Url     string
	Headers http.Header
}

// ErrMCPMissingEnv lists the variables a server's config uses that aren't set.
type ErrMCPMissingEnv []string

func (e ErrMCPMissingEnv) Error() string {
	return "missing " + strings.Join(e, ", ") + " (add it in Settings, System, Secrets, or set it in AI Hub's environment, and restart)"
}

func (s MCPServerConf) Resolve(lookup func(string) (string, bool)) (McpResolved, error) {
	if lookup == nil {
		lookup = LookupSecret // Settings, System, Secrets, else the environment
	}
	missing := map[string]bool{}
	r := McpResolved{Url: expandVars(s.URL, lookup, missing)}
	for _, a := range s.Args {
		r.Args = append(r.Args, expandVars(a, lookup, missing))
	}
	if len(s.Env) > 0 {
		r.Env = map[string]string{}
		for k, v := range s.Env {
			r.Env[k] = expandVars(v, lookup, missing)
		}
	}
	if len(s.Headers) > 0 {
		r.Headers = http.Header{}
		for k, v := range s.Headers {
			r.Headers.Set(k, expandVars(v, lookup, missing))
		}
	}
	if len(missing) > 0 {
		names := make([]string, 0, len(missing))
		for n := range missing {
			names = append(names, n)
		}
		sort.Strings(names)
		return r, ErrMCPMissingEnv(names)
	}
	for k, vs := range r.Headers {
		for _, v := range vs {
			if strings.ContainsAny(v, "\r\n\x00") {
				return r, fmt.Errorf("header %s has a line break after ${VAR} was filled in", k)
			}
		}
	}
	if r.Url != "" && r.Url != s.URL {
		if err := checkMCPURL(r.Url); err != nil {
			return r, fmt.Errorf("after ${VAR} was filled in: %w", err)
		}
	}
	return r, nil
}

// ShownURL is the configured address for the status page, without its query
// (keys sometimes ride there) and before ${VAR} expansion.
func (s MCPServerConf) ShownURL() string {
	if i := strings.IndexByte(s.URL, '?'); i >= 0 {
		return s.URL[:i] + "?…"
	}
	return s.URL
}

// Digest is the sha256 of the server's config entry: grants made under
// another one don't apply.
func (c MCPServerConf) Digest(id string) string {
	b, _ := json.Marshal(struct {
		ID   string        `json:"id"`
		Conf MCPServerConf `json:"conf"`
	}{id, c})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}
