package hfcache

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

// FetchPinned fetches one file into the hub cache at its pinned commit
// (snapshots/<rev>/), checks its size and SHA-256, and only then gives it
// its final name. A file already there (any model's) is left as it is.
func FetchPinned(ctx context.Context, f config.ImageFile, pr Progress) error {
	if _, ok := f.LocalPath(); ok {
		return nil // another model fetched it
	}
	if err := config.ValidateRepo(f.Repo); err != nil {
		return err
	}
	dir := f.SnapshotDir(f.Rev)
	dest := filepath.Join(dir, filepath.FromSlash(f.Path))
	if !strings.HasPrefix(filepath.Clean(dest), filepath.Clean(dir)+string(os.PathSeparator)) {
		return fmt.Errorf("unsafe path %q", f.Path)
	}
	if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
		return err
	}
	tmp := dest + ".incomplete"
	defer os.Remove(tmp)
	pr.Log(fmt.Sprintf("downloading %s from %s (%d MB)", path.Base(f.Path), f.Repo, f.Size>>20))
	u := HfResolveBase + "/" + f.Repo + "/resolve/" + f.Rev + "/" + FileURLPath(f.Path)
	if err := DownloadToFile(ctx, u, tmp, pr); err != nil {
		return err
	}
	pr.Log("checking " + path.Base(f.Path))
	if err := checkFileHash(tmp, f.Size, f.SHA256); err != nil {
		return err
	}
	if err := os.Rename(tmp, dest); err != nil {
		return err
	}
	pr.Log("fetched " + path.Base(f.Path))
	return nil
}

func checkFileHash(p string, size int64, want string) error {
	fh, err := os.Open(p)
	if err != nil {
		return err
	}
	defer fh.Close()
	h := sha256.New()
	n, err := io.Copy(h, fh)
	if err != nil {
		return err
	}
	if n != size {
		return fmt.Errorf("got %d bytes, expected %d", n, size)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return fmt.Errorf("the file is corrupt (SHA-256 %s, expected %s)", got, want)
	}
	return nil
}

// freeSpaceMargin is kept free on the disk after a download.
const freeSpaceMargin = 1 << 30

// StartPinned downloads files, each pinned to its commit and checked, one
// after another like Start (one download at a time, the same status and
// progress lines), then runs after (with the job's log), whose error fails
// the job: the model catalog sets up the downloaded model there. repo and
// quant name the job in the status.
func (dm *DownloadManager) StartPinned(repo, quant string, files []config.ImageFile, after func(ctx context.Context, logf func(string)) error) error {
	if len(files) == 0 {
		return fmt.Errorf("nothing to download")
	}
	dm.mu.Lock()
	if job := dm.active; job != nil && job.status() == "downloading" {
		dm.mu.Unlock()
		return fmt.Errorf("download already in progress: %s:%s", job.Repo, job.Quant)
	}
	ctx, cancel := context.WithCancel(context.Background())
	job := &DownloadJob{Repo: repo, Quant: quant, Status: "downloading", Started: time.Now(), cancel: cancel}
	dm.active = job
	dm.mu.Unlock()

	var need int64
	for _, f := range files {
		if _, ok := f.LocalPath(); !ok {
			need += f.Size
		}
	}
	hub := config.HuggingfaceHubDir()
	if need > 0 {
		if err := os.MkdirAll(hub, 0o755); err != nil {
			job.finish("failed", "creating the model folder: "+err.Error())
			return err
		}
		if _, _, free, err := fsStat(hub); err == nil && free > 0 && int64(free) < need+freeSpaceMargin {
			msg := fmt.Sprintf("not enough disk space: %.1f GB free in %s, %.1f GB needed", float64(free)/(1<<30), hub, float64(need+freeSpaceMargin)/(1<<30))
			job.finish("failed", msg)
			return fmt.Errorf("%s", msg)
		}
	}
	log.Printf("[download] started: %s:%s (%d file(s), pinned)", repo, quant, len(files))
	go func() {
		for i, f := range files {
			if ctx.Err() != nil {
				job.finish("stopped", "download stopped by user")
				return
			}
			if len(files) > 1 {
				job.log(fmt.Sprintf("file %d of %d", i+1, len(files)))
			}
			if err := FetchPinned(ctx, f, Progress{Log: job.log, Every: 2 * time.Second}); err != nil {
				if ctx.Err() != nil {
					job.finish("stopped", "download stopped by user")
				} else {
					job.finish("failed", err.Error())
				}
				return
			}
		}
		if after != nil {
			if err := after(ctx, job.log); err != nil {
				if ctx.Err() != nil {
					job.finish("stopped", "stopped by user")
				} else {
					job.finish("failed", err.Error())
				}
				return
			}
		}
		job.finish("done", "done")
	}()
	return nil
}
