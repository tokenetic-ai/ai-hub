//go:build linux && (amd64 || arm64)

package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func TestParseMemInfo(t *testing.T) {
	avail, total, err := supervisor.ParseMemInfo(strings.NewReader("MemTotal:       263840768 kB\nMemFree:  1000 kB\nMemAvailable:   200000000 kB\n"))
	if err != nil || avail != 200000000*1024 || total != 263840768*1024 {
		t.Errorf("%d %d %v", avail, total, err)
	}
	if _, _, err := supervisor.ParseMemInfo(strings.NewReader("MemFree: 1 kB\n")); err == nil {
		t.Error("missing fields")
	}
}

// On Linux the real calls run against a small file: warming makes it
// resident (it was just written, so it likely is already), and residency
// never exceeds the size. No mlock here.
func TestSysRAMOnAFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(p, make([]byte, 3<<20+123), 0o644); err != nil {
		t.Fatal(err)
	}
	s := supervisor.SysRAM{}
	if err := s.Warm(context.Background(), p, func(context.Context) error { return nil }); err != nil {
		t.Fatal(err)
	}
	res, err := s.Resident(p)
	if err != nil || res <= 0 || res > 3<<20+123 {
		t.Errorf("resident %d %v", res, err)
	}
	if avail, total, err := s.MemInfo(); err != nil || avail <= 0 || total < avail {
		t.Errorf("meminfo %d %d %v", avail, total, err)
	}
}

// cachestat and mincore agree on a file whose first half was dropped from
// the page cache.
func TestResidentCachestatMatchesMincore(t *testing.T) {
	const size = 8 << 20
	p := filepath.Join(t.TempDir(), "m.gguf")
	if err := os.WriteFile(p, bytes.Repeat([]byte{7}, size), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Sync(); err != nil {
		t.Fatal(err)
	}
	const posixFadvDontneed = 4
	_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, size/2, posixFadvDontneed, 0, 0)
	cs, ok := supervisor.CachestatResident(f)
	if !ok {
		t.Skip("no cachestat here (Linux 6.5+ on ext4, xfs, btrfs, f2fs or tmpfs)")
	}
	mc, err := supervisor.MincoreResident(f, size)
	if err != nil || cs != mc || mc <= 0 || mc > size {
		t.Errorf("cachestat %d, mincore %d (%v)", cs, mc, err)
	}
	if r, err := (supervisor.SysRAM{}).Resident(p); err != nil || r != cs {
		t.Errorf("resident %d %v", r, err)
	}
}
