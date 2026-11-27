//go:build bigcache

package app

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/hfcache"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
)

func bigCacheParts(ms []hfcache.CachedModel) (paths []string, mb int64) {
	for _, m := range ms {
		mb += m.SizeMB
		paths = append(paths, supervisor.ModelParts(m.Path)...)
	}
	return paths, mb
}

// TestBigCacheStorageSteps times each step of the storage scan.
func TestBigCacheStorageSteps(t *testing.T) {
	useBigCache(t)
	start := time.Now()
	models, _ := hfcache.ScanCachedModels(nil)
	tScan := time.Since(start)
	start = time.Now()
	disks, _ := hfcache.ScanDiskUsage(models, hfcache.GetCacheDir())
	tDisk := time.Since(start)
	start = time.Now()
	unique := hfcache.UniqueModels(models)
	tUnique := time.Since(start)
	all, allMB := bigCacheParts(models)
	one, oneMB := bigCacheParts(unique)
	t.Logf("scanCachedModels: %v (%d models listed, %d MB, %d files)", tScan.Round(time.Microsecond), len(models), allMB, len(all))
	t.Logf("diskUsage:        %v (%d disks, %d MB of models)", tDisk.Round(time.Microsecond), len(disks), disks[0].ModelsMB)
	t.Logf("uniqueModels:     %v (%d models, %d MB, %d files)", tUnique.Round(time.Microsecond), len(unique), oneMB, len(one))
	rc := supervisor.NewRAMCache(nil, supervisor.SysRAM{})
	for _, set := range []struct {
		name  string
		paths []string
	}{{"every listed file", all}, {"each file once", one}} {
		start = time.Now()
		res := rc.ResidentMB(set.paths)
		resS := "unsupported here"
		if res != nil {
			resS = fmt.Sprintf("%d MB", *res)
		}
		t.Logf("residentMB, %s: %v (%s)", set.name, time.Since(start).Round(time.Microsecond), resS)
	}
}

// useBigCache makes the cache and points the manager at it.
func useBigCache(t *testing.T) {
	root := t.TempDir()
	hub := filepath.Join(root, "hub")
	start := time.Now()
	made := makeBigHubCache(t, hub, bigCacheGB())
	t.Logf("made a %d GB cache of sparse files in %v", made>>30, time.Since(start).Round(time.Millisecond))
	t.Setenv("HF_HUB_CACHE", hub)
	t.Setenv("HOME", root)
	t.Setenv("XDG_CACHE_HOME", "")
	t.Setenv("LLAMA_CACHE", "")
}

// makeBigHubCache lays out an HF hub cache under root: blobs with snapshot
// symlinks, split models, projectors, repos that hard-link another repo's
// blob, a second revision pointing at the same blobs, and the small files
// real repos carry. It returns the total size of the distinct GGUF blobs.
func makeBigHubCache(t testing.TB, root string, totalGB int64) int64 {
	t.Helper()
	const gb = int64(1) << 30
	sizes := []int64{4, 9, 18, 27, 5, 13, 31, 8}
	var made int64
	blob := func(repoDir, name string, size int64) string {
		p := filepath.Join(repoDir, "blobs", name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		f, err := os.Create(p)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		f.Close()
		return p
	}
	link := func(repoDir, rev, file, blobName string) {
		p := filepath.Join(repoDir, "snapshots", rev, file)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		rel, err := filepath.Rel(filepath.Dir(p), filepath.Join(repoDir, "blobs", blobName))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(rel, p); err != nil {
			t.Fatal(err)
		}
	}
	var prevBlob string
	for i := 0; made < totalGB*gb; i++ {
		repo := filepath.Join(root, fmt.Sprintf("models--org%d--model-%d-GGUF", i%7, i))
		rev := fmt.Sprintf("%040x", i+1)
		size := sizes[i%len(sizes)] * gb
		switch {
		case i%5 == 1: // a split model
			n := 2 + i%4
			for k := 1; k <= n; k++ {
				name := fmt.Sprintf("b%d-%d", i, k)
				blob(repo, name, size/int64(n))
				link(repo, rev, fmt.Sprintf("Q4_K_M/model-%d-Q4_K_M-%05d-of-%05d.gguf", i, k, n), name)
			}
			made += size
		case i%9 == 4 && prevBlob != "": // hard link of another repo's blob
			p := filepath.Join(repo, "blobs", "h"+strconv.Itoa(i))
			if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(prevBlob, p); err != nil {
				t.Fatal(err)
			}
			link(repo, rev, fmt.Sprintf("model-%d-Q8_0.gguf", i), "h"+strconv.Itoa(i))
		default:
			name := fmt.Sprintf("b%d", i)
			prevBlob = blob(repo, name, size)
			link(repo, rev, fmt.Sprintf("model-%d-Q4_K_M.gguf", i), name)
			made += size
			if i%3 == 0 {
				blob(repo, name+"-mm", 900<<20)
				link(repo, rev, fmt.Sprintf("mmproj-model-%d-f16.gguf", i), name+"-mm")
				made += 900 << 20
			}
			if i%4 == 0 { // an older revision with the same files
				link(repo, fmt.Sprintf("%040x", i+1000), fmt.Sprintf("model-%d-Q4_K_M.gguf", i), name)
			}
		}
		for _, small := range []string{"README.md", "config.json", ".gitattributes"} {
			blob(repo, "s"+small+strconv.Itoa(i), 2048)
			link(repo, rev, small, "s"+small+strconv.Itoa(i))
		}
	}
	return made
}

func bigCacheGB() int64 {
	if v, err := strconv.ParseInt(os.Getenv("BIGCACHE_GB"), 10, 64); err == nil && v > 0 {
		return v
	}
	return 500
}
