package config

import (
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

const mcpConfYAML = `server_bin: /bin/true
mcp:
  servers:
    fs:
      command: /usr/local/bin/mcp-fs
      args: ["/srv/share", "--token=${FS_TOKEN}"]
      env: {LOG_LEVEL: warn, TOKEN: "${FS_TOKEN}"}
      cwd: /srv
      timeout: 30s
      tools: [read_file, search]
      approve: readonly
      users: true
    github:
      type: http
      url: https://api.githubcopilot.com/mcp/
      headers: {Authorization: "Bearer ${GITHUB_PAT}"}
  mcpServers: {"everything": {"command": "/usr/local/bin/npx", "args": ["-y", "@modelcontextprotocol/server-everything"]}}
`

func TestMCPConfigParses(t *testing.T) {
	cfg, err := DecodeConfig([]byte(mcpConfYAML))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	m := cfg.MCP
	if got := m.Ids(); !reflect.DeepEqual(got, []string{"everything", "fs", "github"}) {
		t.Fatalf("ids = %v", got)
	}
	all := m.All()
	fs, gh, ev := all["fs"], all["github"], all["everything"]
	if fs.Transport() != McpStdio || gh.Transport() != McpHTTP || ev.Transport() != McpStdio {
		t.Errorf("transports: %s %s %s", fs.Transport(), gh.Transport(), ev.Transport())
	}
	if fs.TimeoutOrDefault() != 30*time.Second || gh.TimeoutOrDefault() != defaultMCPTimeout {
		t.Errorf("timeouts: %s %s", fs.TimeoutOrDefault(), gh.TimeoutOrDefault())
	}
	if fs.ApproveOrDefault() != McpApproveReadonly || gh.ApproveOrDefault() != McpApproveAsk || !fs.Users || gh.Users {
		t.Errorf("approve/users: %+v %+v", fs, gh)
	}
	if !reflect.DeepEqual(ev.Args, []string{"-y", "@modelcontextprotocol/server-everything"}) {
		t.Errorf("pasted mcpServers: %+v", ev)
	}
}

func TestMCPConfigRejects(t *testing.T) {
	for name, tc := range map[string]struct{ server, want string }{
		"relative command":   {`{command: npx}`, "absolute path"},
		"neither":            {`{args: [x]}`, "set command"},
		"both":               {`{command: /bin/x, url: "http://h/mcp"}`, "not both"},
		"old sse":            {`{type: sse, url: "http://h/sse"}`, "deprecated"},
		"bad type":           {`{type: ws, url: "http://h/"}`, "type"},
		"stdio type url":     {`{type: stdio, url: "http://h/"}`, "needs command"},
		"http type command":  {`{type: http, command: /bin/x}`, "needs url"},
		"unknown key":        {`{command: /bin/x, enviroment: {}}`, "enviroment"},
		"ftp url":            {`{url: "ftp://h/"}`, "http://"},
		"credentials in url": {`{url: "https://u:p@h/mcp"}`, "password"},
		"headers on stdio":   {`{command: /bin/x, headers: {A: b}}`, "headers"},
		"env on url":         {`{url: "http://h/", env: {A: b}}`, "env"},
		"bad env name":       {`{command: /bin/x, env: {"A-B": c}}`, "env name"},
		"bad approve":        {`{command: /bin/x, approve: always}`, "approve"},
		"bad var":            {`{command: /bin/x, args: ["${1X}"]}`, "${NAME}"},
		"open var":           {`{command: /bin/x, env: {A: "${A"}}`, "${NAME}"},
		"var in command":     {`{command: "/bin/${X}"}`, "can't use"},
		"own header":         {`{url: "http://h/", headers: {Mcp-Session-Id: x}}`, "set by AI Hub"},
		"param header":       {`{url: "http://h/", headers: {Mcp-Param-Region: x}}`, "set by AI Hub"},
		"relative cwd":       {`{command: /bin/x, cwd: srv}`, "cwd"},
		"negative timeout":   {`{command: /bin/x, timeout: -1s}`, "timeout"},
		"empty tool":         {`{command: /bin/x, tools: [""]}`, "empty"},
	} {
		y := "server_bin: /bin/true\nmcp:\n  servers:\n    s: " + tc.server + "\n"
		cfg, err := DecodeConfig([]byte(y))
		if err == nil {
			err = cfg.Validate()
		}
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want %q", name, err, tc.want)
		}
	}
	for _, bad := range []string{"Fs", "a.b", "", strings.Repeat("x", 33)} {
		c := MCPConf{Servers: map[string]MCPServerConf{bad: {Command: "/bin/x"}}}
		if err := c.check(); err == nil || !strings.Contains(err.Error(), "server id") {
			t.Errorf("id %q: %v", bad, err)
		}
	}
	dup := MCPConf{Servers: map[string]MCPServerConf{"a": {Command: "/bin/x"}}, MCPServers: map[string]MCPServerConf{"a": {Command: "/bin/y"}}}
	if err := dup.check(); err == nil || !strings.Contains(err.Error(), "both") {
		t.Errorf("duplicate id: %v", err)
	}
}

