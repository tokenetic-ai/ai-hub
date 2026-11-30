// Package backup makes and restores one archive of everything a family
// can't get back: accounts and chats (chats.db), the settings and secrets,
// the Docs projects' files and, optionally, their search index. Models are
// not in it: they download again.
//
// The archive is a .tar.gz with two parts, because the chat database may
// live in another folder than the config (-chat-db):
//
//	config/config.yaml, config/secrets.json, config/services/searxng/settings.yml
//	data/chats.db, data/rag.db, data/project-files/...
//	manifest.json (last: what's in it, each file's size and SHA-256)
//
// The databases are copied with SQLite's VACUUM INTO while AI Hub keeps
// running, so nothing has to stop and the copy is consistent.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Format is the archive layout's version, in the manifest.
const Format = 1

// ManifestName is the manifest's name in the archive.
const ManifestName = "manifest.json"

// Paths says where this AI Hub keeps what a backup holds.
type Paths struct {
	Config string // config.yaml
	ChatDB string // chats.db (the -chat-db flag, or next to the config)
}

func (p Paths) configDir() string { return filepath.Dir(p.Config) }
func (p Paths) dataDir() string   { return filepath.Dir(p.ChatDB) }

// Secrets is secrets.json, next to the config.
func (p Paths) Secrets() string { return filepath.Join(p.configDir(), "secrets.json") }

// RAG is the Docs search index, next to chats.db.
func (p Paths) RAG() string { return filepath.Join(p.dataDir(), "rag.db") }

// Projects is the Docs projects' files, next to chats.db.
func (p Paths) Projects() string { return filepath.Join(p.dataDir(), "project-files") }

// SearxSettings is SearXNG's settings.yml, which the admin may have edited.
func (p Paths) SearxSettings() string {
	return filepath.Join(p.configDir(), "services", "searxng", "settings.yml")
}

// target is where an archive name lives on this machine; "" for a name a
// backup never holds.
func (p Paths) target(name string) string {
	switch name {
	case "config/config.yaml":
		return p.Config
	case "config/secrets.json":
		return p.Secrets()
	case "config/services/searxng/settings.yml":
		return p.SearxSettings()
	case "data/chats.db":
		return p.ChatDB
	case "data/rag.db":
		return p.RAG()
	}
	if rel, ok := strings.CutPrefix(name, "data/project-files/"); ok && validRel(rel) {
		return filepath.Join(p.Projects(), filepath.FromSlash(rel))
	}
	return ""
}

// validRel is a clean relative slash path inside its folder.
func validRel(rel string) bool {
	if rel == "" || strings.HasPrefix(rel, "/") || strings.Contains(rel, "\\") || strings.ContainsRune(rel, 0) {
		return false
	}
	if path.Clean(rel) != rel {
		return false
	}
	for _, part := range strings.Split(rel, "/") {
		if part == ".." || part == "." {
			return false
		}
	}
	return true
}

// Options are what a backup holds besides the essentials.
type Options struct {
	// DocsIndex adds rag.db. Without it, Docs rebuilds the index after a
	// restore, which re-reads every passage.
	DocsIndex bool
	// Version and Build say which AI Hub made it.
	Version string
	Build   any
	// ChatSchema and RAGSchema are the newest database versions this AI
	// Hub reads, for the manifest.
	ChatSchema, RAGSchema int
}

