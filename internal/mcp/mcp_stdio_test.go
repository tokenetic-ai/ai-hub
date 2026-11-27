package mcp

import (
	"context"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/mcpfake"
	"github.com/tokenetic-ai/ai-hub/internal/mcp/rpc"
)

func TestMCPStdioSpeaksBothEras(t *testing.T) {
	shortMCPTimings(t)
	for mode, want := range map[string][3]string{
		"legacy": {McpEraLegacy, "2025-06-18", "fake-legacy"},
		"modern": {McpEraModern, rpc.McpModernVersion, "fake-modern"},
	} {
		s := newTestMCPServer(t, "fs", fakeStdioConf(mode))
		sess := mustSession(t, s)
		if got := [3]string{sess.era, sess.version, sess.serverName}; got != want {
			t.Errorf("%s: session %v, want %v", mode, got, want)
		}
		if r := callFake(t, s, "echo", `{"text":"hi"}`); r.Text != "echo: hi" || r.Err != "" {
			t.Errorf("%s: echo = %+v", mode, r)
		}
		if st := s.Status(); st.State != McpStateReady || st.PID == 0 || st.Instructions == "" {
			t.Errorf("%s: status %+v", mode, st)
		}
	}
}

func TestMCPStdioChildGetsAMinimalEnvironment(t *testing.T) {
	shortMCPTimings(t)
	t.Setenv("MCP_TEST_PARENT_SECRET", "nope")
	t.Setenv("MCP_TEST_TOKEN", "tok")
	conf := fakeStdioConf("legacy")
	conf.Env["TOKEN"] = "${MCP_TEST_TOKEN}"
	s := newTestMCPServer(t, "fs", conf)
	r := callFake(t, s, "env", `{}`)
	names := strings.Split(r.Text, ",")
	has := func(n string) bool {
		for _, x := range names {
			if x == n {
				return true
			}
		}
		return false
	}
	for _, n := range []string{"PATH", "TOKEN", mcpfake.FakeMCPEnv} {
		if !has(n) {
			t.Errorf("child lacks %s: %v", n, names)
		}
	}
	for _, n := range []string{"MCP_TEST_PARENT_SECRET", "MCP_TEST_TOKEN", fakes.FakeServerEnv} {
		if has(n) {
			t.Errorf("child inherited %s: %v", n, names)
		}
	}
	for _, n := range names {
		if !strings.Contains(" HOME LOGNAME PATH SHELL TERM USER TOKEN GORACE "+mcpfake.FakeMCPEnv+" ", " "+n+" ") {
			t.Errorf("unexpected variable in the child's environment: %s", n)
		}
	}
}

func TestMCPStdioMissingEnvIsAStateNotAStart(t *testing.T) {
	shortMCPTimings(t)
	conf := fakeStdioConf("legacy")
	conf.Env["TOKEN"] = "${MCP_TEST_SURELY_UNSET}"
	s := newTestMCPServer(t, "fs", conf)
	r := callFake(t, s, "echo", `{"text":"x"}`)
	if !strings.Contains(r.Err, "missing MCP_TEST_SURELY_UNSET") {
		t.Fatalf("call: %+v", r)
	}
	st := s.Status()
	if st.State != mcpStateEnv || !strings.Contains(st.Error, "MCP_TEST_SURELY_UNSET") || st.PID != 0 || logHas(s, "started") {
		t.Errorf("status %+v, log %v", st, st.Log)
	}
	time.Sleep(4 * McpRetryMax)
	if logHas(s, "started") {
		t.Error("a server with missing env was started anyway")
	}
}

func TestMCPStdioKeepsTheLast200StderrLines(t *testing.T) {
	shortMCPTimings(t)
	s := newTestMCPServer(t, "fs", fakeStdioConf("legacy,stderr=300"))
	mustSession(t, s)
	fakes.WaitFor(t, 3*time.Second, "the stderr lines", func() bool { return logHas(s, "stderr line 299") })
	lines := s.Logs.Lines()
	if len(lines) != mcpLogLines || lines[len(lines)-1] == "" || slices.Contains(lines, "stderr line 50") || !slices.Contains(lines, "stderr line 200") {
		t.Errorf("log has %d lines: first %q", len(lines), lines[0])
	}
}