func TestMCPResolveFillsVarsAndReportsMissing(t *testing.T) {
	env := map[string]string{"FS_TOKEN": "s3cret", "HOST": "mcp.lan"}
	lookup := func(k string) (string, bool) { v, ok := env[k]; return v, ok }
	s := MCPServerConf{Command: "/bin/x", Args: []string{"--t=${FS_TOKEN}", "$HOME", "${NOPE}"}, Env: map[string]string{"A": "${FS_TOKEN}", "B": "${ALSO_NOPE}"}}
	_, err := s.Resolve(lookup)
	if err == nil || !strings.HasPrefix(err.Error(), "missing ALSO_NOPE, NOPE") {
		t.Fatalf("missing: %v", err)
	}
	env["NOPE"], env["ALSO_NOPE"] = "", "y"
	r, err := s.Resolve(lookup)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(r.Args, []string{"--t=s3cret", "$HOME", ""}) || r.Env["A"] != "s3cret" || r.Env["B"] != "y" {
		t.Errorf("resolved: %+v", r)
	}
	h := MCPServerConf{URL: "http://${HOST}:9000/mcp?k=${FS_TOKEN}", Headers: map[string]string{"Authorization": "Bearer ${FS_TOKEN}"}}
	r, err = h.Resolve(lookup)
	if err != nil || r.Url != "http://mcp.lan:9000/mcp?k=s3cret" || r.Headers.Get("Authorization") != "Bearer s3cret" {
		t.Errorf("http: %+v %v", r, err)
	}
	if h.ShownURL() != "http://${HOST}:9000/mcp?…" {
		t.Errorf("shown url %q", h.ShownURL())
	}
	env["FS_TOKEN"] = "x\r\nEvil: 1"
	if _, err := h.Resolve(lookup); err == nil || !strings.Contains(err.Error(), "line break") {
		t.Errorf("header injection through a variable: %v", err)
	}
	env["HOST"] = "u:p@h"
	if _, err := (MCPServerConf{URL: "http://${HOST}/"}).Resolve(lookup); err == nil {
		t.Error("a variable may not put credentials into the url")
	}
}

func TestMCPConfigSurvivesASettingsSave(t *testing.T) {
	cfg := newTestConfig(t)
	c, err := DecodeConfig([]byte(mcpConfYAML))
	if err != nil {
		t.Fatal(err)
	}
	cfg.MCP = c.MCP
	if _, err := cfg.UpdateSettings(Settings{NGL: new(int)}, true); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(cfg.Path)
	again, err := DecodeConfig(data)
	if err != nil {
		t.Fatalf("%v\n%s", err, data)
	}
	if !again.MCP.Equal(c.MCP) || !strings.Contains(string(data), "${GITHUB_PAT}") {
		t.Errorf("mcp section changed by a save:\n%s", data)
	}
}
