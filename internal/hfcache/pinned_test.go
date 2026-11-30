package hfcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

const rev = "0123456789abcdef0123456789abcdef01234567"

// pinnedHF serves /owner/model/resolve/<rev>/<path> from bodies, counting
// requests; a slow body waits for release.
func pinnedHF(t *testing.T, bodies map[string]string, slow string, release chan struct{}) *atomic.Int32 {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		_, rest, ok := strings.Cut(r.URL.Path, "/resolve/"+rev+"/")
		body, have := bodies[rest]
		if !ok || !have {
			http.NotFound(w, r)
			return
		}
		if rest == slow {
			w.Write([]byte(body[:1]))
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.Write([]byte(body[1:]))
			return
		}
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	hermeticCaches(t)
	old := HfResolveBase
	HfResolveBase = srv.URL
	t.Cleanup(func() { HfResolveBase = old })
	return &n
}

func pinned(path, body string) config.ImageFile {
	sum := sha256.Sum256([]byte(body))
	return config.ImageFile{Repo: "owner/model", Rev: rev, Path: path, Size: int64(len(body)), SHA256: hex.EncodeToString(sum[:])}
}

// TestStartPinnedTwoParts: both parts of a split model are saved under
// snapshots/<rev>/, checked; then the after step runs and the job is done.
func TestStartPinnedTwoParts(t *testing.T) {
	a, b := "first part of the model", "second part of the model"
	pinnedHF(t, map[string]string{"m-00001-of-00002.gguf": a, "m-00002-of-00002.gguf": b}, "", nil)
	files := []config.ImageFile{pinned("m-00001-of-00002.gguf", a), pinned("m-00002-of-00002.gguf", b)}
	dm := NewDownloadManager()
	var ran atomic.Bool
	if err := dm.StartPinned("owner/model", "Q4_K_M", files, func(ctx context.Context, logf func(string)) error {
		logf("starting the model")
		ran.Store(true)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st := waitDownload(t, dm)
	if st.Status != "done" || !ran.Load() {
		t.Fatalf("status %+v", st)
	}
	for _, f := range files {
		p, ok := f.LocalPath()
		if !ok || !strings.Contains(p, "snapshots/"+rev+"/") {
			t.Errorf("%s not in place: %q", f.Path, p)
		}
	}
	logs := strings.Join(st.Logs, "\n")
	for _, want := range []string{"file 1 of 2", "file 2 of 2", "checking", "starting the model"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs lack %q:\n%s", want, logs)
		}
	}
}

// TestStartPinnedBadHash: a file that doesn't match its SHA-256 is thrown
// away and the job fails; the after step never runs.
func TestStartPinnedBadHash(t *testing.T) {
	pinnedHF(t, map[string]string{"m.gguf": "tampered bytes!"}, "", nil)
	f := pinned("m.gguf", "original bytes!")
	dm := NewDownloadManager()
	if err := dm.StartPinned("owner/model", "Q4_K_M", []config.ImageFile{f}, func(context.Context, func(string)) error {
		t.Error("after ran")
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	st := waitDownload(t, dm)
	if st.Status != "failed" || !strings.Contains(strings.Join(st.Logs, "\n"), "corrupt") {
		t.Errorf("status %+v", st)
	}
	if _, ok := f.LocalPath(); ok {
		t.Error("the bad file was kept")
	}
	dir := f.SnapshotDir(rev)
	if ents, _ := os.ReadDir(dir); len(ents) != 0 {
		t.Errorf("left behind: %v", ents)
	}
}

// TestStartPinnedStopAndBusy: one download at a time; Stop stops it.
func TestStartPinnedStopAndBusy(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	pinnedHF(t, map[string]string{"m.gguf": "a slow model file"}, "m.gguf", release)
	dm := NewDownloadManager()
	if err := dm.StartPinned("owner/model", "Q4_K_M", []config.ImageFile{pinned("m.gguf", "a slow model file")}, nil); err != nil {
		t.Fatal(err)
	}
	if err := dm.StartPinned("owner/other", "Q4_K_M", []config.ImageFile{pinned("x.gguf", "x")}, nil); err == nil {
		t.Error("a second download started")
	}
	if err := dm.Start("owner/other", "Q4_K_M"); err == nil {
		t.Error("a quant download started meanwhile")
	}
	dm.Stop()
	if st := waitDownload(t, dm); st.Status != "stopped" {
		t.Errorf("status %+v", st)
	}
}

// TestStartPinnedAfterFails: the after step's error fails the job.
func TestStartPinnedAfterFails(t *testing.T) {
	pinnedHF(t, map[string]string{"m.gguf": "ok"}, "", nil)
	dm := NewDownloadManager()
	dm.StartPinned("owner/model", "Q4_K_M", []config.ImageFile{pinned("m.gguf", "ok")}, func(context.Context, func(string)) error {
		return errors.New("it doesn't fit after all")
	})
	if st := waitDownload(t, dm); st.Status != "failed" || !strings.Contains(strings.Join(st.Logs, "\n"), "doesn't fit") {
		t.Errorf("status %+v", st)
	}
}

// TestStartPinnedAlreadyThere: files already in the cache aren't fetched
// again.
func TestStartPinnedAlreadyThere(t *testing.T) {
	n := pinnedHF(t, map[string]string{"m.gguf": "cached"}, "", nil)
	f := pinned("m.gguf", "cached")
	if err := FetchPinned(context.Background(), f, Progress{Log: func(string) {}}); err != nil {
		t.Fatal(err)
	}
	before := n.Load()
	dm := NewDownloadManager()
	dm.StartPinned("owner/model", "Q4_K_M", []config.ImageFile{f}, nil)
	if st := waitDownload(t, dm); st.Status != "done" || n.Load() != before {
		t.Errorf("status %+v, %d requests", st, n.Load()-before)
	}
}
