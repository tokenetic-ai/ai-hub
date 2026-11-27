//go:build linux && (amd64 || arm64)

package supervisor

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

// SysRAM is the RAM tier's Linux side: /proc/meminfo, mincore, readahead at
// idle I/O priority, and mlock.
type SysRAM struct{}

func (SysRAM) Supported() (bool, string) { return true, "" }

func (SysRAM) MemInfo() (avail, total int64, err error) {
	f, err := os.Open("/proc/meminfo")
	if err != nil {
		return 0, 0, err
	}
	defer f.Close()
	return ParseMemInfo(f)
}

func ParseMemInfo(r io.Reader) (avail, total int64, err error) {
	sc := bufio.NewScanner(r)
	found := 0
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(v)
		if len(fields) == 0 {
			continue
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			continue
		}
		switch k {
		case "MemAvailable":
			avail, found = n*1024, found+1
		case "MemTotal":
			total, found = n*1024, found+1
		}
	}
	if found < 2 {
		return 0, 0, fmt.Errorf("no MemAvailable/MemTotal in /proc/meminfo")
	}
	return avail, total, sc.Err()
}

const residentWindow = int64(1) << 30

// Resident is how many bytes of the file are in the page cache: cachestat
// where the kernel has it, else mincore.
func (SysRAM) Resident(path string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	if r, ok := CachestatResident(f); ok {
		return min(r, fi.Size()), nil
	}
	return MincoreResident(f, fi.Size())
}

// sysCachestat is cachestat(2), Linux 6.5+ (one number on every arch).
const sysCachestat = 451

// noCachestat is set once the kernel refuses cachestat (older than 6.5, or
// a seccomp filter); resident then uses mincore.
var noCachestat atomic.Bool

// cachestatFS are the filesystems (statfs magic) whose files keep their own
// page cache: ext2/3/4, xfs, btrfs, f2fs, tmpfs. Others may answer 0 for a
// cached file (an overlayfs or FUSE passthrough file's pages belong to the
// file underneath), so they get mincore, which goes through mmap.
var cachestatFS = map[int64]bool{0xEF53: true, 0x58465342: true, 0x9123683E: true, 0xF2F52010: true, 0x01021994: true}

// CachestatResident counts the file's pages in the page cache in one call
// that visits only the pages present; mincore looks up every page of the
// file, which takes seconds over hundreds of GB of models.
func CachestatResident(f *os.File) (int64, bool) {
	if noCachestat.Load() {
		return 0, false
	}
	var sfs syscall.Statfs_t
	if err := syscall.Fstatfs(int(f.Fd()), &sfs); err != nil || !cachestatFS[int64(sfs.Type)] {
		return 0, false
	}
	var rng struct{ off, len uint64 } // len 0: to the end of the file
	var cs struct{ cache, dirty, writeback, evicted, recentlyEvicted uint64 }
	_, _, e := syscall.Syscall6(sysCachestat, f.Fd(), uintptr(unsafe.Pointer(&rng)), uintptr(unsafe.Pointer(&cs)), 0, 0, 0)
	if e != 0 {
		if e == syscall.ENOSYS || e == syscall.EPERM {
			noCachestat.Store(true)
		}
		return 0, false
	}
	return int64(cs.cache) * int64(os.Getpagesize()), true
}

// MincoreResident maps the file a window at a time and asks mincore which
// pages are in the page cache. Mapping reads nothing.
func MincoreResident(f *os.File, size int64) (int64, error) {
	page := int64(os.Getpagesize())
	vec := make([]byte, residentWindow/page)
	var res int64
	for off := int64(0); off < size; off += residentWindow {
		n := min(residentWindow, size-off)
		data, err := syscall.Mmap(int(f.Fd()), off, int(n), syscall.PROT_READ, syscall.MAP_SHARED)
		if err != nil {
			return res, err
		}
		_, _, e := syscall.Syscall(syscall.SYS_MINCORE, uintptr(unsafe.Pointer(&data[0])), uintptr(n), uintptr(unsafe.Pointer(&vec[0])))
		pages := (n + page - 1) / page
		if e == 0 {
			for i := int64(0); i < pages; i++ {
				if vec[i]&1 != 0 {
					res += page
				}
			}
		}
		_ = syscall.Munmap(data)
		if e != 0 {
			return res, e
		}
	}
	return min(res, size), nil
}

// idleIO puts the calling thread in the idle I/O class (ioprio is per
// thread): IOPRIO_WHO_PROCESS, this thread, IOPRIO_CLASS_IDLE << 13.
func idleIO() {
	_, _, _ = syscall.Syscall(syscall.SYS_IOPRIO_SET, 1, 0, uintptr(3<<13))
}

// onIdleThread runs fn on an OS thread of its own at idle I/O priority. The
// goroutine ends still locked to it, so Go discards the thread rather than
// handing its priority to other goroutines.
func onIdleThread(fn func() error) error {
	done := make(chan error, 1)
	go func() {
		runtime.LockOSThread()
		idleIO()
		done <- fn()
	}()
	return <-done
}

// Warm reads the file in chunks (posix_fadvise SEQUENTIAL doubles readahead),
// at most ramWarmRate, pausing between chunks.
func (SysRAM) Warm(ctx context.Context, path string, pause func(context.Context) error) error {
	return onIdleThread(func() error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		defer f.Close()
		const posixFadvSequential = 2
		_, _, _ = syscall.Syscall6(syscall.SYS_FADVISE64, f.Fd(), 0, 0, posixFadvSequential, 0, 0)
		buf := make([]byte, ramWarmChunk)
		start, read := time.Now(), int64(0)
		for {
			if err := pause(ctx); err != nil {
				return err
			}
			n, err := f.Read(buf)
			read += int64(n)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return err
			}
			if ramWarmRate > 0 {
				if ahead := time.Duration(float64(read)/float64(ramWarmRate)*float64(time.Second)) - time.Since(start); ahead > 0 {
					t := time.NewTimer(ahead)
					select {
					case <-t.C:
					case <-ctx.Done():
						t.Stop()
						return ctx.Err()
					}
				}
			}
		}
	})
}

type sysLock struct{ data []byte }

func (l *sysLock) Unlock() {
	_ = syscall.Munlock(l.data)
	_ = syscall.Munmap(l.data)
}

// lock maps the whole file and mlocks it a chunk at a time (each chunk is
// read from disk as it locks), so a load can pause it.
func (SysRAM) Lock(ctx context.Context, path string, pause func(context.Context) error) (RamLock, error) {
	var l *sysLock
	err := onIdleThread(func() error {
		f, err := os.Open(path)
		if err != nil {
			return err
		}
		fi, err := f.Stat()
		if err != nil || fi.Size() == 0 {
			f.Close()
			return fmt.Errorf("can't map an empty or unreadable file")
		}
		data, err := syscall.Mmap(int(f.Fd()), 0, int(fi.Size()), syscall.PROT_READ, syscall.MAP_SHARED)
		f.Close()
		if err != nil {
			return err
		}
		for off := int64(0); off < int64(len(data)); off += ramLockChunk {
			if err := pause(ctx); err != nil {
				_ = syscall.Munlock(data)
				_ = syscall.Munmap(data)
				return err
			}
			end := min(off+ramLockChunk, int64(len(data)))
			if err := syscall.Mlock(data[off:end]); err != nil {
				_ = syscall.Munlock(data)
				_ = syscall.Munmap(data)
				if errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.ENOMEM) || errors.Is(err, syscall.EAGAIN) {
					return &LockDeniedError{Err: err}
				}
				return err
			}
		}
		l = &sysLock{data: data}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return l, nil
}
