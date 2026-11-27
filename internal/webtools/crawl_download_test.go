package webtools

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type zipEntry struct {
	name, body string
	mode       os.FileMode
}

func makeZip(t *testing.T, entries []zipEntry) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Deflate}
		h.SetMode(e.mode)
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		w.Write([]byte(e.body))
	}
	zw.Close()
	return buf.Bytes()
}

// cftServer is Google's index and storage, both on one test server.
func cftServer(t *testing.T, platform string, zipBody []byte) *httptest.Server {
	t.Helper()
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/index.json":
			fmt.Fprintf(w, `{"channels":{"Stable":{"version":"158.0.8127.37","downloads":{"chrome-headless-shell":[{"platform":%q,"url":"%s/shell.zip"}]}}}}`, platform, srv.URL)
		case "/shell.zip":
			w.Write(zipBody)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestDownloadChromeUnpacksTheBuild(t *testing.T) {
	z := makeZip(t, []zipEntry{
		{"chrome-headless-shell-linux64/", "", os.ModeDir | 0o755},
		{"chrome-headless-shell-linux64/chrome-headless-shell", "#!/bin/sh\n", 0o755},
		{"chrome-headless-shell-linux64/libfoo.so", "lib", 0o644},
		{"chrome-headless-shell-linux64/libfoo.so.1", "libfoo.so", os.ModeSymlink | 0o777},
	})
	srv := cftServer(t, "linux64", z)
	dir := t.TempDir()
	host := strings.TrimPrefix(strings.Split(srv.URL, ":")[1], "//")
	bin, version, err := downloadChrome(context.Background(), srv.Client(), srv.URL+"/index.json", dir, "linux", "amd64", host)
	if err != nil {
		t.Fatal(err)
	}
	if version != "158.0.8127.37" || bin != filepath.Join(dir, version, "chrome-headless-shell-linux64", "chrome-headless-shell") {
		t.Fatalf("%s %s", bin, version)
	}
	if st, err := os.Stat(bin); err != nil || st.Mode()&0o111 == 0 {
		t.Fatalf("not a program: %v", err)
	}
	if l, err := os.Readlink(filepath.Join(filepath.Dir(bin), "libfoo.so.1")); err != nil || l != "libfoo.so" {
		t.Fatalf("link: %q %v", l, err)
	}
}

func TestDownloadChromeRefusesWhatIsntGoogles(t *testing.T) {
	z := makeZip(t, []zipEntry{{"chrome-headless-shell-linux64/chrome-headless-shell", "x", 0o755}})
	srv := cftServer(t, "linux64", z)
	// A URL on another host than Google's storage.
	if _, _, err := downloadChrome(context.Background(), srv.Client(), srv.URL+"/index.json", t.TempDir(), "linux", "amd64", "storage.googleapis.com"); err == nil {
		t.Fatal("downloaded from a host that isn't Google's storage")
	}
	// No build for ARM Linux.
	if _, _, err := downloadChrome(context.Background(), srv.Client(), srv.URL+"/index.json", t.TempDir(), "linux", "arm64", "x"); err != ErrNoChromeBuild {
		t.Fatalf("ARM Linux: %v", err)
	}
}

func TestUnzipSafelyRefusesEscapes(t *testing.T) {
	for name, entries := range map[string][]zipEntry{
		"dot dot":       {{"../evil", "x", 0o644}},
		"deep dot dot":  {{"a/../../evil", "x", 0o644}},
		"absolute link": {{"a/link", "/etc/passwd", os.ModeSymlink | 0o777}},
		"escaping link": {{"a/link", "../../outside", os.ModeSymlink | 0o777}},
		"backslash":     {{`a\..\..\evil`, "x", 0o644}},
	} {
		dir := t.TempDir()
		zp := filepath.Join(dir, "x.zip")
		os.WriteFile(zp, makeZip(t, entries), 0o644)
		dest := filepath.Join(dir, "out")
		if err := unzipSafely(zp, dest); err == nil {
			t.Errorf("%s: unpacked", name)
		}
		if _, err := os.Stat(filepath.Join(dir, "evil")); err == nil {
			t.Errorf("%s: wrote outside the folder", name)
		}
	}
}
