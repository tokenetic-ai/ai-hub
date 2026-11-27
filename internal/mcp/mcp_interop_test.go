//go:build interop

package mcp

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/testenv"
)

// Manual interop checks against real MCP servers, not part of the suite:
//
//	MCP_INTEROP_CONF='{"command":"/usr/bin/npx","args":["-y","@modelcontextprotocol/server-everything"]}' \
//	MCP_INTEROP_CALLS='[{"name":"echo","args":{"message":"hi"}}]' \
//	go test -tags interop -run TestMCPInterop -v ./internal/mcp
//
// MCP_INTEROP_CONF is one server's config as JSON (an mcp.servers entry),
// MCP_INTEROP_CALLS the tool calls to make, MCP_INTEROP_SHOW tool names
// whose cleaned schema to print.
func TestMCPInterop(t *testing.T) {
	t.Setenv("HOME", testenv.RealHome) // npx's cache and config
	var conf config.MCPServerConf
	if err := json.Unmarshal([]byte(os.Getenv("MCP_INTEROP_CONF")), &conf); err != nil {
		t.Fatal(err)
	}
	if err := conf.Check("x"); err != nil {
		t.Fatal(err)
	}
	var calls []struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	}
	_ = json.Unmarshal([]byte(os.Getenv("MCP_INTEROP_CALLS")), &calls)
	s := NewMCPServer("x", conf, os.LookupEnv)
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	start := time.Now()
	sess, err := s.session(ctx)
	if err != nil {
		t.Fatalf("session: %v\n%s", err, strings.Join(s.Logs.Lines(), "\n"))
	}
	fmt.Printf("SESSION era=%s version=%s server=%s %s (%s)\n", sess.era, sess.version, sess.serverName, sess.serverVer, time.Since(start).Round(time.Millisecond))
	toolList, err := s.ListTools(ctx)
	if err != nil {
		t.Fatalf("tools: %v", err)
	}
	var names []string
	for _, tl := range toolList {
		names = append(names, tl.Name)
	}
	fmt.Printf("TOOLS %d: %s\nDROPPED %v\n", len(toolList), strings.Join(names, ", "), s.Status().Dropped)
	for _, tl := range toolList {
		if strings.Contains(","+os.Getenv("MCP_INTEROP_SHOW")+",", ","+tl.Name+",") {
			fmt.Printf("SCHEMA %s %s params=%v\n", tl.Name, tl.InputSchema, tl.params)
		}
	}
	for _, c := range calls {
		r := s.CallTool(ctx, c.Name, c.Args)
		text := r.Text
		if len(text) > 300 {
			text = text[:300] + "…"
		}
		fmt.Printf("CALL %s %s -> text=%q images=%d err=%q\n", c.Name, c.Args, text, len(r.Images), r.Err)
	}
}

// TestMCPConformanceClient is the client for the official conformance suite
// (npx @modelcontextprotocol/conformance client --command <script> --scenario
// tools_call), which appends the server URL to the command line; the script
// runs the binary from go test -c -tags interop with -test.run on this test.
func TestMCPConformanceClient(t *testing.T) {
	t.Setenv("HOME", testenv.RealHome)
	args := flag.Args()
	if len(args) == 0 {
		t.Skip("no server URL")
	}
	s := NewMCPServer("conf", config.MCPServerConf{URL: args[len(args)-1], Timeout: config.Duration{Duration: 20 * time.Second}}, os.LookupEnv)
	defer s.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	toolList, err := s.ListTools(ctx)
	if err != nil {
		t.Fatalf("list: %v\n%s", err, strings.Join(s.Logs.Lines(), "\n"))
	}
	fmt.Printf("scenario %s: %d tools, era %s\n", os.Getenv("MCP_CONFORMANCE_SCENARIO"), len(toolList), s.Status().Era)
	for _, tl := range toolList {
		args := `{}`
		if tl.Name == "add_numbers" {
			args = `{"a":5,"b":3}`
		}
		r := s.CallTool(ctx, tl.Name, json.RawMessage(args))
		fmt.Printf("call %s -> %q %q\n", tl.Name, r.Text, r.Err)
	}
}
