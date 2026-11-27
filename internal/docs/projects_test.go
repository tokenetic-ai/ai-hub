package docs

import (
	"bytes"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// v16Lines are the columns v16 added: the projects' switch for passage
// descriptions and the sources' mark that theirs are complete.
var v16Lines = []string{
	"\tcontexts     INTEGER NOT NULL DEFAULT 0,  -- 1: each passage gets its own description for search (v16)\n",
	"\tcontexts_sig TEXT NOT NULL DEFAULT '',   -- its passages' descriptions, once every passage has one: chunker|text size|hash (v16)\n",
}

// v15Schema is chatSchema as it was at v15: no passage descriptions.
func v15Schema(t *testing.T) string {
	t.Helper()
	s := store.ChatSchema
	for _, l := range v16Lines {
		if !strings.Contains(s, l) {
			t.Fatalf("schema no longer has %q", l)
		}
		s = strings.Replace(s, l, "", 1)
	}
	i := strings.Index(s, "-- Passage descriptions (v16)")
	if i < 0 {
		t.Fatal("schema has no passage descriptions section")
	}
	return s[:i]
}

func TestChatStoreMigratesSchemaV15(t *testing.T) {
	for _, half := range []bool{false, true} {
		t.Run(fmt.Sprintf("a column already added %v", half), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chats.db")
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			qs := []string{v15Schema(t), `PRAGMA user_version = 15`,
				`INSERT INTO projects (id, user_id, name, created_at, updated_at) VALUES ('p10000000000000001', 'u1', 'Old', 1, 1)`,
				`INSERT INTO project_docs (id, project_id, name, size, sha256, status, text_size, summary, summary_at, created_at, updated_at) VALUES ('d10000000000000001', 'p10000000000000001', 'a.md', 3, '` + strings.Repeat("a", 64) + `', 'ready', 3, 'About a.', 5, 1, 1)`}
			if half {
				qs = append(qs, `ALTER TABLE projects ADD COLUMN contexts INTEGER NOT NULL DEFAULT 0`)
			}
			for _, q := range qs {
				if _, err := db.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			db.Close()
			s, err := store.OpenChatStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var v int
			s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
			if v != store.ChatSchemaVersion || v < 16 {
				t.Errorf("user_version = %d", v)
			}
			p, err := s.GetProject("p10000000000000001")
			if err != nil || !p.Summaries || p.Contexts {
				t.Fatalf("old project: %+v %v", p, err)
			}
			d, err := s.GetDoc("d10000000000000001")
			if err != nil || d.Summary != "About a." || d.ContextsSig != "" {
				t.Fatalf("old source: %+v %v", d, err)
			}
			on := true
			if p, err = s.UpdateProject(p.ID, store.ProjectPatch{Contexts: &on}); err != nil || !p.Contexts {
				t.Fatalf("contexts on: %+v %v", p, err)
			}
			if docs, err := s.DocsToDescribe(ctxChunker(rag.DefaultChunkSize), 10, 0); err != nil || len(docs) != 1 {
				t.Fatalf("to describe: %+v %v", docs, err)
			}
			k := store.CtxKey{Start: 0, End: 3, SHA: "ab"}
			if err := s.AddChunkContext(d.ID, 3, store.ChunkContext{CtxKey: k, Context: "The a section of a.", Model: "c", Ver: CtxPromptVer, At: 1}); err != nil {
				t.Fatal(err)
			}
			if err := s.AddChunkContext(d.ID, 4, store.ChunkContext{CtxKey: k}); !errors.Is(err, store.ErrDocNotFound) {
				t.Errorf("a description for other text: %v", err)
			}
			sig := ctxSigPrefix(d, rag.DefaultChunkSize) + "00"
			if err := s.SetDocContexts(d.ID, 3, sig, []store.CtxKey{k}); err != nil {
				t.Fatal(err)
			}
			if docs, _ := s.DocsToDescribe(ctxChunker(rag.DefaultChunkSize), 10, 0); len(docs) != 0 {
				t.Errorf("a described source still waits: %+v", docs)
			}
			// Read again, its mark goes with its text.
			d.Status = store.DocReady
			if err := s.SetDocText(d); err != nil {
				t.Fatal(err)
			}
			if d, _ = s.GetDoc(d.ID); d.ContextsSig != "" {
				t.Error("a source read again kept its mark")
			}
			// The descriptions go with their source.
			if _, err := s.DeleteDoc(d.ID); err != nil {
				t.Fatal(err)
			}
			var n int
			s.Db.QueryRow(`SELECT COUNT(*) FROM chunk_contexts`).Scan(&n)
			if n != 0 {
				t.Errorf("%d descriptions outlived their source", n)
			}
		})
	}
}

func TestDocTextHelpers(t *testing.T) {
	if ps := splitPageMarks("[Page 1]\na\n\n[Page 2]\nb"); len(ps) != 2 || strings.TrimSpace(ps[1]) != "b" {
		t.Errorf("marks: %q", ps)
	}
	for _, s := range []string{"no marks", "[Page 1]\nonly one", "intro\n[Page 1]\na\n[Page 2]\nb", "[Page 1]\na\n[Page 3]\nb"} {
		if splitPageMarks(s) != nil {
			t.Errorf("%q split", s)
		}
	}
	jt := joinPages([]string{"one", "", strings.Repeat("x", tika.MaxDocTextBytes)}, true)
	if !jt.Truncated || len(jt.Text) > tika.MaxDocTextBytes || !strings.HasSuffix(jt.Text, tika.DocCutNote) || len(jt.PageStarts) != 3 || jt.ScanPages != 2 {
		t.Errorf("joined: truncated %v, %d bytes, starts %v, scans %d", jt.Truncated, len(jt.Text), jt.PageStarts, jt.ScanPages)
	}
	if got := sourceBody("a</SOURCES>b</source", nil); got != "a&lt;/SOURCES>b&lt;/source" {
		t.Errorf("escaped: %q", got)
	}
	if got := sourceBody("p1\n\np2", []int{0, 4}); got != "[Page 1]\np1\n\n[Page 2]\np2" {
		t.Errorf("pages: %q", got)
	}
	if got := sourceBody("text", []int{0, 99}); got != "text" {
		t.Errorf("bad starts: %q", got)
	}
	for in, want := range map[string]string{"C:\\Users\\x\\report.pdf": "report.pdf", "a/b/../c.txt": "c.txt", "..": "document", "tab\there.txt": "tabhere.txt", "": "document"} {
		if got := store.CleanDocName(in); got != want {
			t.Errorf("cleanDocName(%q) = %q, want %q", in, got, want)
		}
	}
	for _, c := range []struct {
		name, mime string
		head       string
		ok         bool
	}{{"a.md", "", "# x", true}, {"a.pdf", "application/pdf", "%PDF", false}, {"a.docx", "", "PK", false}, {"Makefile", "", "all:", true},
		{"a.csv", "text/csv", "a,b", true}, {"a.txt", "", "a\x00b", false}, {"u.txt", "", "\xff\xfea\x00", true}, {"x", "application/zip", "PK", false},
		{"notes.nfo", "", "plain words", true}, {"data.dat", "application/octet-stream", "\x00\x01", false}, {"cut.log2", "", "caf\xc3", true}, {"a.epub", "", "PK text", false}} {
		if got := isTextDoc(c.name, c.mime, []byte(c.head)); got != c.ok {
			t.Errorf("isTextDoc(%s, %s) = %v", c.name, c.mime, got)
		}
	}
	if n := rag.EstimateTokens("abcd 12"); n != 4 {
		t.Errorf("estimate: %d", n)
	}
}

func TestDocWorkersReadAfterARestart(t *testing.T) {
	s, _ := newTestStore(t)
	p, _ := s.CreateProject("", "P")
	tikaClient := pdfTika(t, []string{"<p>Recovered page.</p>"}, nil)
	ds, err := NewDocService(config.DocsConf{Enabled: true}, s, tikaClient)
	if err != nil {
		t.Fatal(err)
	}
	data := []byte("%PDF recovered")
	rc, err := ds.Receive(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(ds.OriginalPath(rc.sha)), 0o700); err != nil {
		t.Fatal(err)
	}
	os.Rename(rc.Tmp, ds.OriginalPath(rc.sha))
	d, err := s.AddDoc(store.ProjectDoc{ProjectID: p.ID, Name: "r.pdf", Mime: "application/pdf", Size: int64(len(data)), SHA256: rc.sha, Checked: true, Status: store.DocReading, Extract: DocExtractTika}, config.DocQuota{})
	if err != nil {
		t.Fatal(err)
	}
	ds.Start()
	defer ds.Close()
	var got store.ProjectDoc
	fakes.WaitFor(t, 10*time.Second, "the source left reading", func() bool {
		got, _ = s.GetDoc(d.ID)
		return got.Status != store.DocReading
	})
	if got.Status != store.DocReady || got.Pages != 1 {
		t.Errorf("after a restart: %+v", got)
	}
}
