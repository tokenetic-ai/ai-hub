package backup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// maxManifest caps manifest.json; real ones are a few KB per thousand files.
const maxManifest = 16 << 20

// Unpack reads the archive in r into dir, accepting only names a backup
// holds (no "..", no absolute paths, no links or devices, nothing twice),
// and checks every file against the manifest: each listed file there with
// its size and SHA-256, nothing that isn't listed.
func Unpack(r io.Reader, dir string, p Paths) (Manifest, error) {
	var m Manifest
	gz, err := gzip.NewReader(r)
	if err != nil {
		return m, fmt.Errorf("this isn't an AI Hub backup (not a .tar.gz): %w", err)
	}
	tr := tar.NewReader(gz)
	got := map[string]File{}
	var manifest []byte
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return m, fmt.Errorf("reading the backup: %w", err)
		}
		if h.Name == ManifestName {
			if manifest != nil {
				return m, errors.New("the backup has two manifests")
			}
			if manifest, err = io.ReadAll(io.LimitReader(tr, maxManifest+1)); err != nil {
				return m, err
			}
			if len(manifest) > maxManifest {
				return m, errors.New("the backup's manifest is too large")
			}
			continue
		}
		if h.Typeflag != tar.TypeReg {
			return m, fmt.Errorf("the backup holds %q, which isn't a plain file: refused", h.Name)
		}
		if p.target(h.Name) == "" {
			return m, fmt.Errorf("the backup holds %q, which an AI Hub backup never has: refused", h.Name)
		}
		if _, dup := got[h.Name]; dup {
			return m, fmt.Errorf("the backup holds %q twice: refused", h.Name)
		}
		dst := filepath.Join(dir, filepath.FromSlash(h.Name))
		if !strings.HasPrefix(dst, filepath.Clean(dir)+string(os.PathSeparator)) {
			return m, fmt.Errorf("unsafe name %q in the backup", h.Name)
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return m, err
		}
		f, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return m, err
		}
		sum := sha256.New()
		n, err := io.Copy(io.MultiWriter(f, sum), tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return m, fmt.Errorf("unpacking %s: %w", h.Name, err)
		}
		got[h.Name] = File{Name: h.Name, Size: n, SHA256: hex.EncodeToString(sum.Sum(nil))}
	}
	if manifest == nil {
		return m, errors.New("the backup has no manifest: it isn't an AI Hub backup, or it was cut short")
	}
	if err := json.Unmarshal(manifest, &m); err != nil {
		return m, fmt.Errorf("reading the backup's manifest: %w", err)
	}
	if m.App != "ai-hub" {
		return m, errors.New("this isn't an AI Hub backup")
	}
	if m.Format > Format {
		return m, fmt.Errorf("this backup was made by a newer AI Hub (%s); install that version or newer to restore it", m.Version)
	}
	listed := map[string]bool{}
	for _, f := range m.Files {
		g, ok := got[f.Name]
		switch {
		case !ok:
			return m, fmt.Errorf("%s is missing from the backup: it was cut short or changed", f.Name)
		case g.Size != f.Size || g.SHA256 != f.SHA256:
			return m, fmt.Errorf("%s doesn't match the backup's manifest: the file is damaged or was changed", f.Name)
		}
		listed[f.Name] = true
	}
	for name := range got {
		if !listed[name] {
			return m, fmt.Errorf("the backup holds %s, which its manifest doesn't list: refused", name)
		}
	}
	if !listed["data/chats.db"] || !listed["config/config.yaml"] {
		return m, errors.New("the backup lacks chats.db or config.yaml")
	}
	return m, nil
}

// CheckSchema refuses a backup whose chats.db is newer than this AI Hub
// reads (chatSchema): an older AI Hub can't open a newer database.
func CheckSchema(m Manifest, chatSchema int) error {
	if m.ChatSchema > chatSchema {
		return fmt.Errorf("this backup was made by AI Hub %s, whose chat database (v%d) is newer than this AI Hub reads (v%d): install that version or newer, then restore", m.Version, m.ChatSchema, chatSchema)
	}
	return nil
}

