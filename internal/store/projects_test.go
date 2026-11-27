package store

import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/config"
)

func TestChatStoreMigratesSchemaV14(t *testing.T) {
	for _, half := range []bool{false, true} {
		t.Run(fmt.Sprintf("a column already added %v", half), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chats.db")
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			qs := []string{v14Schema(t), `PRAGMA user_version = 14`,
				`INSERT INTO projects (id, user_id, name, created_at, updated_at) VALUES ('p10000000000000001', 'u1', 'Old', 1, 1)`,
				`INSERT INTO project_docs (id, project_id, name, size, sha256, status, created_at, updated_at) VALUES ('d10000000000000001', 'p10000000000000001', 'a.md', 3, '` + strings.Repeat("a", 64) + `', 'ready', 1, 1)`}
			if half {
				qs = append(qs, `ALTER TABLE projects ADD COLUMN strict INTEGER NOT NULL DEFAULT 0`)
			}
			for _, q := range qs {
				if _, err := db.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			db.Close()
			s, err := OpenChatStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var v int
			s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
			if v != ChatSchemaVersion || v < 15 {
				t.Errorf("user_version = %d", v)
			}
			p, err := s.GetProject("p10000000000000001")
			if err != nil || !p.Summaries || p.Strict {
				t.Fatalf("old project: %+v %v", p, err)
			}
			d, err := s.GetDoc("d10000000000000001")
			if err != nil || d.Summary != "" || d.Questions != nil || d.SummaryAt != 0 {
				t.Fatalf("old source: %+v %v", d, err)
			}
			if docs, err := s.DocsToSummarize(10, 0); err != nil || len(docs) != 1 {
				t.Fatalf("to summarize: %+v %v", docs, err)
			}
			if err := s.SetDocSummary(d.ID, d.TextSize, "About a.", []string{"What is a?"}, "c"); err != nil {
				t.Fatal(err)
			}
			if d, _ = s.GetDoc(d.ID); d.Summary != "About a." || len(d.Questions) != 1 || d.SummaryBy != "c" || d.SummaryAt == 0 {
				t.Errorf("summary: %+v", d)
			}
			on := true
			if p, err = s.UpdateProject(p.ID, ProjectPatch{Strict: &on}); err != nil || !p.Strict {
				t.Errorf("strict: %+v %v", p, err)
			}
		})
	}
}

// v12Schema is chatSchema as it was at v12: no chats.project_id, no projects.
func v12Schema(t *testing.T) string {
	t.Helper()
	cut := "'',  -- the folder it's in (v9); '' for none\n" + v13ChatsLine
	v13 := v13Schema(t)
	if !strings.Contains(v13, cut) {
		t.Fatalf("schema no longer has %q", cut)
	}
	s := strings.Replace(v13, cut, "''   -- the folder it's in (v9); '' for none\n", 1)
	i := strings.Index(s, "-- Docs projects (v13)")
	if i < 0 {
		t.Fatal("schema has no projects section")
	}
	return s[:i]
}

func TestChatStoreMigratesSchemaV12(t *testing.T) {
	for _, half := range []bool{false, true} {
		t.Run(fmt.Sprintf("column already added %v", half), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "chats.db")
			db, err := sql.Open("sqlite", "file:"+path)
			if err != nil {
				t.Fatal(err)
			}
			qs := []string{v12Schema(t), `PRAGMA user_version = 12`, `INSERT INTO chats (id, title, created_at, updated_at, user_id) VALUES ('c1', 'old', 1, 1, 'u1')`}
			if half {
				qs = append(qs, `ALTER TABLE chats ADD COLUMN project_id TEXT NOT NULL DEFAULT ''`)
			}
			for _, q := range qs {
				if _, err := db.Exec(q); err != nil {
					t.Fatalf("%s: %v", q, err)
				}
			}
			db.Close()
			s, err := OpenChatStore(path)
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			var v int
			s.Db.QueryRow(`PRAGMA user_version`).Scan(&v)
			if v != ChatSchemaVersion || ChatSchemaVersion < 13 {
				t.Errorf("user_version = %d, chatSchemaVersion = %d", v, ChatSchemaVersion)
			}
			if c, err := s.GetChat("c1"); err != nil || c.ProjectID != "" {
				t.Fatalf("old chat: %+v %v", c, err)
			}
			p, err := s.CreateProject("u1", "Research")
			if err != nil {
				t.Fatal(err)
			}
			c, err := s.CreateChatIn("u1", "", "m", nil, "", p.ID)
			if err != nil || c.ProjectID != p.ID {
				t.Fatalf("project chat: %+v %v", c, err)
			}
			if l, _ := s.ListProjects("u1"); len(l) != 1 || l[0].Chats != 1 {
				t.Errorf("projects: %+v", l)
			}
		})
	}
}

