package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// Docs projects in chats.db (schema v13): a project is a name, instructions,
// sources (project_docs) and chats (chats.project_id), private to its owner
// like chats and folders. The files are docs.go's.

const (
	maxProjects        = 200
	maxProjectNameLen  = 80
	MaxProjectSources  = 2000
	maxDocNameLen      = 200
	maxProjectInstrLen = config.MaxSystemPrompt
)

// Source statuses.
const (
	DocReading = "reading"
	DocReady   = "ready"
	DocScan    = "scan" // a PDF without a text layer: scanned pages
	DocError   = "error"
)

var (
	ErrProjectNotFound  = errors.New("project not found")
	ErrDocNotFound      = errors.New("source not found")
	ErrProjectNameTaken = errors.New("you already have a project with that name")
	ErrTooManyProjects  = fmt.Errorf("you can have at most %d projects", maxProjects)
	ErrTooManySources   = fmt.Errorf("a project holds at most %d sources", MaxProjectSources)
)

// ErrQuota is an upload over a size limit.
type ErrQuota struct{ Msg string }

func (e ErrQuota) Error() string { return e.Msg }

// ErrDuplicate is a file that is in the project already.
type ErrDuplicate struct{ name string }

func (e ErrDuplicate) Error() string {
	return fmt.Sprintf("this file is in the project already, as %s", e.name)
}

type Project struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Instructions string `json:"instructions"`
	// Summaries: a chat model writes each source's summary and three
	// questions in the background (docsummary.go). Strict: answers come only
	// from the sources (docsprompt.go). Contexts: an idle model describes
	// each passage for search, in the background (docctx.go).
	Summaries bool  `json:"summaries"`
	Strict    bool  `json:"strict"`
	Contexts  bool  `json:"contexts"`
	CreatedAt int64 `json:"created_at"`
	UpdatedAt int64 `json:"updated_at"`
	// From ListProjects: how many sources and chats, and the originals' bytes.
	Sources int   `json:"sources"`
	Checked int   `json:"checked"`
	Chats   int   `json:"chats"`
	Bytes   int64 `json:"bytes"`
}

type ProjectPatch struct {
	Name         *string `json:"name"`
	Instructions *string `json:"instructions"`
	Summaries    *bool   `json:"summaries"`
	Strict       *bool   `json:"strict"`
	Contexts     *bool   `json:"contexts"`
}

// ProjectDoc is one source of a project.
type ProjectDoc struct {
	ID        string `json:"id"`
	ProjectID string `json:"project_id"`
	Name      string `json:"name"`
	Mime      string `json:"mime"`
	Size      int64  `json:"size"`
	SHA256    string `json:"-"`
	Checked   bool   `json:"checked"`
	Status    string `json:"status"`
	Error     string `json:"error,omitempty"`
	Reason    string `json:"reason,omitempty"`
	Extract   string `json:"extract"`
	TextSize  int64  `json:"text_size"`
	Tokens    int    `json:"tokens"`
	Pages     int    `json:"pages,omitempty"`
	// PageStarts are byte offsets in the text, one per page; nil when the
	// pages aren't known.
	PageStarts []int `json:"-"`
	ScanPages  int   `json:"scan_pages,omitempty"`
	Truncated  bool  `json:"truncated,omitempty"`
	CreatedAt  int64 `json:"created_at"`
	UpdatedAt  int64 `json:"updated_at"`
	// Index is how far the search index (rag.db, not this table) is with a
	// read source: queued, indexing (IndexPct done), ready or error.
	Index      string `json:"index,omitempty"`
	IndexPct   int    `json:"index_pct,omitempty"`
	IndexError string `json:"index_error,omitempty"`
	// Summary and Questions are what a chat model (instance SummaryBy)
	// wrote about it; model output, shown escaped.
	Summary   string   `json:"summary,omitempty"`
	Questions []string `json:"questions,omitempty"`
	SummaryBy string   `json:"summary_by,omitempty"`
	SummaryAt int64    `json:"summary_at,omitempty"`
	// ContextsSig is set once every passage has its description
	// (ctxSig: the chunker, the text's size and their hash); "" until then.
	ContextsSig string `json:"-"`
}

type DocPatch struct {
	Checked *bool   `json:"checked"`
	Name    *string `json:"name"`
}

func cleanProjectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if n := utf8.RuneCountInString(name); n == 0 || n > maxProjectNameLen {
		return "", fmt.Errorf("a project name must be 1 to %d characters", maxProjectNameLen)
	}
	if strings.ContainsFunc(name, unicode.IsControl) {
		return "", errors.New("a project name must not contain control characters")
	}
	return name, nil
}

func CleanProjectInstructions(s string) (string, error) {
	s = strings.TrimSpace(s)
	if len(s) > maxProjectInstrLen || !utf8.ValidString(s) {
		return "", fmt.Errorf("instructions must be UTF-8 text of at most %d KB", maxProjectInstrLen>>10)
	}
	return s, nil
}

// CleanDocName makes an uploaded file's name safe to show and store: no
// folders, no control characters, at most maxDocNameLen characters.
func CleanDocName(name string) string {
	if i := strings.LastIndexAny(name, `/\`); i >= 0 {
		name = name[i+1:]
	}
	name = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, strings.ToValidUTF8(name, ""))
	name = textx.TruncateRunes(strings.TrimSpace(name), maxDocNameLen)
	if name == "" || name == "." || name == ".." {
		name = "document"
	}
	return name
}

// projectOf checks that project id belongs to account owner; "" (no
// project) always does.
func projectOf(q rowQuerier, id, owner string) error {
	if id == "" {
		return nil
	}
	var n int
	if err := q.QueryRow(`SELECT COUNT(*) FROM projects WHERE id = ? AND user_id = ?`, id, owner).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return ErrProjectNotFound
	}
	return nil
}

func projectNameTaken(tx *sql.Tx, owner, name, except string) (bool, error) {
	rows, err := tx.Query(`SELECT name FROM projects WHERE user_id = ? AND id != ?`, owner, except)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			return false, err
		}
		if strings.EqualFold(n, name) {
			return true, nil
		}
	}
	return false, rows.Err()
}

// ListProjects returns account userID's projects, the latest changed first,
// with their counts.
func (s *ChatStore) ListProjects(userID string) ([]Project, error) {
	rows, err := s.Db.Query(`SELECT p.id, p.name, p.instructions, p.summaries, p.strict, p.contexts, p.created_at, p.updated_at,
			(SELECT COUNT(*) FROM project_docs d WHERE d.project_id = p.id),
			(SELECT COUNT(*) FROM project_docs d WHERE d.project_id = p.id AND d.checked = 1),
			(SELECT COALESCE(SUM(d.size), 0) FROM project_docs d WHERE d.project_id = p.id),
			(SELECT COUNT(*) FROM chats c WHERE c.project_id = p.id AND c.user_id = p.user_id)
		FROM projects p WHERE p.user_id = ? ORDER BY p.updated_at DESC, p.rowid DESC`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Project{}
	for rows.Next() {
		var p Project
		var sums, strict, ctxs int
		if err := rows.Scan(&p.ID, &p.Name, &p.Instructions, &sums, &strict, &ctxs, &p.CreatedAt, &p.UpdatedAt, &p.Sources, &p.Checked, &p.Bytes, &p.Chats); err != nil {
			return nil, err
		}
		p.Summaries, p.Strict, p.Contexts = sums != 0, strict != 0, ctxs != 0
		out = append(out, p)
	}
	return out, rows.Err()
}

// CreateProject adds a project for account userID.
func (s *ChatStore) CreateProject(userID, name string) (Project, error) {
	name, err := cleanProjectName(name)
	if err != nil {
		return Project{}, err
	}
	now := NowMs()
	p := Project{ID: NewID(), Name: name, Summaries: true, CreatedAt: now, UpdatedAt: now}
	err = s.tx(func(tx *sql.Tx) error {
		var n int
		if err := tx.QueryRow(`SELECT COUNT(*) FROM projects WHERE user_id = ?`, userID).Scan(&n); err != nil {
			return err
		}
		if n >= maxProjects {
			return ErrTooManyProjects
		}
		if taken, err := projectNameTaken(tx, userID, name, ""); err != nil || taken {
			if taken {
				err = ErrProjectNameTaken
			}
			return err
		}
		_, err := tx.Exec(`INSERT INTO projects (id, user_id, name, created_at, updated_at) VALUES (?, ?, ?, ?, ?)`, p.ID, userID, p.Name, now, now)
		return err
	})
	if err != nil {
		return Project{}, err
	}
	return p, nil
}

// GetProject returns a project with its counts.
func (s *ChatStore) GetProject(id string) (Project, error) {
	owner, err := s.ProjectOwner(id)
	if err != nil {
		return Project{}, err
	}
	list, err := s.ListProjects(owner)
	if err != nil {
		return Project{}, err
	}
	for _, p := range list {
		if p.ID == id {
			return p, nil
		}
	}
	return Project{}, ErrProjectNotFound
}

// ProjectOwner returns the account a project belongs to.
func (s *ChatStore) ProjectOwner(id string) (string, error) {
	var owner string
	err := s.Db.QueryRow(`SELECT user_id FROM projects WHERE id = ?`, id).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrProjectNotFound
	}
	return owner, err
}

// UpdateProject renames a project or sets its instructions.
func (s *ChatStore) UpdateProject(id string, p ProjectPatch) (Project, error) {
	var name, instr string
	var err error
	if p.Name != nil {
		if name, err = cleanProjectName(*p.Name); err != nil {
			return Project{}, err
		}
	}
	if p.Instructions != nil {
		if instr, err = CleanProjectInstructions(*p.Instructions); err != nil {
			return Project{}, err
		}
	}
	err = s.tx(func(tx *sql.Tx) error {
		var owner string
		err := tx.QueryRow(`SELECT user_id FROM projects WHERE id = ?`, id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProjectNotFound
		}
		if err != nil {
			return err
		}
		now := NowMs()
		if p.Name != nil {
			if taken, err := projectNameTaken(tx, owner, name, id); err != nil || taken {
				if taken {
					err = ErrProjectNameTaken
				}
				return err
			}
			if _, err := tx.Exec(`UPDATE projects SET name = ?, updated_at = ? WHERE id = ?`, name, now, id); err != nil {
				return err
			}
		}
		if p.Instructions != nil {
			if _, err := tx.Exec(`UPDATE projects SET instructions = ?, updated_at = ? WHERE id = ?`, instr, now, id); err != nil {
				return err
			}
		}
		for col, v := range map[string]*bool{"summaries": p.Summaries, "strict": p.Strict, "contexts": p.Contexts} {
			if v == nil {
				continue
			}
			if _, err := tx.Exec(`UPDATE projects SET `+col+` = ?, updated_at = ? WHERE id = ?`, boolInt(*v), now, id); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return Project{}, err
	}
	return s.GetProject(id)
}

// touchProject marks a project changed (a source added or removed), so it
// sorts first.
func touchProject(tx *sql.Tx, id string, now int64) error {
	_, err := tx.Exec(`UPDATE projects SET updated_at = ? WHERE id = ?`, now, id)
	return err
}

// ProjectChats lists a project's chats, newest first.
func (s *ChatStore) ProjectChats(id string) ([]Chat, error) {
	rows, err := s.Db.Query(`SELECT `+chatCols+` FROM chats WHERE project_id = ? AND user_id = (SELECT user_id FROM projects WHERE id = ?)
		ORDER BY updated_at DESC, rowid DESC`, id, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Chat{}
	for rows.Next() {
		c, err := scanChat(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// DocFile is a source's place on disk: its original's hash and its ID.
type DocFile struct{ ID, SHA256 string }

// DeleteProject removes a project and its sources. Its chats go back to the
// chat list, or with deleteChats are deleted with it. It returns the
// sources' files (for docService.release) and how many chats it held.
func (s *ChatStore) DeleteProject(id string, deleteChats bool) ([]DocFile, int, error) {
	var files []DocFile
	var n int64
	err := s.tx(func(tx *sql.Tx) error {
		var owner string
		err := tx.QueryRow(`SELECT user_id FROM projects WHERE id = ?`, id).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProjectNotFound
		}
		if err != nil {
			return err
		}
		if files, err = docFilesOf(tx, `project_id = ?`, id); err != nil {
			return err
		}
		q := `UPDATE chats SET project_id = '' WHERE project_id = ? AND user_id = ?`
		if deleteChats {
			q = `DELETE FROM chats WHERE project_id = ? AND user_id = ?`
		}
		res, err := tx.Exec(q, id, owner)
		if err != nil {
			return err
		}
		n, _ = res.RowsAffected()
		_, err = tx.Exec(`DELETE FROM projects WHERE id = ?`, id)
		return err
	})
	return files, int(n), err
}

func docFilesOf(tx *sql.Tx, where string, args ...any) ([]DocFile, error) {
	rows, err := tx.Query(`SELECT id, sha256 FROM project_docs WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []DocFile
	for rows.Next() {
		var f DocFile
		if err := rows.Scan(&f.ID, &f.SHA256); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// ProjectChatIDs lists the chats in a project.
func (s *ChatStore) ProjectChatIDs(id string) ([]string, error) {
	chats, err := s.ProjectChats(id)
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(chats))
	for i, c := range chats {
		ids[i] = c.ID
	}
	return ids, nil
}

// docAddCols are what a new source's row is made with; docCols adds what
// comes later (the summary).
const (
	docAddCols = `id, project_id, name, mime, size, sha256, checked, status, error, reason, extract, text_size, tokens, pages, page_starts, scan_pages, truncated, created_at, updated_at`
	docCols    = docAddCols + `, summary, questions, summary_by, summary_at, contexts_sig`
)

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func scanDoc(row interface{ Scan(...any) error }) (ProjectDoc, error) {
	var d ProjectDoc
	var checked, truncated int
	var starts, questions string
	err := row.Scan(&d.ID, &d.ProjectID, &d.Name, &d.Mime, &d.Size, &d.SHA256, &checked, &d.Status, &d.Error, &d.Reason, &d.Extract,
		&d.TextSize, &d.Tokens, &d.Pages, &starts, &d.ScanPages, &truncated, &d.CreatedAt, &d.UpdatedAt,
		&d.Summary, &questions, &d.SummaryBy, &d.SummaryAt, &d.ContextsSig)
	if errors.Is(err, sql.ErrNoRows) {
		return d, ErrDocNotFound
	}
	d.Checked, d.Truncated = checked != 0, truncated != 0
	if starts != "" && starts != "[]" {
		_ = json.Unmarshal([]byte(starts), &d.PageStarts)
	}
	if questions != "" && questions != "[]" {
		_ = json.Unmarshal([]byte(questions), &d.Questions)
	}
	return d, err
}

// ProjectDocs lists a project's sources in the order they were added.
func (s *ChatStore) ProjectDocs(projectID string) ([]ProjectDoc, error) {
	rows, err := s.Db.Query(`SELECT `+docCols+` FROM project_docs WHERE project_id = ? ORDER BY created_at, rowid`, projectID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []ProjectDoc{}
	for rows.Next() {
		d, err := scanDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GetDoc returns one source.
func (s *ChatStore) GetDoc(id string) (ProjectDoc, error) {
	return scanDoc(s.Db.QueryRow(`SELECT `+docCols+` FROM project_docs WHERE id = ?`, id))
}

// DocsWithStatus lists every source in a status (reading ones to read again
// after a restart).
func (s *ChatStore) DocsWithStatus(status string) ([]ProjectDoc, error) {
	rows, err := s.Db.Query(`SELECT `+docCols+` FROM project_docs WHERE status = ? ORDER BY created_at, rowid`, status)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectDoc
	for rows.Next() {
		d, err := scanDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// AddDoc stores a new source's row. It checks the project's and its owner's
// quotas and that the same file isn't in the project already, all in one
// transaction so two uploads at once can't both slip under a limit.
func (s *ChatStore) AddDoc(d ProjectDoc, q config.DocQuota) (ProjectDoc, error) {
	now := NowMs()
	d.CreatedAt, d.UpdatedAt = now, now
	if d.ID == "" {
		d.ID = NewID()
	}
	starts, _ := json.Marshal(d.PageStarts)
	if d.PageStarts == nil {
		starts = []byte("[]")
	}
	err := s.tx(func(tx *sql.Tx) error {
		var owner string
		err := tx.QueryRow(`SELECT user_id FROM projects WHERE id = ?`, d.ProjectID).Scan(&owner)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrProjectNotFound
		}
		if err != nil {
			return err
		}
		var dup string
		err = tx.QueryRow(`SELECT name FROM project_docs WHERE project_id = ? AND sha256 = ? LIMIT 1`, d.ProjectID, d.SHA256).Scan(&dup)
		if err == nil {
			return ErrDuplicate{dup}
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		var n int
		var projBytes, userBytes int64
		if err := tx.QueryRow(`SELECT COUNT(*), COALESCE(SUM(size), 0) FROM project_docs WHERE project_id = ?`, d.ProjectID).Scan(&n, &projBytes); err != nil {
			return err
		}
		if n >= MaxProjectSources {
			return ErrTooManySources
		}
		if err := tx.QueryRow(`SELECT COALESCE(SUM(d.size), 0) FROM project_docs d JOIN projects p ON p.id = d.project_id WHERE p.user_id = ?`, owner).Scan(&userBytes); err != nil {
			return err
		}
		if q.ProjectBytes > 0 && projBytes+d.Size > q.ProjectBytes {
			return ErrQuota{Msg: fmt.Sprintf("the project would hold more than %s of files (it has %s)", FmtMB(q.ProjectBytes), FmtMB(projBytes))}
		}
		if q.UserBytes > 0 && userBytes+d.Size > q.UserBytes {
			return ErrQuota{Msg: fmt.Sprintf("your projects would hold more than %s of files (they have %s)", FmtMB(q.UserBytes), FmtMB(userBytes))}
		}
		checked := 0
		if d.Checked {
			checked = 1
		}
		truncated := 0
		if d.Truncated {
			truncated = 1
		}
		if _, err := tx.Exec(`INSERT INTO project_docs (`+docAddCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			d.ID, d.ProjectID, d.Name, d.Mime, d.Size, d.SHA256, checked, d.Status, d.Error, d.Reason, d.Extract,
			d.TextSize, d.Tokens, d.Pages, string(starts), d.ScanPages, truncated, d.CreatedAt, d.UpdatedAt); err != nil {
			return err
		}
		return touchProject(tx, d.ProjectID, now)
	})
	return d, err
}

// FmtMB writes a byte count for a message: 512 MB, 2 GB, 1.5 GB.
func FmtMB(b int64) string {
	mb := float64(b) / (1 << 20)
	if mb >= 1024 {
		return strings.TrimSuffix(fmt.Sprintf("%.1f", mb/1024), ".0") + " GB"
	}
	return fmt.Sprintf("%.0f MB", mb)
}

// SetDocText records how reading a source ended: its text's size and pages
// when it was read, or why not. Only a source still reading or failed
// changes (one deleted meanwhile is gone).
func (s *ChatStore) SetDocText(d ProjectDoc) error {
	starts, _ := json.Marshal(d.PageStarts)
	if d.PageStarts == nil {
		starts = []byte("[]")
	}
	truncated := 0
	if d.Truncated {
		truncated = 1
	}
	res, err := s.Db.Exec(`UPDATE project_docs SET status = ?, error = ?, reason = ?, extract = ?, text_size = ?, tokens = ?, pages = ?, page_starts = ?,
		scan_pages = ?, truncated = ?, updated_at = ?, summary = '', questions = '[]', summary_by = '', summary_at = 0, contexts_sig = '' WHERE id = ?`,
		d.Status, d.Error, d.Reason, d.Extract, d.TextSize, d.Tokens, d.Pages, string(starts), d.ScanPages, truncated, NowMs(), d.ID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrDocNotFound
	}
	return nil
}

// UpdateDoc checks or unchecks a source, or renames it.
func (s *ChatStore) UpdateDoc(id string, p DocPatch) (ProjectDoc, error) {
	d, err := s.GetDoc(id)
	if err != nil {
		return d, err
	}
	if p.Name != nil {
		name := CleanDocName(*p.Name)
		if strings.TrimSpace(*p.Name) == "" {
			return d, errors.New("a source's name must not be empty")
		}
		d.Name = name
	}
	if p.Checked != nil {
		d.Checked = *p.Checked
	}
	checked := 0
	if d.Checked {
		checked = 1
	}
	_, err = s.Db.Exec(`UPDATE project_docs SET name = ?, checked = ?, updated_at = ? WHERE id = ?`, d.Name, checked, NowMs(), id)
	if err != nil {
		return d, err
	}
	return s.GetDoc(id)
}

// CheckDocs checks or unchecks a project's sources: ids, or all of them
// when ids is empty. It returns how many changed.
func (s *ChatStore) CheckDocs(projectID string, ids []string, checked bool) (int, error) {
	v := 0
	if checked {
		v = 1
	}
	var n int64
	err := s.tx(func(tx *sql.Tx) error {
		now := NowMs()
		if len(ids) == 0 {
			res, err := tx.Exec(`UPDATE project_docs SET checked = ?, updated_at = ? WHERE project_id = ? AND checked != ?`, v, now, projectID, v)
			if err != nil {
				return err
			}
			n, _ = res.RowsAffected()
			return nil
		}
		for _, id := range ids {
			res, err := tx.Exec(`UPDATE project_docs SET checked = ?, updated_at = ? WHERE id = ? AND project_id = ? AND checked != ?`, v, now, id, projectID, v)
			if err != nil {
				return err
			}
			k, _ := res.RowsAffected()
			n += k
		}
		return nil
	})
	return int(n), err
}

// DeleteDoc removes a source's row and returns its files.
func (s *ChatStore) DeleteDoc(id string) (DocFile, error) {
	var f DocFile
	err := s.tx(func(tx *sql.Tx) error {
		var project string
		err := tx.QueryRow(`SELECT id, sha256, project_id FROM project_docs WHERE id = ?`, id).Scan(&f.ID, &f.SHA256, &project)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrDocNotFound
		}
		if err != nil {
			return err
		}
		if _, err := tx.Exec(`DELETE FROM project_docs WHERE id = ?`, id); err != nil {
			return err
		}
		return touchProject(tx, project, NowMs())
	})
	return f, err
}

// ShaInUse reports whether any source still names an original.
func (s *ChatStore) ShaInUse(sha string) (bool, error) {
	var n int
	err := s.Db.QueryRow(`SELECT COUNT(*) FROM project_docs WHERE sha256 = ?`, sha).Scan(&n)
	return n > 0, err
}

// DocFilesInUse lists every source's files, for sweeping the folder.
func (s *ChatStore) DocFilesInUse() (shas, ids map[string]bool, err error) {
	rows, err := s.Db.Query(`SELECT id, sha256 FROM project_docs`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	shas, ids = map[string]bool{}, map[string]bool{}
	for rows.Next() {
		var id, sha string
		if err := rows.Scan(&id, &sha); err != nil {
			return nil, nil, err
		}
		shas[sha], ids[id] = true, true
	}
	return shas, ids, rows.Err()
}

// DocsToSummarize lists read sources without a summary in projects that
// want summaries, the oldest first.
func (s *ChatStore) DocsToSummarize(limit, offset int) ([]ProjectDoc, error) {
	rows, err := s.Db.Query(`SELECT `+docCols+` FROM project_docs WHERE status = ? AND summary_at = 0
		AND project_id IN (SELECT id FROM projects WHERE summaries = 1) ORDER BY created_at, rowid LIMIT ? OFFSET ?`, DocReady, limit, offset)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ProjectDoc
	for rows.Next() {
		d, err := scanDoc(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// SearchSwitches are a project's settings that change what its index holds:
// the sources' summaries and the passages' own descriptions.
type SearchSwitches struct{ Summaries, Contexts bool }

// ProjectSwitches is one project's searchSwitches.
func (s *ChatStore) ProjectSwitches(id string) (SearchSwitches, error) {
	var sums, ctxs int
	err := s.Db.QueryRow(`SELECT summaries, contexts FROM projects WHERE id = ?`, id).Scan(&sums, &ctxs)
	if errors.Is(err, sql.ErrNoRows) {
		return SearchSwitches{}, ErrProjectNotFound
	}
	return SearchSwitches{sums != 0, ctxs != 0}, err
}

// SwitchProjects is every project's searchSwitches, by id.
func (s *ChatStore) SwitchProjects() (map[string]SearchSwitches, error) {
	rows, err := s.Db.Query(`SELECT id, summaries, contexts FROM projects`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]SearchSwitches{}
	for rows.Next() {
		var id string
		var sums, ctxs int
		if err := rows.Scan(&id, &sums, &ctxs); err != nil {
			return nil, err
		}
		out[id] = SearchSwitches{sums != 0, ctxs != 0}
	}
	return out, rows.Err()
}

// SetDocSummary keeps what a chat model wrote about a source. A source
// removed meanwhile, or read again, isn't changed (errDocNotFound).
func (s *ChatStore) SetDocSummary(id string, textSize int64, summary string, questions []string, by string) error {
	q, _ := json.Marshal(questions)
	if questions == nil {
		q = []byte("[]")
	}
	res, err := s.Db.Exec(`UPDATE project_docs SET summary = ?, questions = ?, summary_by = ?, summary_at = ? WHERE id = ? AND status = ? AND text_size = ?`,
		summary, string(q), by, NowMs(), id, DocReady, textSize)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrDocNotFound
	}
	return nil
}

// UserDocBytes is what account userID's projects hold.
func (s *ChatStore) UserDocBytes(userID string) (int64, error) {
	var b int64
	err := s.Db.QueryRow(`SELECT COALESCE(SUM(d.size), 0) FROM project_docs d JOIN projects p ON p.id = d.project_id WHERE p.user_id = ?`, userID).Scan(&b)
	return b, err
}
