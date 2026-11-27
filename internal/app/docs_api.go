package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/auth"
	"github.com/tokenetic-ai/ai-hub/internal/docs"
	"github.com/tokenetic-ai/ai-hub/internal/httpx"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// The Docs API: /api/projects[/{id}[/docs[/{doc}[/text|/original]]]]. A
// project and everything in it answers only its owner; someone else's
// answers 404 as if it didn't exist.

const maxDocUploadBody = docs.MaxDocBytes + tika.MaxDocTextBytes + 2<<20

// docsStatus is what the UI needs to know about Docs; absent from
// /api/status when Docs is off or not for this account.
type docsStatus struct {
	MaxProjectBytes int64 `json:"max_project_bytes"`
	MaxUserBytes    int64 `json:"max_user_bytes"`
	MaxSources      int   `json:"max_sources"`
	MaxDocBytes     int   `json:"max_doc_bytes"`
	MaxTextBytes    int   `json:"max_text_bytes"`
	// Search: the search index is up, so a project too big to give whole
	// is searched for each message.
	Search bool `json:"search"`
}

func (ws *WebServer) docsStatus(r *http.Request) *docsStatus {
	if ws.docs == nil || ws.Chats == nil || (!auth.IsAdmin(r) && !ws.docs.Conf.UsersMay()) {
		return nil
	}
	q := ws.docs.Conf.Quota()
	return &docsStatus{MaxProjectBytes: q.ProjectBytes, MaxUserBytes: q.UserBytes, MaxSources: store.MaxProjectSources, MaxDocBytes: docs.MaxDocBytes, MaxTextBytes: tika.MaxDocTextBytes,
		Search: ws.docs.Rag != nil}
}

// docsUserMay lets an account with the user role reach the Docs API when
// docs.users allows it (userMay has the rest of the allowlist).
func (ws *WebServer) docsUserMay(p string) bool {
	if ws.docs == nil || !ws.docs.Conf.UsersMay() || auth.OddPath(p) {
		return false
	}
	if p == "/api/projects" {
		return true
	}
	rest, ok := strings.CutPrefix(p, "/api/projects/")
	if !ok {
		return false
	}
	// The search eval is for admins.
	parts := strings.Split(strings.Trim(rest, "/"), "/")
	return len(parts) < 2 || parts[1] != "eval"
}

func (ws *WebServer) docsAvailable(w http.ResponseWriter) bool {
	if !ws.chatsAvailable(w) {
		return false
	}
	if ws.docs == nil {
		http.Error(w, "Docs are off on this server; an admin turns them on in Settings, Add-ons, Documents", http.StatusNotFound)
		return false
	}
	return true
}

