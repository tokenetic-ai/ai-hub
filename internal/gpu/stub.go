package gpu

import (
	"context"
	"errors"
	"time"
)

// StubTools makes the GPU queries see only the tools in onPath and answers
// their runs with run, for tests. The returned func puts the real ones back.
func StubTools(onPath map[string]bool, run func(name string, args ...string) ([]byte, error)) (restore func()) {
	oldRun, oldLook := RunGPUTool, LookGPUTool
	forget := func() {
		gpuMon.mu.Lock()
		gpuMon.lastAt = time.Time{}
		gpuMon.mu.Unlock()
	}
	forget()
	RunGPUTool = func(_ context.Context, name string, args ...string) ([]byte, error) { return run(name, args...) }
	LookGPUTool = func(name string) (string, error) {
		if onPath[name] {
			return "/usr/bin/" + name, nil
		}
		return "", errors.New("not found")
	}
	return func() {
		RunGPUTool, LookGPUTool = oldRun, oldLook
		forget()
	}
}

// ResetHIP forgets the cached rocminfo mapping, for tests. The returned func
// forgets it again and puts back rocminfo's runner and the retry interval.
func ResetHIP() (restore func()) {
	forget := func() {
		hipMu.Lock()
		hipMap, hipRetryAt = nil, time.Time{}
		hipMu.Unlock()
	}
	forget()
	oldRun, oldRetry := RunRocminfo, hipRetryInterval
	return func() {
		forget()
		RunRocminfo, hipRetryInterval = oldRun, oldRetry
	}
}

// NoTools keeps the machine's own rocm-smi, nvidia-smi, rocminfo and ioreg
// from running (on the server rocm-smi takes about a second and reports the
// real cards): every test binary calls it first, and a test that needs a
// tool swaps one in with StubTools.
func NoTools() {
	LookGPUTool = func(string) (string, error) { return "", errors.New("no GPU tools in tests") }
	RunGPUTool = func(context.Context, string, ...string) ([]byte, error) {
		return nil, errors.New("no GPU tools in tests")
	}
	RunRocminfo = func(context.Context) ([]byte, error) { return nil, errors.New("no GPU tools in tests") }
}
