package app

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/mcp"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/mcpfake"
)

// Rig helpers.

// shortMCPTimings makes stops and retries quick. Call it before creating
// servers, so their cleanup (which closes them) runs first. The probe keeps
// its 3 s: the test binary (the stdio fake) takes about a second to start
// under -race, most of it go-dateparser's tables (fetch_url's extraction).
func shortMCPTimings(t *testing.T) {
	t.Helper()
	for _, v := range []struct {
		p *time.Duration
		d time.Duration
	}{{&mcp.McpProbeTimeout, 3 * time.Second}, {&mcp.McpStopWait, 400 * time.Millisecond}, {&mcp.McpRetryFirst, 50 * time.Millisecond},
		{&mcp.McpRetryMax, 200 * time.Millisecond}, {&mcp.McpConnectTimeout, 10 * time.Second}, {&mcp.McpMinToolsTTL, 50 * time.Millisecond}} {
		old := *v.p
		*v.p = v.d
		t.Cleanup(func() { *v.p = old })
	}
}

// fakeStdioConf runs the test binary as a stdio server in mode.
func fakeStdioConf(mode string) config.MCPServerConf {
	return config.MCPServerConf{Command: os.Args[0], Env: map[string]string{mcpfake.FakeMCPEnv: mode, "GORACE": "atexit_sleep_ms=0"}}
}

func newTestMCPServer(t *testing.T, id string, conf config.MCPServerConf) *mcp.McpServer {
	t.Helper()
	if err := conf.Check(id); err != nil {
		t.Fatal(err)
	}
	s := mcp.NewMCPServer(id, conf, os.LookupEnv)
	t.Cleanup(s.Close)
	return s
}

func mustTools(t *testing.T, s *mcp.McpServer) []mcp.McpTool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	toolList, err := s.ListTools(ctx)
	if err != nil {
		t.Fatalf("%s: list tools: %v\nlog:\n%s", s.Id, err, strings.Join(s.Logs.Lines(), "\n"))
	}
	return toolList
}
