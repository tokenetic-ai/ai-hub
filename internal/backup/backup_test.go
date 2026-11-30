package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/store"
)

// home is an AI Hub's files: config, secrets, chats.db (a real one),
// rag.db, a project's file and SearXNG's settings.
func home(t *testing.T, root string) Paths {
	t.Helper()
	p := Paths{Config: filepath.Join(root, "etc", "config.yaml"), ChatDB: filepath.Join(root, "var", "chats.db")}
	write := func(path, body string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(p.Config, "manager_port: 8080\n")
	write(p.Secrets(), `{"SEARXNG_SECRET":"s3cret"}`)
	write(p.SearxSettings(), "use_default_settings: true\n")
	write(filepath.Join(p.Projects(), "p1", "notes.txt"), "the family's notes")
	s, err := store.OpenChatDB(p.ChatDB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Db.Exec(`INSERT INTO folders (id, name, created_at, updated_at) VALUES ('f1', 'Recipes', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	s.Db.Close()
	rag, err := sql.Open("sqlite", "file:"+p.RAG()+"?_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	rag.Exec(`CREATE TABLE chunks (id INTEGER PRIMARY KEY, text TEXT)`)
	rag.Exec(`INSERT INTO chunks (text) VALUES ('a passage')`)
	rag.Exec(`PRAGMA user_version = 4`)
	rag.Close()
	return p
}

func opts() Options {
	return Options{DocsIndex: true, Version: "v0.2.0", ChatSchema: store.ChatSchemaVersion, RAGSchema: 4}
}

func TestBackupAndRestoreRoundTrip(t *testing.T) {
	a := home(t, t.TempDir())
	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	m, err := WriteFile(context.Background(), archive, a, opts())
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(archive); fi.Mode().Perm() != 0o600 {
		t.Errorf("the backup is %v: it holds the passwords file, so only its owner may read it", fi.Mode().Perm())
	}
	if _, err := os.Stat(archive + ".partial"); !os.IsNotExist(err) {
		t.Error("the .partial file was left behind")
	}
	if m.ChatSchema != store.ChatSchemaVersion || m.RAGSchema != 4 || m.Version != "v0.2.0" || len(m.NotIncluded) == 0 {
		t.Errorf("manifest: %+v", m)
	}
	names := map[string]bool{}
	for _, f := range m.Files {
		names[f.Name] = true
		if len(f.SHA256) != 64 {
			t.Errorf("%s: sha256 %q", f.Name, f.SHA256)
		}
	}
	for _, want := range []string{"config/config.yaml", "config/secrets.json", "config/services/searxng/settings.yml", "data/chats.db", "data/rag.db", "data/project-files/p1/notes.txt"} {
		if !names[want] {
			t.Errorf("the backup lacks %s: %v", want, names)
		}
	}

	// A new machine: nothing there yet.
	b := Paths{Config: filepath.Join(t.TempDir(), "conf", "config.yaml"), ChatDB: filepath.Join(t.TempDir(), "data", "chats.db")}
	if _, err := Check(archive, b, store.ChatSchemaVersion); err != nil {
		t.Fatalf("check: %v", err)
	}
	if _, err := os.Stat(b.ChatDB); !os.IsNotExist(err) {
		t.Fatal("the check changed something")
	}
	rep, err := Restore(archive, b, store.ChatSchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Restored) != 6 || len(rep.Aside) != 0 {
		t.Errorf("report: %+v", rep)
	}
	for _, c := range [][2]string{{b.Config, "manager_port: 8080\n"}, {b.Secrets(), `{"SEARXNG_SECRET":"s3cret"}`}, {filepath.Join(b.Projects(), "p1", "notes.txt"), "the family's notes"}} {
		if got, _ := os.ReadFile(c[0]); string(got) != c[1] {
			t.Errorf("%s = %q", c[0], got)
		}
	}
	s, err := store.OpenChatDB(b.ChatDB)
	if err != nil {
		t.Fatal(err)
	}
	var name string
	if err := s.Db.QueryRow(`SELECT name FROM folders WHERE id = 'f1'`).Scan(&name); err != nil || name != "Recipes" {
		t.Errorf("restored chats: %q %v", name, err)
	}
	s.Db.Close()
	for _, x := range []string{b.ChatDB, b.Secrets(), b.Config} {
		if fi, _ := os.Stat(x); fi.Mode().Perm() != 0o600 {
			t.Errorf("%s is %v, want 600", x, fi.Mode().Perm())
		}
	}
}

// TestBackupWhileWriting: a backup taken while AI Hub writes is a
// database that opens and is whole.
func TestBackupWhileWriting(t *testing.T) {
	p := home(t, t.TempDir())
	s, err := store.OpenChatDB(p.ChatDB)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Db.Close()
	var stop atomic.Bool
	var wg sync.WaitGroup
	var n atomic.Int64
	for w := range 3 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; !stop.Load(); i++ {
				if _, err := s.Db.Exec(`INSERT INTO folders (id, name, created_at, updated_at) VALUES (?, 'x', 1, 1)`, fmt.Sprintf("w%d-%d", w, i)); err == nil {
					n.Add(1)
				}
			}
		}()
	}
	time.Sleep(50 * time.Millisecond)
	dir := t.TempDir()
	archive := filepath.Join(dir, "b.tar.gz")
	_, err = WriteFile(context.Background(), archive, p, opts())
	stop.Store(true)
	wg.Wait()
	if err != nil {
		t.Fatal(err)
	}
	if n.Load() == 0 {
		t.Fatal("nothing was written meanwhile")
	}
	out := t.TempDir()
	f, _ := os.Open(archive)
	defer f.Close()
	if _, err := Unpack(f, out, p); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", "file:"+filepath.Join(out, "data", "chats.db")+"?mode=ro")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var ok string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&ok); err != nil || ok != "ok" {
		t.Errorf("integrity_check: %q %v", ok, err)
	}
	var rows int
	db.QueryRow(`SELECT count(*) FROM folders`).Scan(&rows)
	if rows < 1 {
		t.Error("the copy lost the folders")
	}
}

// TestBackupNeverMigrates: backing up an older chats.db leaves it as it was
// (a newer AI Hub's -backup must not upgrade the live file).
func TestBackupNeverMigrates(t *testing.T) {
	root := t.TempDir()
	p := Paths{Config: filepath.Join(root, "config.yaml"), ChatDB: filepath.Join(root, "chats.db")}
	os.WriteFile(p.Config, []byte("x: 1\n"), 0o600)
	db, _ := sql.Open("sqlite", "file:"+p.ChatDB)
	db.Exec(`CREATE TABLE t (x)`)
	db.Exec(`PRAGMA user_version = 5`)
	db.Close()
	var buf bytes.Buffer
	m, err := Create(context.Background(), &buf, p, opts())
	if err != nil {
		t.Fatal(err)
	}
	if m.ChatSchema != 5 {
		t.Errorf("manifest schema %d, want 5", m.ChatSchema)
	}
	if v, _ := userVersion(context.Background(), p.ChatDB); v != 5 {
		t.Errorf("the live file is now v%d", v)
	}
}

func TestBackupOptions(t *testing.T) {
	p := home(t, t.TempDir())
	os.RemoveAll(p.Projects())
	o := opts()
	o.DocsIndex = false
	var buf bytes.Buffer
	m, err := Create(context.Background(), &buf, p, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range m.Files {
		if f.Name == "data/rag.db" || strings.HasPrefix(f.Name, "data/project-files/") {
			t.Errorf("%s is in the backup", f.Name)
		}
	}
	q := Paths{Config: filepath.Join(t.TempDir(), "c.yaml"), ChatDB: filepath.Join(t.TempDir(), "none.db")}
	if _, err := Create(context.Background(), &buf, q, o); err != ErrNoChats {
		t.Errorf("no chats.db: %v", err)
	}
}

// TestRestoreSetsAside: the current files are renamed, never deleted, and
// the old database's -wal goes with it.
func TestRestoreSetsAside(t *testing.T) {
	a := home(t, t.TempDir())
	archive := filepath.Join(t.TempDir(), "b.tar.gz")
	if _, err := WriteFile(context.Background(), archive, a, opts()); err != nil {
		t.Fatal(err)
	}
	b := home(t, t.TempDir())
	os.WriteFile(b.Config, []byte("manager_port: 9999\n"), 0o600)
	os.WriteFile(b.ChatDB+"-wal", []byte("old wal"), 0o600)
	rep, err := Restore(archive, b, store.ChatSchemaVersion)
	if err != nil {
		t.Fatal(err)
	}
	aside := strings.Join(rep.Aside, "\n")
	for _, want := range []string{"config.yaml.before-restore-", "chats.db.before-restore-", "chats.db-wal.before-restore-", "rag.db.before-restore-", "project-files.before-restore-", "secrets.json.before-restore-"} {
		if !strings.Contains(aside, want) {
			t.Errorf("not set aside: %s\n%s", want, aside)
		}
	}
	for _, x := range rep.Aside {
		if _, err := os.Stat(x); err != nil {
			t.Errorf("%s: %v", x, err)
		}
	}
	if _, err := os.Stat(b.ChatDB + "-wal"); err == nil {
		if got, _ := os.ReadFile(b.ChatDB + "-wal"); string(got) == "old wal" {
			t.Error("the old -wal is still next to the restored database")
		}
	}
	if got, _ := os.ReadFile(b.Config); string(got) != "manager_port: 8080\n" {
		t.Errorf("config = %q", got)
	}
}

// archiveOf makes a .tar.gz of entries; a manifest is added for them unless
// noManifest, listing what files says (default: the entries themselves).
type entry struct {
	name, body string
	typ        byte
}

func archiveOf(t *testing.T, entries []entry, manifest *Manifest) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	var files []File
	for _, e := range entries {
		typ := e.typ
		if typ == 0 {
			typ = tar.TypeReg
		}
		h := &tar.Header{Name: e.name, Mode: 0o600, Size: int64(len(e.body)), Typeflag: typ}
		if typ == tar.TypeSymlink {
			h.Size, h.Linkname = 0, "/etc/passwd"
		}
		tw.WriteHeader(h)
		if typ == tar.TypeReg {
			tw.Write([]byte(e.body))
			sum := sha256.Sum256([]byte(e.body))
			files = append(files, File{Name: e.name, Size: int64(len(e.body)), SHA256: hex.EncodeToString(sum[:])})
		}
	}
	if manifest != nil {
		m := *manifest
		if m.Files == nil {
			m.Files = files
		}
		b, _ := json.Marshal(m)
		tw.WriteHeader(&tar.Header{Name: ManifestName, Mode: 0o600, Size: int64(len(b)), Typeflag: tar.TypeReg})
		tw.Write(b)
	}
	tw.Close()
	gz.Close()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	os.WriteFile(p, buf.Bytes(), 0o600)
	return p
}

func TestRestoreRefuses(t *testing.T) {
	base := []entry{{name: "config/config.yaml", body: "x: 1\n"}, {name: "data/chats.db", body: "not really a db"}}
	good := &Manifest{Format: Format, App: "ai-hub", Version: "v0.2.0", ChatSchema: store.ChatSchemaVersion}
	newer := &Manifest{Format: Format, App: "ai-hub", Version: "v9.0.0", ChatSchema: store.ChatSchemaVersion + 1}
	tampered := &Manifest{Format: Format, App: "ai-hub", ChatSchema: 1, Files: []File{{Name: "config/config.yaml", Size: 5, SHA256: strings.Repeat("0", 64)}, {Name: "data/chats.db", Size: 15, SHA256: strings.Repeat("0", 64)}}}
	for name, c := range map[string]struct {
		entries []entry
		m       *Manifest
		want    string
	}{
		"parent dir":     {append(base, entry{name: "data/project-files/../../../evil", body: "x"}), good, "never has"},
		"absolute":       {append(base, entry{name: "/etc/cron.d/evil", body: "x"}), good, "never has"},
		"symlink":        {append(base, entry{name: "data/project-files/p/link", typ: tar.TypeSymlink}), good, "isn't a plain file"},
		"unknown name":   {append(base, entry{name: "data/other.db", body: "x"}), good, "never has"},
		"twice":          {append(base, entry{name: "config/config.yaml", body: "y"}), good, "twice"},
		"no manifest":    {base, nil, "no manifest"},
		"changed file":   {base, tampered, "doesn't match"},
		"newer database": {base, newer, "newer than this AI Hub reads"},
		"not ai-hub":     {base, &Manifest{Format: Format, App: "other"}, "isn't an AI Hub backup"},
		"newer format":   {base, &Manifest{Format: Format + 1, App: "ai-hub", Version: "v9"}, "newer AI Hub"},
	} {
		archive := archiveOf(t, c.entries, c.m)
		b := home(t, t.TempDir())
		before, _ := os.ReadFile(b.Config)
		_, err := Restore(archive, b, store.ChatSchemaVersion)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", name, err, c.want)
		}
		if after, _ := os.ReadFile(b.Config); !bytes.Equal(before, after) {
			t.Errorf("%s: a refused restore changed config.yaml", name)
		}
		if _, err := os.Stat(filepath.Join(filepath.Dir(filepath.Dir(b.Config)), "evil")); err == nil {
			t.Errorf("%s: wrote outside the folders", name)
		}
	}
	// A file that isn't a .tar.gz.
	junk := filepath.Join(t.TempDir(), "junk")
	os.WriteFile(junk, []byte("hello"), 0o600)
	if _, err := Check(junk, home(t, t.TempDir()), store.ChatSchemaVersion); err == nil || !strings.Contains(err.Error(), "isn't an AI Hub backup") {
		t.Errorf("junk: %v", err)
	}
}