func docsErr(w http.ResponseWriter, err error) {
	var q store.ErrQuota
	var dup store.ErrDuplicate
	var nt docs.ErrNeedsText
	var tooBig *http.MaxBytesError
	switch {
	case errors.Is(err, store.ErrProjectNotFound), errors.Is(err, store.ErrDocNotFound):
		http.Error(w, err.Error(), http.StatusNotFound)
	case errors.Is(err, store.ErrProjectNameTaken), errors.Is(err, store.ErrTooManyProjects), errors.Is(err, store.ErrTooManySources), errors.As(err, &dup):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.As(err, &q):
		http.Error(w, err.Error(), http.StatusRequestEntityTooLarge)
	case errors.As(err, &tooBig):
		http.Error(w, fmt.Sprintf("the upload is over %d MB", maxDocUploadBody>>20), http.StatusRequestEntityTooLarge)
	case errors.As(err, &nt):
		http.Error(w, err.Error(), http.StatusUnprocessableEntity)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

// handleProjects serves GET (the caller's projects) and POST (create) on
// /api/projects.
func (ws *WebServer) handleProjects(w http.ResponseWriter, r *http.Request) {
	if !ws.docsAvailable(w) {
		return
	}
	switch r.Method {
	case http.MethodGet:
		list, err := ws.Chats.Store.ListProjects(auth.UserOf(r).ID)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, list)
	case http.MethodPost:
		var req struct {
			Name         string `json:"name"`
			Instructions string `json:"instructions"`
			Summaries    *bool  `json:"summaries"`
			Strict       *bool  `json:"strict"`
			Contexts     *bool  `json:"contexts"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if _, err := store.CleanProjectInstructions(req.Instructions); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		p, err := ws.Chats.Store.CreateProject(auth.UserOf(r).ID, req.Name)
		if patch := (store.ProjectPatch{Summaries: req.Summaries, Strict: req.Strict, Contexts: req.Contexts}); err == nil && (strings.TrimSpace(req.Instructions) != "" || patch.Summaries != nil || patch.Strict != nil || patch.Contexts != nil) {
			if strings.TrimSpace(req.Instructions) != "" {
				patch.Instructions = &req.Instructions
			}
			p, err = ws.Chats.Store.UpdateProject(p.ID, patch)
		}
		if err != nil {
			docsErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusCreated, p)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleProject routes /api/projects/{id}[/...].
func (ws *WebServer) handleProject(w http.ResponseWriter, r *http.Request) {
	if !ws.docsAvailable(w) {
		return
	}
	parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/projects/"), "/"), "/")
	id := parts[0]
	if !chatIDRe.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	if owner, err := ws.Chats.Store.ProjectOwner(id); err != nil || owner != auth.UserOf(r).ID {
		http.Error(w, store.ErrProjectNotFound.Error(), http.StatusNotFound)
		return
	}
	switch {
	case len(parts) == 1:
		ws.handleProjectRoot(w, r, id)
	case len(parts) == 2 && parts[1] == "docs":
		ws.handleProjectDocs(w, r, id)
	case len(parts) == 2 && parts[1] == "eval":
		ws.handleProjectEval(w, r, id)
	case len(parts) >= 3 && len(parts) <= 4 && parts[1] == "docs":
		doc, err := ws.Chats.Store.GetDoc(parts[2])
		if !chatIDRe.MatchString(parts[2]) || err != nil || doc.ProjectID != id {
			http.Error(w, store.ErrDocNotFound.Error(), http.StatusNotFound)
			return
		}
		switch {
		case len(parts) == 3:
			ws.handleProjectDoc(w, r, doc)
		case parts[3] == "text":
			ws.handleDocText(w, r, doc)
		case parts[3] == "original":
			ws.handleDocOriginal(w, r, doc)
		default:
			http.NotFound(w, r)
		}
	default:
		http.NotFound(w, r)
	}
}

type projectDetail struct {
	Project store.Project      `json:"project"`
	Docs    []store.ProjectDoc `json:"docs"`
	Chats   []store.Chat       `json:"chats"`
	// Contexts is how far the passages' descriptions are, when the project
	// describes them or has descriptions.
	Contexts *docs.ContextsStatus `json:"contexts,omitempty"`
}

func (ws *WebServer) handleProjectRoot(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		p, err := ws.Chats.Store.GetProject(id)
		if err != nil {
			docsErr(w, err)
			return
		}
		docSvc, err := ws.Chats.Store.ProjectDocs(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		chats, err := ws.Chats.Store.ProjectChats(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for i := range chats {
			chats[i].Streaming = ws.Chats.Active(chats[i].ID)
		}
		ws.docs.WithIndex(id, docSvc)
		httpx.WriteJSON(w, http.StatusOK, projectDetail{Project: p, Docs: docSvc, Chats: chats, Contexts: ws.docs.ContextsOf(p, docSvc)})
	case http.MethodPatch:
		var p store.ProjectPatch
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		out, err := ws.Chats.Store.UpdateProject(id, p)
		if err != nil {
			docsErr(w, err)
			return
		}
		if p.Summaries != nil || p.Contexts != nil {
			// The summaries and the passages' descriptions are the sources'
			// search context; turned off, the descriptions are kept.
			ws.docs.ReindexProject(id)
		}
		if (p.Summaries != nil && *p.Summaries) || (p.Contexts != nil && *p.Contexts) {
			ws.docs.Sum.Kick()
		}
		httpx.WriteJSON(w, http.StatusOK, out)
	case http.MethodDelete:
		mode := r.URL.Query().Get("chats")
		if mode != "" && mode != "move" && mode != "delete" {
			http.Error(w, "chats must be move or delete", http.StatusBadRequest)
			return
		}
		ids, err := ws.Chats.Store.ProjectChatIDs(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// A reply still writing would go on with sources that are gone.
		for _, cid := range ids {
			ws.Chats.Stop(cid)
		}
		n, err := ws.docs.RemoveProject(id, mode == "delete")
		if err != nil {
			docsErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "chats": n})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleProjectDocs: GET lists the sources, POST adds one (multipart: the
// file as "file"; when the browser read it, "text" and "pages"), PATCH
// checks or unchecks several: {"checked": bool, "ids": [...]} (all of them
// without ids).
func (ws *WebServer) handleProjectDocs(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		docSvc, err := ws.Chats.Store.ProjectDocs(id)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		ws.docs.WithIndex(id, docSvc)
		httpx.WriteJSON(w, http.StatusOK, docSvc)
	case http.MethodPost:
		ws.handleDocUpload(w, r, id)
	case http.MethodPatch:
		var req struct {
			Checked *bool    `json:"checked"`
			IDs     []string `json:"ids"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Checked == nil {
			http.Error(w, `body must be {"checked": true|false, "ids": [...]}`, http.StatusBadRequest)
			return
		}
		n, err := ws.Chats.Store.CheckDocs(id, req.IDs, *req.Checked)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"status": "ok", "changed": n})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (ws *WebServer) handleDocUpload(w http.ResponseWriter, r *http.Request, projectID string) {
	owner := auth.UserOf(r).ID
	// Refuse a full project before 32 MB come in.
	q := ws.docs.Conf.Quota()
	p, err := ws.Chats.Store.GetProject(projectID)
	if err != nil {
		docsErr(w, err)
		return
	}
	used, err := ws.Chats.Store.UserDocBytes(owner)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	switch {
	case p.Sources >= store.MaxProjectSources:
		docsErr(w, store.ErrTooManySources)
		return
	case p.Bytes >= q.ProjectBytes:
		docsErr(w, store.ErrQuota{Msg: fmt.Sprintf("the project holds %s of files, its limit", store.FmtMB(q.ProjectBytes))})
		return
	case used >= q.UserBytes:
		docsErr(w, store.ErrQuota{Msg: fmt.Sprintf("your projects hold %s of files, your limit", store.FmtMB(q.UserBytes))})
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxDocUploadBody)
	mr, err := r.MultipartReader()
	if err != nil {
		http.Error(w, "send the file as multipart/form-data: "+err.Error(), http.StatusBadRequest)
		return
	}
	up := docs.DocUpload{ProjectID: projectID}
	var rc docs.Received
	defer func() { rc.Discard() }()
	for {
		part, err := mr.NextPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			docsErr(w, err)
			return
		}
		switch part.FormName() {
		case "file":
			if rc.Tmp != "" {
				http.Error(w, "add one file per upload", http.StatusBadRequest)
				return
			}
			up.Name, up.Mime = part.FileName(), part.Header.Get("Content-Type")
			if rc, err = ws.docs.Receive(part); err != nil {
				docsErr(w, err)
				return
			}
		case "text":
			b, err := io.ReadAll(io.LimitReader(part, tika.MaxDocTextBytes+64<<10+1))
			if err != nil {
				docsErr(w, err)
				return
			}
			if len(b) > tika.MaxDocTextBytes+64<<10 || !utf8.Valid(b) {
				http.Error(w, fmt.Sprintf("the document's text must be UTF-8 and at most %d MB", tika.MaxDocTextBytes>>20), http.StatusBadRequest)
				return
			}
			s := string(b)
			up.Text = &s
		case "pages":
			b, _ := io.ReadAll(io.LimitReader(part, 16))
			up.Pages, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
		part.Close()
	}
	if rc.Tmp == "" {
		http.Error(w, `no file: send it as the form field "file"`, http.StatusBadRequest)
		return
	}
	doc, err := ws.docs.Add(up, rc)
	rc = docs.Received{}
	if err != nil {
		docsErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusCreated, ws.docs.WithIndexOne(doc))
}

// handleProjectDoc: PATCH checks, unchecks or renames a source; DELETE
// removes it.
func (ws *WebServer) handleProjectDoc(w http.ResponseWriter, r *http.Request, doc store.ProjectDoc) {
	switch r.Method {
	case http.MethodGet:
		httpx.WriteJSON(w, http.StatusOK, ws.docs.WithIndexOne(doc))
	case http.MethodPatch:
		var p store.DocPatch
		r.Body = http.MaxBytesReader(w, r.Body, httpx.MaxJSONBody)
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		out, err := ws.Chats.Store.UpdateDoc(doc.ID, p)
		if err != nil {
			docsErr(w, err)
			return
		}
		if out.Name != doc.Name {
			// The name is in every chunk's head.
			ws.docs.QueueIndex(out)
		}
		httpx.WriteJSON(w, http.StatusOK, ws.docs.WithIndexOne(out))
	case http.MethodDelete:
		if err := ws.docs.RemoveDoc(doc.ID); err != nil {
			docsErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleDocText: GET is the text the model reads, as pages for the viewer
// ({"pages": [{"n", "text"}]}, n 0 without pages) or with ?as=plain as a
// text file; PUT {"text", "pages"} gives the browser's text for a source
// the server couldn't read.
func (ws *WebServer) handleDocText(w http.ResponseWriter, r *http.Request, doc store.ProjectDoc) {
	switch r.Method {
	case http.MethodGet:
		text, err := ws.docs.Text(doc)
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
		w.Header().Set("Cache-Control", "private, no-cache")
		if r.URL.Query().Get("as") == "plain" {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("Content-Disposition", contentDisposition("inline", strings.TrimSuffix(doc.Name, ".txt")+".txt"))
			_, _ = io.WriteString(w, text)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"pages": docs.SplitDocPages(text, doc.PageStarts), "truncated": doc.Truncated})
	case http.MethodPut:
		var req struct {
			Text  string `json:"text"`
			Pages int    `json:"pages"`
		}
		r.Body = http.MaxBytesReader(w, r.Body, 2*tika.MaxDocTextBytes+256<<10) // JSON escapes newlines and quotes
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, "invalid json: "+err.Error(), http.StatusBadRequest)
			return
		}
		if !utf8.ValidString(req.Text) || len(req.Text) > tika.MaxDocTextBytes+64<<10 {
			http.Error(w, fmt.Sprintf("the document's text must be UTF-8 and at most %d MB", tika.MaxDocTextBytes>>20), http.StatusBadRequest)
			return
		}
		out, err := ws.docs.SetBrowserText(doc, req.Text, req.Pages)
		if err != nil {
			if errors.Is(err, store.ErrDocNotFound) {
				docsErr(w, err)
				return
			}
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, ws.docs.WithIndexOne(out))
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// handleDocOriginal downloads a source's original file, never shown inline
// and never able to run scripts.
func (ws *WebServer) handleDocOriginal(w http.ResponseWriter, r *http.Request, doc store.ProjectDoc) {
	if r.Method != http.MethodGet {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if !docs.ShaRe.MatchString(doc.SHA256) {
		http.NotFound(w, r)
		return
	}
	f, err := os.Open(ws.docs.OriginalPath(doc.SHA256))
	if err != nil {
		http.Error(w, "this source's file is missing on the server", http.StatusGone)
		return
	}
	defer f.Close()
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; sandbox")
	w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", contentDisposition("attachment", doc.Name))
	if fi, err := f.Stat(); err == nil {
		w.Header().Set("Content-Length", strconv.FormatInt(fi.Size(), 10))
	}
	_, _ = io.Copy(w, f)
}
