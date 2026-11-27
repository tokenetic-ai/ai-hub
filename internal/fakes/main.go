// Package fakes holds the fake llama-server, sd-server, audiocpp_server and
// tailscale the tests run. A test binary is its own fake: a package whose
// tests start one calls Main from TestMain (or ServeIfFake and Setup when it
// has more to do), and gives its own path (ServerBin) as the binary to run.
package fakes

import (
	"os"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/gpu"
	_ "github.com/tokenetic-ai/ai-hub/internal/mcp/mcpfake" // the fake MCP server's own dispatch
	"github.com/tokenetic-ai/ai-hub/internal/testenv"
)

// ServeIfFake runs the fake server and exits when this process was started
// as one.
func ServeIfFake() {
	if os.Getenv(FakeServerEnv) == "1" {
		RunFakeServer(os.Args[1:])
		os.Exit(0)
	}
}

// Setup makes every child the tests spawn a fake, and keeps the tests away
// from the machine's models and GPU tools.
func Setup() (cleanup func()) {
	os.Setenv(FakeServerEnv, "1")
	// A -race binary sleeps 1s on a clean exit; skip that for the fake servers.
	os.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	cleanup = testenv.IsolateHome()
	gpu.NoTools()
	return cleanup
}

// Main is a TestMain for a package that needs nothing else.
func Main(m *testing.M) {
	ServeIfFake()
	cleanup := Setup()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