func TestProjectStore(t *testing.T) {
	s, _ := newTestStore(t)
	p, err := s.CreateProject("u1", "  Climate  ")
	if err != nil || p.Name != "Climate" {
		t.Fatalf("create: %+v %v", p, err)
	}
	if _, err := s.CreateProject("u1", "climate"); !errors.Is(err, ErrProjectNameTaken) {
		t.Errorf("same name, other case: %v", err)
	}
	if _, err := s.CreateProject("u2", "Climate"); err != nil {
		t.Errorf("another account may use the name: %v", err)
	}
	for _, bad := range []string{"", strings.Repeat("x", maxProjectNameLen+1), "a\nb"} {
		if _, err := s.CreateProject("u1", bad); err == nil {
			t.Errorf("name %q accepted", bad)
		}
	}
	instr := "Answer as an economist."
	if p, err = s.UpdateProject(p.ID, ProjectPatch{Instructions: &instr}); err != nil || p.Instructions != instr {
		t.Fatalf("instructions: %+v %v", p, err)
	}
	if owner, _ := s.ProjectOwner(p.ID); owner != "u1" {
		t.Errorf("owner %q", owner)
	}

	q := config.DocQuota{ProjectBytes: 1000, UserBytes: 1500}
	add := func(project, sha string, size int64) (ProjectDoc, error) {
		return s.AddDoc(ProjectDoc{ProjectID: project, Name: sha + ".txt", Size: size, SHA256: strings.Repeat(sha, 64)[:64], Checked: true, Status: DocReady}, q)
	}
	a, err := add(p.ID, "a", 600)
	if err != nil {
		t.Fatal(err)
	}
	var dup ErrDuplicate
	if _, err := add(p.ID, "a", 600); !errors.As(err, &dup) || dup.name != "a.txt" {
		t.Errorf("same file twice: %v", err)
	}
	var over ErrQuota
	if _, err := add(p.ID, "b", 500); !errors.As(err, &over) {
		t.Errorf("project over its quota: %v", err)
	}
	p2, _ := s.CreateProject("u1", "Other")
	if _, err := add(p2.ID, "c", 800); err != nil {
		t.Fatal(err)
	}
	if _, err := add(p2.ID, "d", 200); !errors.As(err, &over) || !strings.Contains(err.Error(), "your projects") {
		t.Errorf("account over its quota: %v", err)
	}
	if _, err := add(p2.ID, "a", 100); err != nil {
		t.Errorf("the same file may be in another project: %v", err)
	}
	if n, err := s.CheckDocs(p.ID, nil, false); err != nil || n != 1 {
		t.Errorf("uncheck all: %d %v", n, err)
	}
	if d, _ := s.GetDoc(a.ID); d.Checked {
		t.Error("still checked")
	}
	name := "  renamed.md "
	if d, err := s.UpdateDoc(a.ID, DocPatch{Name: &name}); err != nil || d.Name != "renamed.md" {
		t.Errorf("rename: %+v %v", d, err)
	}
	list, _ := s.ListProjects("u1")
	if len(list) != 2 || list[0].ID != p2.ID || list[0].Sources != 2 || list[0].Bytes != 900 || list[1].Checked != 0 {
		t.Errorf("list: %+v", list)
	}

	c1, _ := s.CreateChatIn("u1", "", "m", nil, "", p.ID)
	c2, _ := s.CreateChatIn("u1", "", "m", nil, "", p.ID)
	if _, err := s.CreateChatIn("u2", "", "m", nil, "", p.ID); !errors.Is(err, ErrProjectNotFound) {
		t.Errorf("someone else's project: %v", err)
	}
	if _, err := s.CreateChatIn("u1", "", "m", nil, "f1", p.ID); !errors.Is(err, ErrProjectChatFolder) {
		t.Errorf("project and folder: %v", err)
	}
	f, _ := s.CreateFolder("u1", "Work")
	fid := f.ID
	if _, err := s.UpdateChat(c1.ID, ChatPatch{FolderID: &fid}); !errors.Is(err, ErrProjectChatFolder) {
		t.Errorf("a project chat into a folder: %v", err)
	}
	if chats, _ := s.ProjectChats(p.ID); len(chats) != 2 {
		t.Errorf("project chats: %+v", chats)
	}
	files, n, err := s.DeleteProject(p.ID, false)
	if err != nil || n != 2 || len(files) != 1 {
		t.Fatalf("delete, keeping chats: %v %d %v", files, n, err)
	}
	if c, _ := s.GetChat(c2.ID); c.ProjectID != "" {
		t.Errorf("kept chat still in the project: %+v", c)
	}
	if _, err := s.GetDoc(a.ID); !errors.Is(err, ErrDocNotFound) {
		t.Errorf("source outlived its project: %v", err)
	}
	c3, _ := s.CreateChatIn("u1", "", "m", nil, "", p2.ID)
	if _, n, err := s.DeleteProject(p2.ID, true); err != nil || n != 1 {
		t.Fatalf("delete with chats: %d %v", n, err)
	}
	if _, err := s.GetChat(c3.ID); !errors.Is(err, ErrChatNotFound) {
		t.Errorf("chat outlived its project: %v", err)
	}
}
