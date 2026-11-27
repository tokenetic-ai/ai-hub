package mcp

import (
	"net/http"
	"slices"
	"sort"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// McpServerStatus is one server on the admin's Settings page. It shows the
// config as written (${VAR} not filled in) and only the names of env and
// headers, never their values.
type McpServerStatus struct {
	ID            string    `json:"id"`
	Transport     string    `json:"transport"`
	Command       string    `json:"command,omitempty"`
	Cwd           string    `json:"cwd,omitempty"`
	URL           string    `json:"url,omitempty"`
	Env           []string  `json:"env,omitempty"`
	Headers       []string  `json:"headers,omitempty"`
	State         string    `json:"state"`
	Error         string    `json:"error,omitempty"`
	Era           string    `json:"era,omitempty"`
	Version       string    `json:"version,omitempty"`
	ServerName    string    `json:"server_name,omitempty"`
	ServerVersion string    `json:"server_version,omitempty"`
	Instructions  string    `json:"instructions,omitempty"`
	PID           int       `json:"pid,omitempty"`
	StartedAt     int64     `json:"started_at,omitempty"`
	Restarts      int       `json:"restarts"`
	TimeoutSec    int       `json:"timeout_sec"`
	Approve       string    `json:"approve"`
	Users         bool      `json:"users"`
	Preload       bool      `json:"preload"`
	Allow         []string  `json:"allow,omitempty"`
	Tools         []McpTool `json:"tools"`
	ToolsError    string    `json:"tools_error,omitempty"`
	Dropped       []string  `json:"dropped,omitempty"`
	Log           []string  `json:"log"`
	// From the chat (mcpchat.go): tools whose definition changed or that
	// are new, and the calls since AI Hub started.
	Pins       []mcpPinStatus `json:"pins"`
	Calls      int            `json:"calls"`
	CallErrors int            `json:"call_errors"`
	Denied     int            `json:"denied"`
	AvgMs      int64          `json:"avg_ms"`
}

func (s *McpServer) Status() McpServerStatus {
	c := s.Conf
	st := McpServerStatus{ID: s.Id, Transport: c.Transport(), Cwd: c.Cwd, TimeoutSec: int(c.TimeoutOrDefault().Seconds()), Approve: c.ApproveOrDefault(),
		Users: c.Users, Preload: c.Preload, Allow: c.Tools, Log: s.Logs.Lines()}
	if st.Transport == config.McpStdio {
		st.Command = config.JoinArgs(append([]string{c.Command}, c.Args...))
	} else {
		st.URL = c.ShownURL()
	}
	for k := range c.Env {
		st.Env = append(st.Env, k)
	}
	for k := range c.Headers {
		st.Headers = append(st.Headers, http.CanonicalHeaderKey(k))
	}
	sort.Strings(st.Env)
	sort.Strings(st.Headers)
	s.mu.Lock()
	defer s.mu.Unlock()
	st.State, st.Error, st.Era, st.Restarts = s.state, s.err, s.era, s.restarts
	if sess := s.sess; sess != nil {
		st.Version, st.ServerName, st.ServerVersion, st.Instructions, st.PID = sess.version, sess.serverName, sess.serverVer, sess.instructions, sess.pid
		st.StartedAt = s.startedAt.Unix()
	}
	st.Tools = slices.Clone(s.tools)
	if st.Tools == nil {
		st.Tools = []McpTool{}
	}
	st.ToolsError, st.Dropped = s.toolsErr, slices.Clone(s.dropped)
	return st
}

// ToolsStale says whether a ready server's tool list should be fetched.
func (s *McpServer) ToolsStale() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sess != nil && s.listing == nil && (s.toolsFor != s.sess || time.Since(s.toolsAt) >= s.toolsTTL)
}