// File is one file in the archive.
type File struct {
	Name   string `json:"name"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
}

// Manifest is what an archive holds.
type Manifest struct {
	Format  int       `json:"format"`
	App     string    `json:"app"`
	Version string    `json:"version"`
	Build   any       `json:"build,omitempty"`
	Created time.Time `json:"created"`
	// ChatSchema is the backed-up chats.db's version (PRAGMA user_version):
	// an older AI Hub can't open a newer one.
	ChatSchema int `json:"chat_schema"`
	// RAGSchema is rag.db's, when it is in the archive.
	RAGSchema int    `json:"rag_schema,omitempty"`
	Files     []File `json:"files"`
	// NotIncluded says, in plain words, what a restore doesn't bring back.
	NotIncluded []string `json:"not_included"`
}

// NotIncluded is what no backup holds.
var NotIncluded = []string{
	"Models: they download again (Models page), or copy the Hugging Face cache folder yourself.",
	"Recorded voices for read aloud and image LoRAs: config.yaml names their files; copy those files yourself.",
	"Programs (llama-server, sd-server): config.yaml names them; a new machine needs its own.",
}

// ErrNoChats means there is no chats.db to back up.
var ErrNoChats = errors.New("there is no chat database to back up")

// Create writes a backup of p to w (gzip-compressed tar) and returns its
// manifest. It works while AI Hub runs. Snapshots of the databases are made
// in a temporary folder next to chats.db and removed afterwards.
func Create(ctx context.Context, w io.Writer, p Paths, opt Options) (Manifest, error) {
	m := Manifest{Format: Format, App: "ai-hub", Version: opt.Version, Build: opt.Build, Created: time.Now().UTC(), NotIncluded: NotIncluded}
	if _, err := os.Stat(p.ChatDB); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return m, ErrNoChats
		}
		return m, err
	}
	if err := checkSpace(p, opt.DocsIndex); err != nil {
		return m, err
	}
	tmp, err := os.MkdirTemp(p.dataDir(), ".backup-")
	if err != nil {
		return m, fmt.Errorf("making a folder for the database copies: %w", err)
	}
	defer os.RemoveAll(tmp)

	chats := filepath.Join(tmp, "chats.db")
	if m.ChatSchema, err = Snapshot(ctx, p.ChatDB, chats); err != nil {
		return m, fmt.Errorf("copying chats.db: %w", err)
	}
	var ragCopy string
	if opt.DocsIndex {
		if _, err := os.Stat(p.RAG()); err == nil {
			ragCopy = filepath.Join(tmp, "rag.db")
			if m.RAGSchema, err = Snapshot(ctx, p.RAG(), ragCopy); err != nil {
				return m, fmt.Errorf("copying rag.db: %w", err)
			}
		}
	}

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	add := func(name, src string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		f, err := addFile(tw, name, src)
		if err != nil {
			return err
		}
		m.Files = append(m.Files, f)
		return nil
	}
	optional := func(name, src string) error {
		if fi, err := os.Lstat(src); err != nil || !fi.Mode().IsRegular() {
			return nil // not set up here
		}
		return add(name, src)
	}
	for _, step := range []func() error{
		func() error { return add("config/config.yaml", p.Config) },
		func() error { return optional("config/secrets.json", p.Secrets()) },
		func() error { return optional("config/services/searxng/settings.yml", p.SearxSettings()) },
		func() error { return add("data/chats.db", chats) },
		func() error {
			if ragCopy == "" {
				return nil
			}
			return add("data/rag.db", ragCopy)
		},
		func() error { return addTree(tw, &m, p.Projects(), "data/project-files", ctx) },
	} {
		if err := step(); err != nil {
			return m, err
		}
	}
	mb, _ := json.MarshalIndent(m, "", "  ")
	if err := tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(mb)), ModTime: m.Created, Typeflag: tar.TypeReg}); err != nil {
		return m, err
	}
	if _, err := tw.Write(mb); err != nil {
		return m, err
	}
	if err := tw.Close(); err != nil {
		return m, err
	}
	return m, gz.Close()
}

// WriteFile makes a backup at dest: written to dest.partial (only its owner
// can read it: it holds the passwords file and API keys), then renamed, so
// a half-written backup never looks like a whole one.
func WriteFile(ctx context.Context, dest string, p Paths, opt Options) (Manifest, error) {
	part := dest + ".partial"
	f, err := os.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return Manifest{}, err
	}
	m, err := Create(ctx, f, p, opt)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(part, dest)
	}
	if err != nil {
		os.Remove(part)
		return m, err
	}
	return m, nil
}

// Snapshot copies the SQLite database at src to dst with VACUUM INTO, which
// reads one consistent state while others keep writing, and returns its
// version (PRAGMA user_version). It opens src on its own connection and
// never migrates it.
func Snapshot(ctx context.Context, src, dst string) (int, error) {
	q := url.Values{}
	q.Add("_pragma", "busy_timeout(10000)")
	db, err := sql.Open("sqlite", "file:"+src+"?"+q.Encode())
	if err != nil {
		return 0, err
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, `VACUUM INTO ?`, dst); err != nil {
		return 0, err
	}
	_ = os.Chmod(dst, 0o600)
	return userVersion(ctx, dst)
}

// userVersion is a database file's PRAGMA user_version.
func userVersion(ctx context.Context, p string) (int, error) {
	db, err := sql.Open("sqlite", "file:"+p+"?mode=ro")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	var v int
	err = db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&v)
	return v, err
}

// addFile copies src into the archive as name, summing it on the way.
func addFile(tw *tar.Writer, name, src string) (File, error) {
	f, err := os.Open(src)
	if err != nil {
		return File{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return File{}, err
	}
	if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: fi.Size(), ModTime: fi.ModTime(), Typeflag: tar.TypeReg}); err != nil {
		return File{}, err
	}
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tw, h), io.LimitReader(f, fi.Size()))
	if err != nil {
		return File{}, err
	}
	if n != fi.Size() {
		return File{}, fmt.Errorf("%s changed while it was being backed up", src)
	}
	return File{Name: name, Size: n, SHA256: hex.EncodeToString(h.Sum(nil))}, nil
}

// addTree adds the regular files under dir (links and anything else are
// left out), as prefix/<relative path>.
func addTree(tw *tar.Writer, m *Manifest, dir, prefix string, ctx context.Context) error {
	if _, err := os.Stat(dir); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		if !validRel(rel) {
			return nil
		}
		f, err := addFile(tw, prefix+"/"+rel, p)
		if err != nil {
			return err
		}
		m.Files = append(m.Files, f)
		return nil
	})
}

// checkSpace refuses a backup the disk can't hold: the database copies go
// next to chats.db first.
func checkSpace(p Paths, docsIndex bool) error {
	need := sizeOf(p.ChatDB) + sizeOf(p.ChatDB+"-wal")
	if docsIndex {
		need += sizeOf(p.RAG()) + sizeOf(p.RAG()+"-wal")
	}
	free, ok := freeBytes(p.dataDir())
	if ok && free < need+64<<20 {
		return fmt.Errorf("not enough free disk space next to chats.db for the database copies: %d MB free, about %d MB needed", free>>20, (need+64<<20)>>20)
	}
	return nil
}

func sizeOf(p string) int64 {
	if fi, err := os.Stat(p); err == nil {
		return fi.Size()
	}
	return 0
}
