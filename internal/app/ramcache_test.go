package app

import (
	"context"
	"errors"
	"path/filepath"
	"sync"

	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// fakeRAM is the system for the tier's tests: residency per file, a
// MemAvailable that locked bytes come out of, and a log of what was done.
type fakeRAM struct {
	mu       sync.Mutex
	avail    int64
	res      map[string]int64
	size     map[string]int64
	locked   map[string]bool
	denyLock bool
	calls    []string
	gate     chan struct{} // if set, warm and lock wait for it
}

func (f *fakeRAM) Supported() (bool, string) { return true, "" }

func (f *fakeRAM) MemInfo() (int64, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.avail, 256 * supervisor.Gib, nil
}

func (f *fakeRAM) Resident(p string) (int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.res[p], nil
}

func (f *fakeRAM) work(ctx context.Context, p string, pause func(context.Context) error) error {
	if f.gate != nil {
		select {
		case <-f.gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return pause(ctx)
}

func (f *fakeRAM) Warm(ctx context.Context, p string, pause func(context.Context) error) error {
	if err := f.work(ctx, p, pause); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, "warm "+filepath.Base(p))
	f.res[p] = f.size[p]
	return nil
}

type fakeLock struct {
	f *fakeRAM
	p string
}

func (l fakeLock) Unlock() {
	l.f.mu.Lock()
	defer l.f.mu.Unlock()
	l.f.calls = append(l.f.calls, "unlock "+filepath.Base(l.p))
	delete(l.f.locked, l.p)
	l.f.avail += l.f.size[l.p]
}

func (f *fakeRAM) Lock(ctx context.Context, p string, pause func(context.Context) error) (supervisor.RamLock, error) {
	if err := f.work(ctx, p, pause); err != nil {
		return nil, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.denyLock {
		f.calls = append(f.calls, "lock denied "+filepath.Base(p))
		return nil, &supervisor.LockDeniedError{Err: errors.New("cannot allocate memory")}
	}
	f.calls = append(f.calls, "lock "+filepath.Base(p))
	f.locked[p] = true
	f.res[p] = f.size[p]
	f.avail -= f.size[p]
	return fakeLock{f, p}, nil
}

func (f *fakeRAM) took() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := f.calls
	f.calls = nil
	return out
}