// Check is a dry run: it unpacks the archive to a temporary folder, checks
// it, and removes the folder, changing nothing else.
func Check(archive string, p Paths, chatSchema int) (Manifest, error) {
	f, err := os.Open(archive)
	if err != nil {
		return Manifest{}, err
	}
	defer f.Close()
	tmp, err := os.MkdirTemp("", "ai-hub-restore-check-")
	if err != nil {
		return Manifest{}, err
	}
	defer os.RemoveAll(tmp)
	m, err := Unpack(f, tmp, p)
	if err != nil {
		return m, err
	}
	return m, CheckSchema(m, chatSchema)
}

// Report is what a restore did.
type Report struct {
	Manifest Manifest
	// Restored are the files written; Aside the earlier ones, renamed to
	// *.before-restore-<time> (nothing is deleted).
	Restored []string
	Aside    []string
}

// Restore puts the archive's files in place of this AI Hub's: it unpacks and
// checks the archive next to chats.db first, then renames the current files
// (and the databases' -wal and -shm, which must never meet another
// database) to *.before-restore-<time>, and moves the archive's in. AI Hub
// must not be running; the caller checks.
func Restore(archive string, p Paths, chatSchema int) (Report, error) {
	var rep Report
	for _, d := range []string{p.configDir(), p.dataDir()} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return rep, err
		}
		if err := checkOwner(d); err != nil {
			return rep, err
		}
	}
	f, err := os.Open(archive)
	if err != nil {
		return rep, err
	}
	defer f.Close()
	staging, err := os.MkdirTemp(p.dataDir(), ".restore-")
	if err != nil {
		return rep, err
	}
	defer os.RemoveAll(staging)
	m, err := Unpack(f, staging, p)
	rep.Manifest = m
	if err != nil {
		return rep, err
	}
	if err := CheckSchema(m, chatSchema); err != nil {
		return rep, err
	}

	stamp := ".before-restore-" + time.Now().Format("20060102-150405")
	// What a restore replaces: all of it, so the restored chats never meet
	// another index or another database's WAL. SearXNG's settings only when
	// the backup has them.
	replace := []string{p.Config, p.Secrets(), p.ChatDB, p.ChatDB + "-wal", p.ChatDB + "-shm",
		p.RAG(), p.RAG() + "-wal", p.RAG() + "-shm", p.Projects()}
	for _, fl := range m.Files {
		if fl.Name == "config/services/searxng/settings.yml" {
			replace = append(replace, p.SearxSettings())
		}
	}
	var moved [][2]string // [from, to], to undo on failure
	undo := func() {
		for _, x := range rep.Restored {
			os.RemoveAll(x)
		}
		for i := len(moved) - 1; i >= 0; i-- {
			os.Rename(moved[i][1], moved[i][0])
		}
	}
	for _, x := range replace {
		if _, err := os.Lstat(x); err != nil {
			continue
		}
		if err := os.Rename(x, x+stamp); err != nil {
			undo()
			return rep, fmt.Errorf("setting %s aside: %w", x, err)
		}
		moved = append(moved, [2]string{x, x + stamp})
		rep.Aside = append(rep.Aside, x+stamp)
	}
	for _, fl := range m.Files {
		dst := p.target(fl.Name)
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			undo()
			return rep, err
		}
		if err := moveFile(filepath.Join(staging, filepath.FromSlash(fl.Name)), dst); err != nil {
			undo()
			return rep, fmt.Errorf("putting %s in place: %w", dst, err)
		}
		_ = os.Chmod(dst, 0o600)
		rep.Restored = append(rep.Restored, dst)
	}
	return rep, nil
}

// moveFile renames src to dst, copying when they're on different disks.
func moveFile(src, dst string) error {
	err := os.Rename(src, dst)
	var le *os.LinkError
	if err == nil || !errors.As(err, &le) || !errors.Is(le.Err, syscall.EXDEV) {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(dst)
		return err
	}
	if err := out.Sync(); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
