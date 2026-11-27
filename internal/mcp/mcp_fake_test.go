package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func mustSession(t *testing.T, s *McpServer) *mcpSession {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	sess, err := s.session(ctx)
	if err != nil {
		t.Fatalf("%s: %v\nlog:\n%s", s.Id, err, strings.Join(s.Logs.Lines(), "\n"))
	}
	return sess
}

func callFake(t *testing.T, s *McpServer, name, args string) mcpResult {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	return s.CallTool(ctx, name, json.RawMessage(args))
}

func logHas(s *McpServer, sub string) bool {
	for _, l := range s.Logs.Lines() {
		if strings.Contains(l, sub) {
			return true
		}
	}
	return false
}

func toolNames(toolList []McpTool) []string {
	var out []string
	for _, t := range toolList {
		out = append(out, t.Name)
	}
	return out
}
