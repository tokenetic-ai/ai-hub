package webtools

// Downloading a browser (Settings, Web tools, Browser: "Download Chrome for
// Testing"). For machines without Chrome, the admin can fetch Google's
// official Chrome for Testing build of chrome-headless-shell, made for
// automation, into AI Hub's cache folder. It never happens by itself: the
// admin presses the button and confirms with the password, and then
// crawler.browser.chrome_path points at it.

import (
	"archive/zip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

// cftIndex lists the current Chrome for Testing builds.
const cftIndex = "https://googlechromelabs.github.io/chrome-for-testing/last-known-good-versions-with-downloads.json"

// cftHost is the only host downloads may come from.
const cftHost = "storage.googleapis.com"

const (
	cftMaxZip   = 400 << 20 // a build is about 100 MB
	cftMaxFiles = 2000
	cftMaxTotal = 1 << 30 // unpacked
)

// ErrNoChromeBuild is a machine Google builds no Chrome for Testing for.
var ErrNoChromeBuild = errors.New("Google has no Chrome for Testing for this machine (ARM Linux): install your distribution's Chromium")

// cftPlatform is Chrome for Testing's name for this machine.
func cftPlatform(goos, goarch string) (string, bool) {
	switch goos + "/" + goarch {
	case "darwin/arm64":
		return "mac-arm64", true
	case "darwin/amd64":
		return "mac-x64", true
	case "linux/amd64":
		return "linux64", true
	}
	return "", false
}

// ChromeDownloadDir is where downloaded browsers go.
func ChromeDownloadDir() string {
	if dir, err := os.UserCacheDir(); err == nil {
		return filepath.Join(dir, "ai-hub", "chrome-for-testing")
	}
	return filepath.Join(os.TempDir(), "ai-hub-chrome-for-testing")
}

type cftIndexDoc struct {
	Channels map[string]struct {
		Version   string `json:"version"`
		Downloads map[string][]struct {
			Platform string `json:"platform"`
			URL      string `json:"url"`
		} `json:"downloads"`
	} `json:"channels"`
}

// DownloadChrome fetches the stable chrome-headless-shell for this machine
// into dir and returns the program's path and its version.
func DownloadChrome(ctx context.Context, dir string) (string, string, error) {
	return downloadChrome(ctx, &http.Client{Timeout: 10 * time.Minute}, cftIndex, dir, runtime.GOOS, runtime.GOARCH, cftHost)
}

func downloadChrome(ctx context.Context, client *http.Client, index, dir, goos, goarch, allowHost string) (string, string, error) {
	platform, ok := cftPlatform(goos, goarch)
	if !ok {
		return "", "", ErrNoChromeBuild
	}
	var doc cftIndexDoc
	if err := getJSONTo(ctx, client, index, &doc); err != nil {
		return "", "", fmt.Errorf("reading Google's list of builds: %w", err)
	}
	stable, ok := doc.Channels["Stable"]
	if !ok || stable.Version == "" {
		return "", "", fmt.Errorf("Google's list of builds has no stable version")
	}
	var zipURL string
	for _, d := range stable.Downloads["chrome-headless-shell"] {
		if d.Platform == platform {
			zipURL = d.URL
		}
	}
	u, err := url.Parse(zipURL)
	if zipURL == "" || err != nil || u.Scheme != "https" || u.Hostname() != allowHost {
		return "", "", fmt.Errorf("no download for %s from %s in Google's list", platform, allowHost)
	}
	version := stable.Version
	if strings.ContainsAny(version, `/\`) || strings.Contains(version, "..") {
		return "", "", fmt.Errorf("a strange version %q", version)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", "", err
	}
	tmp, err := os.CreateTemp(dir, "download-*.zip")
	if err != nil {
		return "", "", err
	}
	defer os.Remove(tmp.Name())
	defer tmp.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, zipURL, nil)
	if err != nil {
		return "", "", err
	}
	resp, err := client.Do(req)
	if err != nil {
		return "", "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", "", fmt.Errorf("the download answered %s", resp.Status)
	}
	n, err := io.Copy(tmp, io.LimitReader(resp.Body, cftMaxZip+1))
	if err != nil {
		return "", "", err
	}
	if n > cftMaxZip {
		return "", "", fmt.Errorf("the download is larger than %d MB", cftMaxZip>>20)
	}
	dest := filepath.Join(dir, version)
	os.RemoveAll(dest + ".partial")
	if err := unzipSafely(tmp.Name(), dest+".partial"); err != nil {
		os.RemoveAll(dest + ".partial")
		return "", "", err
	}
	os.RemoveAll(dest)
	if err := os.Rename(dest+".partial", dest); err != nil {
		return "", "", err
	}
	bin := filepath.Join(dest, "chrome-headless-shell-"+platform, "chrome-headless-shell")
	if st, err := os.Stat(bin); err != nil || st.Mode()&0o111 == 0 {
		return "", "", fmt.Errorf("the download has no chrome-headless-shell program")
	}
	return bin, version, nil
}

func getJSONTo(ctx context.Context, client *http.Client, u string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s", resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}

// unzipSafely unpacks zipPath into dest: no path may leave dest, links may
// only point inside it, and the size and number of files are capped.
func unzipSafely(zipPath, dest string) error {
	zr, err := zip.OpenReader(zipPath)
	if err != nil {
		return err
	}
	defer zr.Close()
	if len(zr.File) > cftMaxFiles {
		return fmt.Errorf("the download has too many files")
	}
	root, err := filepath.Abs(dest)
	if err != nil {
		return err
	}
	inside := func(p string) bool {
		rel, err := filepath.Rel(root, p)
		return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
	}
	var total int64
	for _, f := range zr.File {
		target := filepath.Join(root, filepath.FromSlash(f.Name))
		if !inside(target) || strings.Contains(f.Name, `\`) {
			return fmt.Errorf("the download holds a path outside its folder: %q", f.Name)
		}
		mode := f.Mode()
		switch {
		case f.FileInfo().IsDir():
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			continue
		case mode&os.ModeSymlink != 0:
			rc, err := f.Open()
			if err != nil {
				return err
			}
			link, err := io.ReadAll(io.LimitReader(rc, 4096))
			rc.Close()
			if err != nil {
				return err
			}
			if filepath.IsAbs(string(link)) || !inside(filepath.Join(filepath.Dir(target), string(link))) {
				return fmt.Errorf("the download holds a link outside its folder: %q", f.Name)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			if err := os.Symlink(string(link), target); err != nil {
				return err
			}
			continue
		case !mode.IsRegular():
			return fmt.Errorf("the download holds an unusual file: %q", f.Name)
		}
		total += int64(f.UncompressedSize64)
		if total > cftMaxTotal {
			return fmt.Errorf("the download unpacks to more than %d MB", cftMaxTotal>>20)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		perm := os.FileMode(0o644)
		if mode&0o111 != 0 {
			perm = 0o755
		}
		if err := writeZipFile(f, target, perm); err != nil {
			return err
		}
	}
	return nil
}

func writeZipFile(f *zip.File, target string, perm os.FileMode) error {
	rc, err := f.Open()
	if err != nil {
		return err
	}
	defer rc.Close()
	out, err := os.OpenFile(target, os.O_CREATE|os.O_WRONLY|os.O_TRUNC|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1)); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
