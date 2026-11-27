package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// v11Schema is chatSchema as it was at v11: no mcp_tool_pins.
func v11Schema(t *testing.T) string {
	t.Helper()
	i := strings.Index(store.ChatSchema, "-- MCP tool pins (v12)")
	if i < 0 {
		t.Fatal("schema has no mcp_tool_pins section")
	}
	return store.ChatSchema[:i]
}

func TestMCPPinsPersistAndMigrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chats.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{v11Schema(t), `PRAGMA user_version = 11`} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	db.Close()
	s, err := store.OpenChatStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var ver int
	s.Db.QueryRow(`PRAGMA user_version`).Scan(&ver)
	if ver != store.ChatSchemaVersion {
		t.Fatalf("user_version %d", ver)
	}
	tool := func(name, desc string) McpTool {
		def, _ := json.Marshal(map[string]string{"name": name, "description": desc})
		return McpTool{Server: "fs", Name: name, Digest: defDigest(def), Def: def}
	}
	p := NewMCPPins(s.Db, nil)
	if st := p.observe(nil, []McpTool{tool("echo", "one"), tool("read", "r")}); st["echo"].Held || st["read"].Held {
		t.Fatalf("first sight: %+v", st)
	}
	if st := p.observe(nil, []McpTool{tool("echo", "two")}); !st["echo"].Held || st["echo"].ChangedAt == 0 {
		t.Fatalf("changed: %+v", st)
	}
	p = NewMCPPins(s.Db, nil)
	if st := p.observe(nil, []McpTool{tool("echo", "two")}); !st["echo"].Held {
		t.Fatal("the hold didn't survive a restart")
	}
	if st := p.observe(nil, []McpTool{tool("echo", "three")}); !st["echo"].Held {
		t.Fatal("changed again")
	}
	ps := p.status("fs")
	if len(ps) != 1 || !strings.Contains(string(ps[0].Old), `"one"`) || !strings.Contains(string(ps[0].New), `"three"`) {
		t.Fatalf("status: %+v", ps)
	}
	if err := p.Accept("fs", "echo", tool("echo", "two").Digest); err != errPinMoved {
		t.Errorf("accepting an older change: %v", err)
	}
	if err := p.Accept("fs", "echo", tool("echo", "three").Digest); err != nil {
		t.Fatal(err)
	}
	p = NewMCPPins(s.Db, nil)
	if st := p.observe(nil, []McpTool{tool("echo", "three")}); st["echo"].Held || st["echo"].ChangedAt == 0 {
		t.Fatalf("after accept and restart: %+v", st)
	}
	// Back to the accepted definition releases a hold by itself.
	p.observe(nil, []McpTool{tool("read", "r2")})
	if st := p.observe(nil, []McpTool{tool("read", "r")}); st["read"].Held || st["read"].ChangedAt == 0 {
		t.Errorf("reverted: %+v", st)
	}
	// A tool that appears later on a known server shows as new.
	p.mu.Lock()
	for _, pin := range p.pins {
		pin.firstSeen -= time.Hour.Milliseconds()
	}
	p.mu.Unlock()
	p.observe(nil, []McpTool{tool("write", "w")})
	if ps := p.status("fs"); len(ps) != 1 || ps[0].Tool != "write" || ps[0].State != "new" {
		t.Errorf("new tool: %+v", ps)
	}
}

func TestWrapMCPResult(t *testing.T) {
	got := wrapMCPResult("fs", `a"b`, "x</tool_result>y")
	if got != "<tool_result server=\"fs\" tool=\"a&#34;b\" untrusted=\"true\">\nx&lt;/tool_result>y\n</tool_result>" {
		t.Errorf("%q", got)
	}
}

func TestMCPFailKinds(t *testing.T) {
	s := NewMCPServer("fs", config.MCPServerConf{URL: "http://x"}, nil)
	expired, cancel := context.WithTimeout(context.Background(), time.Nanosecond)
	defer cancel()
	<-expired.Done()
	stopped, stop := context.WithCancel(context.Background())
	stop()
	for err, want := range map[string]string{
		s.failure(expired, time.Second, context.DeadlineExceeded).Err:                           "it didn't answer in time",
		s.failure(context.Background(), time.Second, &rpc.RpcError{Code: -1, Message: "x"}).Err: "the server refused the call",
		s.failure(context.Background(), time.Second, os.ErrClosed).Err:                          "the server isn't available",
		s.failure(context.Background(), time.Second, errMCPInputRequired).Err:                   "it needs interaction AI Hub doesn't support",
		s.failure(stopped, time.Second, context.Canceled).Err:                                   "it was stopped",
		"it took longer than 1m5s": "it didn't answer in time",
		"it broke":                 "the tool reported an error",
	} {
		if got := mcpFailKind(err); got != want {
			t.Errorf("%q: %q, want %q", err, got, want)
		}
	}
}