func TestMCPStdioCloseSequence(t *testing.T) {
	shortMCPTimings(t)
	for mode, want := range map[string]string{
		"legacy":                    "",
		"legacy,noexit":             "SIGTERM",
		"legacy,noexit,ignore-term": "SIGKILL",
	} {
		s := newTestMCPServer(t, "fs", fakeStdioConf(mode))
		pid := mustSession(t, s).pid
		if pg, err := syscall.Getpgid(pid); err != nil || pg != pid {
			t.Errorf("%s: child isn't its own process group leader: pgid %d %v", mode, pg, err)
		}
		start := time.Now()
		s.Close()
		took := time.Since(start)
		if pidAlive(pid) {
			t.Errorf("%s: pid %d still alive after close", mode, pid)
		}
		switch want {
		case "":
			if took > McpStopWait || logHas(s, "SIGTERM") {
				t.Errorf("%s: closing stdin should have been enough (took %s)", mode, took)
			}
		case "SIGTERM":
			if !logHas(s, "SIGTERM") || logHas(s, "SIGKILL") {
				t.Errorf("%s: log %v", mode, s.Logs.Lines())
			}
		case "SIGKILL":
			if !logHas(s, "SIGKILL") || took < 2*McpStopWait {
				t.Errorf("%s: took %s, log %v", mode, took, s.Logs.Lines())
			}
		}
		if st := s.Status(); st.State != McpStateStopped {
			t.Errorf("%s: state after close %s", mode, st.State)
		}
	}
}

func TestMCPStdioCrashFailsInFlightCallsAndRestarts(t *testing.T) {
	shortMCPTimings(t)
	s := newTestMCPServer(t, "fs", fakeStdioConf("legacy"))
	pid := mustSession(t, s).pid
	var slow mcpResult
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		slow = callFake(t, s, "slow", `{"ms":20000}`)
	}()
	time.Sleep(100 * time.Millisecond)
	crash := callFake(t, s, "crash", `{}`)
	wg.Wait()
	for _, r := range []mcpResult{crash, slow} {
		if !strings.Contains(r.Err, "exited") {
			t.Errorf("a call during the crash: %+v", r)
		}
	}
	fakes.WaitFor(t, 5*time.Second, "the automatic restart", func() bool {
		st := s.Status()
		return st.State == McpStateReady && st.PID != 0 && st.PID != pid
	})
	if st := s.Status(); st.Restarts != 1 || !logHas(s, "next try in") {
		t.Errorf("status %+v", st)
	}
	if r := callFake(t, s, "echo", `{"text":"back"}`); r.Text != "echo: back" {
		t.Errorf("after the restart: %+v", r)
	}
}

func TestMCPStdioFailedStartRetriesWithBackoff(t *testing.T) {
	shortMCPTimings(t)
	conf := fakeStdioConf("legacy")
	conf.Command = "/nonexistent/mcp-server"
	s := newTestMCPServer(t, "fs", conf)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := s.session(ctx); err == nil || !strings.Contains(err.Error(), "no such file") {
		t.Fatalf("start: %v", err)
	}
	if _, err := s.session(ctx); err == nil || !strings.Contains(err.Error(), "trying again in") {
		t.Errorf("during the backoff: %v", err)
	}
	fakes.WaitFor(t, 3*time.Second, "retries by themselves", func() bool {
		return strings.Count(strings.Join(s.Logs.Lines(), "\n"), "next try in") >= 3
	})
	if !logHas(s, "next try in 200ms") {
		t.Errorf("backoff doesn't grow to its cap: %v", s.Logs.Lines())
	}
}

func TestMCPStdioCancelsTimedOutCalls(t *testing.T) {
	shortMCPTimings(t)
	conf := fakeStdioConf("legacy")
	conf.Timeout = config.Duration{Duration: 300 * time.Millisecond}
	s := newTestMCPServer(t, "fs", conf)
	mustSession(t, s)
	if r := callFake(t, s, "slow", `{"ms":20000}`); !strings.Contains(r.Err, "didn't answer within 300ms") {
		t.Errorf("timeout: %+v", r)
	}
	fakes.WaitFor(t, 3*time.Second, "notifications/cancelled to reach the server", func() bool { return logHas(s, "slow call was cancelled") })

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if r := s.CallTool(ctx, "slow", []byte(`{"ms":20000}`)); r.Err != "the tool call was stopped" {
		t.Errorf("stop: %+v", r)
	}
	if r := callFake(t, s, "echo", `{"text":"still"}`); r.Text != "echo: still" {
		t.Errorf("after cancelling: %+v", r)
	}
}

func TestMCPStdioAnswersPingAndSurvivesAnOversizedMessage(t *testing.T) {
	shortMCPTimings(t)
	s := newTestMCPServer(t, "fs", fakeStdioConf("legacy,ping"))
	mustSession(t, s)
	fakes.WaitFor(t, 3*time.Second, "the answer to the server's ping", func() bool { return logHas(s, `got a response to "srv-1": {}`) })
	if r := callFake(t, s, "big", `{}`); !strings.Contains(r.Err, "over 8 MiB") {
		t.Errorf("big: %+v", r)
	}
	if r := callFake(t, s, "echo", `{"text":"after"}`); r.Text != "echo: after" {
		t.Errorf("after the oversized message: %+v", r)
	}
}
