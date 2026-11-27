package config

import (
	"os"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/testenv"
)

func TestMain(m *testing.M) {
	cleanup := testenv.IsolateHome()
	code := m.Run()
	cleanup()
	os.Exit(code)
}
