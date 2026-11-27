package app

import (
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/gpu"
)

func stubGPUTools(t *testing.T, onPath map[string]bool, run func(name string, args ...string) ([]byte, error)) {
	t.Helper()
	t.Cleanup(gpu.StubTools(onPath, run))
}

func resetHIPCache(t *testing.T) {
	t.Helper()
	t.Cleanup(gpu.ResetHIP())
}
