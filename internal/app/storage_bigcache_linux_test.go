//go:build bigcache && linux && (amd64 || arm64)

package app

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

// TestBigCacheResidentMethods times cachestat against mincore over the big
// cache's files, and per page on a file whose pages are in the page cache
// (BIGCACHE_CACHED_GB of real data, 2 by default) and a sparse one.
func TestBigCacheResidentMethods(t *testing.T) {
	useBigCache(t)
	models, _ := hfcache.ScanCachedModels(nil)
	paths, _ := bigCacheParts(hfcache.UniqueModels(models))
	n := int64(2)
	if v, err := strconv.ParseInt(os.Getenv("BIGCACHE_CACHED_GB"), 10, 64); err == nil && v > 0 {
		n = v
	}
	dir := t.TempDir()
	cached := filepath.Join(dir, "cached.gguf")
	f, err := os.Create(cached)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 1<<20)
	for i := range buf {
		buf[i] = byte(i)
	}
	for i := int64(0); i < n<<10; i++ {
		if _, err := f.Write(buf); err != nil {
			t.Fatal(err)
		}
	}
	f.Close()
	sparse := filepath.Join(dir, "sparse.gguf")
	if err := os.WriteFile(sparse, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(sparse, n<<30); err != nil {
		t.Fatal(err)
	}

	measure := func(p string) (int64, error) {
		f, err := os.Open(p)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		fi, _ := f.Stat()
		if r, ok := supervisor.CachestatResident(f); ok {
			return min(r, fi.Size()), nil
		}
		return supervisor.MincoreResident(f, fi.Size())
	}
	viaMincore := func(p string) (int64, error) {
		f, err := os.Open(p)
		if err != nil {
			return 0, err
		}
		defer f.Close()
		fi, _ := f.Stat()
		return supervisor.MincoreResident(f, fi.Size())
	}
	if f, err := os.Open(cached); err == nil {
		if _, ok := supervisor.CachestatResident(f); !ok {
			t.Log("no cachestat here (kernel before 6.5, or a filesystem like overlayfs): both rows are mincore")
		}
		f.Close()
	}
	pages := float64(n<<30) / float64(os.Getpagesize())
	for _, m := range []struct {
		name string
		fn   func(string) (int64, error)
	}{{"resident (cachestat)", measure}, {"mincore", viaMincore}} {
		start := time.Now()
		var sum int64
		for _, p := range paths {
			r, _ := m.fn(p)
			sum += r
		}
		t.Logf("%-20s the cache's %d files: %v (%d MB)", m.name, len(paths), time.Since(start).Round(time.Microsecond), sum>>20)
		for _, p := range []string{cached, sparse} {
			start := time.Now()
			r, err := m.fn(p)
			d := time.Since(start)
			t.Logf("%-20s %s: %d MB of %d GB in %v, %.2f ns a page (%v)", m.name, filepath.Base(p), r>>20, n, d.Round(time.Microsecond), float64(d.Nanoseconds())/pages, err)
		}
	}
}
