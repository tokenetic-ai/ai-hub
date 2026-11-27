package docs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/htmlmd"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
)

// Docs: projects of documents to chat with. A project's sources are files
// kept in project-files/ beside chats.db (never a path from config.yaml),
// metadata in chats.db (projects.go):
//
//	project-files/<aa>/<sha256>           an original, shared by every source with that content
//	project-files/<aa>/<sha256>-<id>.txt  one source's text (the browser may send its own)
//
// A source is read once, when it's added: text types here, PDFs and office
// files by Tika (PDFs page by page), or the browser sends the text with the
// upload when there's no Tika. Its chats get the text (docsprompt.go).

const (
	docReadWorkers = 2  // Tika reads two documents at once (tikaParallel)
	scanPageChars  = 10 // a PDF page with fewer letters and digits than this is a scan
	docHeadBytes   = 8 << 10
)

// Who reads a source.
const (
	DocExtractText    = "text"    // the manager: plain text, Markdown, HTML, code
	DocExtractTika    = "tika"    // Tika, on the server
	DocExtractBrowser = "browser" // the browser, which sent the text with the upload
)

// DocService keeps the sources' files and reads new sources in the
// background. It is nil when docs is off.
type DocService struct {
	Conf  config.DocsConf
	Dir   string
	Store *store.ChatStore
	tika  *tika.TikaClient // nil without Tika: the browser reads documents

	// files is held while a file is put in place or removed together with
	// the rows that name it, so a file never goes while a row still names it.
	files sync.Mutex

	mu     sync.Mutex
	queue  []string // sources to read, by ID
	queued map[string]bool
	wake   chan struct{}

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	tokens tokenCache

	// Rag is the search index (rag.go); nil when rag.db couldn't be opened,
	// and project chats then only have full-text mode.
	Rag       *rag.RagIndex
	idxWake   chan struct{}
	ChunkSize rag.ChunkSize
	// Vec is vector search and its embedding queue; nil without an
	// embedder (useEmbedder).
	Vec    *rag.VecIndex
	events *supervisor.EventLog
	// Sum writes the sources' summaries (docsummary.go); nil until useChat.
	Sum *summarizer
	// Mgr has the chat models the eval's query plans use; nil until useChat.
	Mgr *supervisor.Manager
	// Evals are the search evals (rageval.go).
	Evals evalRunner
}

// docsDir is where a chat database's sources live.
func docsDir(chatDB string) string { return filepath.Join(filepath.Dir(chatDB), "project-files") }

func NewDocService(conf config.DocsConf, chatStore *store.ChatStore, tikaClient *tika.TikaClient) (*DocService, error) {
	if !conf.Enabled || chatStore == nil {
		return nil, nil
	}
	dir := docsDir(chatStore.Path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("docs: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	d := &DocService{Conf: conf, Dir: dir, Store: chatStore, tika: tikaClient, queued: map[string]bool{}, wake: make(chan struct{}, 1), ctx: ctx, cancel: cancel,
		idxWake: make(chan struct{}, 1), ChunkSize: rag.DefaultChunkSize}
	var err error
	if d.Rag, err = rag.OpenRAG(rag.RagPath(chatStore.Path)); err != nil {
		log.Printf("docs: no search index, so project chats give whole sources only: %v", err)
	} else {
		d.Rag.RerankLimit, d.Rag.RerankTop = conf.RerankLimit(), conf.RerankTop
	}
	return d, nil
}

// UseModels connects the Docs models before start: the embedder makes
// vector search and its queue, the reranker orders candidates.
func (d *DocService) UseModels(dm *DocModels) {
	if d == nil || dm == nil {
		return
	}
	d.events = dm.mgr.Events
	if dm.Embed != nil {
		d.useEmbedder(dm.Embed)
	}
	if dm.Rerank != nil {
		d.UseReranker(dm.Rerank)
	}
}

func (d *DocService) useEmbedder(emb rag.Embedder) {
	if d.Rag == nil {
		return
	}
	d.Vec = rag.NewVecIndex(d.Rag, emb)
	d.Rag.Vectors = d.Vec
}

func (d *DocService) UseReranker(r rag.Reranker) {
	if d.Rag != nil {
		d.Rag.Rerank = r
	}
}

// Start removes what an earlier run left half done, reads the sources that
// were being read when it stopped, and indexes what the index lacks.
func (d *DocService) Start() {
	d.SweepFiles(true)
	reading, err := d.Store.DocsWithStatus(store.DocReading)
	if err != nil {
		log.Printf("docs: %v", err)
	}
	for _, doc := range reading {
		d.enqueue(doc.ID)
	}
	for range docReadWorkers {
		d.wg.Add(1)
		go d.worker()
	}
	d.startIndex()
	if d.Sum != nil {
		d.wg.Add(1)
		go d.summaryWorker()
	}
}

// Close stops reading and indexing; a source cut off stays reading (or
// queued) and is read (indexed) again at the next start.
func (d *DocService) Close() {
	d.cancel()
	d.wg.Wait()
	if d.Rag != nil {
		d.Rag.Close()
	}
}

var ShaRe = regexp.MustCompile(`^[0-9a-f]{64}$`)

func (d *DocService) OriginalPath(sha string) string { return filepath.Join(d.Dir, sha[:2], sha) }
func (d *DocService) TextPath(sha, id string) string {
	return filepath.Join(d.Dir, sha[:2], sha+"-"+id+".txt")
}

// docText is what reading a source found.
type docText struct {
	Text string
	// PageStarts are byte offsets in Text, one per page, when the pages are
	// known; PageCount is the page count when only that is.
	PageStarts []int
	PageCount  int
	ScanPages  int
	Truncated  bool
}

// apply fills in a source's row from what reading it found.
func (t docText) apply(doc *store.ProjectDoc) {
	doc.TextSize, doc.Tokens, doc.Truncated, doc.ScanPages = int64(len(t.Text)), rag.EstimateTokens(t.Text), t.Truncated, t.ScanPages
	doc.PageStarts, doc.Pages = t.PageStarts, len(t.PageStarts)
	if doc.Pages == 0 {
		doc.Pages = t.PageCount
	}
	doc.Error, doc.Reason = "", ""
	switch {
	case strings.TrimSpace(t.Text) != "":
		doc.Status = store.DocReady
	case isPDF(doc.Name, doc.Mime):
		doc.Status, doc.Error = store.DocScan, "It has no text layer: its pages are scanned images, which aren't read yet."
	default:
		doc.Status, doc.Error = store.DocError, "There's no text in it."
	}
}

// Received is an upload copied into a temporary file in the folder.
type Received struct {
	Tmp  string
	sha  string
	size int64
	head []byte
}

type headBuf struct{ b []byte }

func (h *headBuf) Write(p []byte) (int, error) {
	if n := docHeadBytes - len(h.b); n > 0 {
		h.b = append(h.b, p[:min(n, len(p))]...)
	}
	return len(p), nil
}

// Receive copies an upload into the folder, hashing it on the way.
func (d *DocService) Receive(r io.Reader) (Received, error) {
	f, err := os.CreateTemp(d.Dir, ".upload-*")
	if err != nil {
		return Received{}, err
	}
	h, head := sha256.New(), &headBuf{}
	n, err := io.Copy(io.MultiWriter(f, h, head), io.LimitReader(r, MaxDocBytes+1))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil && n > MaxDocBytes {
		err = store.ErrQuota{Msg: fmt.Sprintf("it is over %d MB; add a smaller file", MaxDocBytes>>20)}
	}
	if err == nil && n == 0 {
		err = errors.New("the file is empty")
	}
	if err != nil {
		os.Remove(f.Name())
		return Received{}, err
	}
	return Received{Tmp: f.Name(), sha: hex.EncodeToString(h.Sum(nil)), size: n, head: head.b}, nil
}

func (rc Received) Discard() {
	if rc.Tmp != "" {
		os.Remove(rc.Tmp)
	}
}

// DocUpload is what came with a file.
type DocUpload struct {
	ProjectID string
	Name      string
	Mime      string
	// Text is the browser's text, when it read the document itself; Pages
	// is its page count.
	Text  *string
	Pages int
}

// ErrNeedsText is a document the server can't read: no Tika, and the
// browser sent no text.
type ErrNeedsText struct{ name string }

func (e ErrNeedsText) Error() string {
	return fmt.Sprintf("this server has no Tika to read %s; add it from a browser, which reads it itself", e.name)
}

// Add stores an upload as a new source of its project. A text type, or a
// document whose text the browser sent, is ready at once; the rest is read in
// the background.
func (d *DocService) Add(up DocUpload, rc Received) (store.ProjectDoc, error) {
	defer rc.Discard()
	name := store.CleanDocName(up.Name)
	doc := store.ProjectDoc{ID: store.NewID(), ProjectID: up.ProjectID, Name: name, Mime: docMime(name, up.Mime), Size: rc.size, SHA256: rc.sha, Checked: true, Status: store.DocReading}
	var text docText
	switch {
	case up.Text != nil:
		doc.Extract = DocExtractBrowser
		text = browserDocText(*up.Text, doc.Name, doc.Mime, up.Pages)
		text.apply(&doc)
	case isTextDoc(name, doc.Mime, rc.head):
		doc.Extract = DocExtractText
		data, err := os.ReadFile(rc.Tmp)
		if err != nil {
			return store.ProjectDoc{}, err
		}
		text = textDocText(data, doc.Name, doc.Mime)
		text.apply(&doc)
	case strings.HasPrefix(doc.Mime, "image/"):
		return store.ProjectDoc{}, errors.New("pictures can't be sources yet: add documents or text files")
	case d.tika != nil:
		doc.Extract = DocExtractTika
	default:
		return store.ProjectDoc{}, ErrNeedsText{name}
	}
	d.files.Lock()
	defer d.files.Unlock()
	if doc.Status == store.DocReady {
		if err := writeDocFile(d.TextPath(doc.SHA256, doc.ID), []byte(text.Text)); err != nil {
			return store.ProjectDoc{}, err
		}
	}
	orig := d.OriginalPath(doc.SHA256)
	if err := os.MkdirAll(filepath.Dir(orig), 0o700); err != nil {
		return store.ProjectDoc{}, err
	}
	if _, err := os.Stat(orig); err != nil {
		if err := os.Rename(rc.Tmp, orig); err != nil {
			os.Remove(d.TextPath(doc.SHA256, doc.ID))
			return store.ProjectDoc{}, err
		}
	}
	saved, err := d.Store.AddDoc(doc, d.Conf.Quota())
	if err != nil {
		d.dropFiles([]store.DocFile{{ID: doc.ID, SHA256: doc.SHA256}})
		return store.ProjectDoc{}, err
	}
	saved.PageStarts = doc.PageStarts
	switch saved.Status {
	case store.DocReading:
		d.enqueue(saved.ID)
	case store.DocReady:
		d.textReady(saved)
	}
	return saved, nil
}

// SetBrowserText takes the browser's text for a source the server couldn't
// read (Tika was down).
func (d *DocService) SetBrowserText(doc store.ProjectDoc, text string, pages int) (store.ProjectDoc, error) {
	if doc.Status != store.DocError {
		return doc, errors.New("only a source that couldn't be read takes the browser's text")
	}
	doc.Extract = DocExtractBrowser
	t := browserDocText(text, doc.Name, doc.Mime, pages)
	t.apply(&doc)
	if err := d.saveText(doc, t); err != nil {
		return doc, err
	}
	return d.Store.GetDoc(doc.ID)
}

// saveText writes a source's text and its row; a source deleted meanwhile
// leaves no file behind.
func (d *DocService) saveText(doc store.ProjectDoc, t docText) error {
	d.files.Lock()
	defer d.files.Unlock()
	p := d.TextPath(doc.SHA256, doc.ID)
	if doc.Status == store.DocReady {
		if err := writeDocFile(p, []byte(t.Text)); err != nil {
			return err
		}
	}
	if err := d.Store.SetDocText(doc); err != nil {
		os.Remove(p)
		return err
	}
	if doc.Status == store.DocReady {
		d.textReady(doc)
	}
	return nil
}

// textReady is where a source's reading ends: its text is stored and
// answers can use it, so it goes into the search index and waits for its
// summary.
func (d *DocService) textReady(doc store.ProjectDoc) {
	d.QueueIndex(doc)
	d.Sum.Kick()
}

// RemoveDoc deletes a source and its files.
func (d *DocService) RemoveDoc(id string) error {
	d.files.Lock()
	defer d.files.Unlock()
	f, err := d.Store.DeleteDoc(id)
	if err != nil {
		return err
	}
	d.dropFiles([]store.DocFile{f})
	return nil
}

// RemoveProject deletes a project, its sources and their files; its chats
// go back to the chat list, or with deleteChats are deleted too.
func (d *DocService) RemoveProject(id string, deleteChats bool) (int, error) {
	d.files.Lock()
	defer d.files.Unlock()
	files, n, err := d.Store.DeleteProject(id, deleteChats)
	if err != nil {
		return 0, err
	}
	d.dropFiles(files)
	d.Evals.forget(id)
	return n, nil
}

// dropFiles removes sources' texts and index rows, and their originals once
// no source names them. d.files is held.
func (d *DocService) dropFiles(files []store.DocFile) {
	if d.Rag != nil {
		ids := make([]string, len(files))
		for i, f := range files {
			ids[i] = f.ID
		}
		if err := d.Rag.Forget(ids...); err != nil {
			log.Printf("docs: dropping sources from the search index: %v", err)
		}
	}
	for _, f := range files {
		if !ShaRe.MatchString(f.SHA256) {
			continue
		}
		d.tokens.forget(f.ID)
		os.Remove(d.TextPath(f.SHA256, f.ID))
		if used, err := d.Store.ShaInUse(f.SHA256); err == nil && !used {
			os.Remove(d.OriginalPath(f.SHA256))
		}
	}
}

// Sweep removes files and index rows no source names: after an account
// (and its projects) is removed, and at start for what a crash left.
func (d *DocService) Sweep() {
	d.SweepFiles(false)
	d.Reconcile()
}

var DocTextFileRe = regexp.MustCompile(`^([0-9a-f]{64})-([0-9a-f]{18})\.txt$`)

func (d *DocService) SweepFiles(boot bool) {
	d.files.Lock()
	defer d.files.Unlock()
	shas, ids, err := d.Store.DocFilesInUse()
	if err != nil {
		log.Printf("docs: sweeping files: %v", err)
		return
	}
	stale := func(e os.DirEntry) bool {
		if boot {
			return true
		}
		fi, err := e.Info()
		return err == nil && time.Since(fi.ModTime()) > time.Hour
	}
	top, _ := os.ReadDir(d.Dir)
	for _, e := range top {
		if strings.HasPrefix(e.Name(), ".upload-") && stale(e) {
			os.Remove(filepath.Join(d.Dir, e.Name()))
		}
		if !e.IsDir() || len(e.Name()) != 2 {
			continue
		}
		sub := filepath.Join(d.Dir, e.Name())
		files, _ := os.ReadDir(sub)
		for _, f := range files {
			n := f.Name()
			switch m := DocTextFileRe.FindStringSubmatch(n); {
			case ShaRe.MatchString(n):
				if !shas[n] {
					os.Remove(filepath.Join(sub, n))
				}
			case m != nil:
				if !ids[m[2]] {
					os.Remove(filepath.Join(sub, n))
				}
			case strings.HasPrefix(n, ".tmp-") && stale(f):
				os.Remove(filepath.Join(sub, n))
			}
		}
	}
}

// writeDocFile writes a file whole or not at all, readable only by us.
func writeDocFile(p string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(p), ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, p)
}

// Text returns a ready source's text.
func (d *DocService) Text(doc store.ProjectDoc) (string, error) {
	if doc.Status != store.DocReady || !ShaRe.MatchString(doc.SHA256) {
		return "", errors.New("this source has no text")
	}
	b, err := os.ReadFile(d.TextPath(doc.SHA256, doc.ID))
	if err != nil {
		return "", errors.New("this source's text is missing on the server")
	}
	return string(b), nil
}

func (d *DocService) enqueue(id string) {
	d.mu.Lock()
	if !d.queued[id] {
		d.queued[id] = true
		d.queue = append(d.queue, id)
	}
	d.mu.Unlock()
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

func (d *DocService) next() (string, bool) {
	for {
		d.mu.Lock()
		if len(d.queue) > 0 {
			id := d.queue[0]
			d.queue = d.queue[1:]
			delete(d.queued, id)
			more := len(d.queue) > 0
			d.mu.Unlock()
			if more {
				select {
				case d.wake <- struct{}{}:
				default:
				}
			}
			return id, true
		}
		d.mu.Unlock()
		select {
		case <-d.wake:
		case <-d.ctx.Done():
			return "", false
		}
	}
}

func (d *DocService) worker() {
	defer d.wg.Done()
	for {
		id, ok := d.next()
		if !ok {
			return
		}
		d.read(id)
	}
}

// read reads one source and records the outcome.
func (d *DocService) read(id string) {
	doc, err := d.Store.GetDoc(id)
	if err != nil || doc.Status != store.DocReading || !ShaRe.MatchString(doc.SHA256) {
		return
	}
	var t docText
	data, err := os.ReadFile(d.OriginalPath(doc.SHA256))
	if err != nil {
		err = errors.New("its file is missing on the server; remove it and add it again")
	} else {
		switch doc.Extract {
		case DocExtractText:
			t = textDocText(data, doc.Name, doc.Mime)
		case DocExtractTika:
			if d.tika == nil {
				err = &tika.ExtractError{Reason: "unreachable", Msg: "Tika isn't set up on this server anymore."}
			} else {
				t, err = d.tikaDocText(data, doc)
			}
		default:
			err = errors.New("nothing on the server can read it")
		}
	}
	if d.ctx.Err() != nil {
		return
	}
	if err != nil {
		doc.Status, doc.Error, doc.Reason = store.DocError, err.Error(), ""
		var ee *tika.ExtractError
		if errors.As(err, &ee) {
			doc.Error, doc.Reason = ee.Msg, ee.Reason
		}
		if err := d.Store.SetDocText(doc); err != nil && !errors.Is(err, store.ErrDocNotFound) {
			log.Printf("docs: %s: %v", doc.ID, err)
		}
		return
	}
	t.apply(&doc)
	if err := d.saveText(doc, t); err != nil && !errors.Is(err, store.ErrDocNotFound) {
		log.Printf("docs: %s: %v", doc.ID, err)
	}
}

// tikaDocText reads a document with Tika: a PDF page by page, anything else
// whole.
func (d *DocService) tikaDocText(data []byte, doc store.ProjectDoc) (docText, error) {
	if isPDF(doc.Name, doc.Mime) {
		pages, res, err := d.tika.ExtractPages(d.ctx, data, doc.Name)
		if err != nil {
			return docText{}, err
		}
		t := joinPages(pages, true)
		t.Truncated = t.Truncated || res.Truncated
		if t.PageStarts == nil {
			t.PageCount = res.Pages
		}
		return t, nil
	}
	res, err := d.tika.Extract(d.ctx, data, doc.Name, doc.Mime)
	if err != nil {
		return docText{}, err
	}
	return docText{Text: res.Text, PageCount: res.Pages, Truncated: res.Truncated}, nil
}

// joinPages makes one text of a document's pages, noting where each starts
// and which are scans. It keeps at most maxDocTextBytes.
func joinPages(pages []string, pdf bool) docText {
	var t docText
	var b strings.Builder
	limit := tika.MaxDocTextBytes - len(tika.DocCutNote)
	for i, p := range pages {
		p, _ = tika.CleanDocText(p, pdf)
		if visibleChars(p) < scanPageChars {
			t.ScanPages++
		}
		sep := ""
		if i > 0 {
			sep = "\n\n"
		}
		if b.Len()+len(sep)+len(p) > limit {
			if room := limit - b.Len() - len(sep); room > 0 {
				b.WriteString(sep)
				t.PageStarts = append(t.PageStarts, b.Len())
				b.WriteString(strings.TrimRight(textx.CutUTF8(p, room), " \t\n"))
			}
			b.WriteString(tika.DocCutNote)
			t.Truncated = true
			break
		}
		b.WriteString(sep)
		t.PageStarts = append(t.PageStarts, b.Len())
		b.WriteString(p)
	}
	t.Text = b.String()
	if strings.TrimSpace(t.Text) == "" || (t.ScanPages == len(pages) && !t.Truncated) {
		t.Text, t.PageCount, t.PageStarts = "", len(pages), nil
	}
	return t
}

func visibleChars(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			n++
		}
	}
	return n
}

// pageMarkRe is how the browser's PDF reader (docread.js) starts each page
// of a document with more than one.
var pageMarkRe = regexp.MustCompile(`(?m)^\[Page (\d+)\]$`)

// splitPageMarks splits the browser's text of a PDF at its page marks, when
// they run 1, 2, 3… from the start; nil otherwise.
func splitPageMarks(text string) []string {
	locs := pageMarkRe.FindAllStringSubmatchIndex(text, -1)
	if len(locs) < 2 || strings.TrimSpace(text[:locs[0][0]]) != "" {
		return nil
	}
	pages := make([]string, 0, len(locs))
	for i, l := range locs {
		if n, err := strconv.Atoi(text[l[2]:l[3]]); err != nil || n != i+1 {
			return nil
		}
		end := len(text)
		if i+1 < len(locs) {
			end = locs[i+1][0]
		}
		pages = append(pages, text[l[1]:end])
	}
	return pages
}

// browserDocText is the text the browser read, cleaned like Tika's.
func browserDocText(text, name, mime string, pages int) docText {
	// A browser sends a form's text with CRLF line breaks.
	text = strings.ReplaceAll(text, "\r\n", "\n")
	pdf := isPDF(name, mime)
	if pdf {
		if ps := splitPageMarks(text); ps != nil {
			return joinPages(ps, true)
		}
		if pages == 1 {
			return joinPages([]string{text}, true)
		}
	}
	clean, cut := tika.CleanDocText(text, pdf)
	return docText{Text: clean, PageCount: max(pages, 0), Truncated: cut}
}

// textExts are files read here as text.
var textExts = map[string]bool{
	".txt": true, ".text": true, ".md": true, ".markdown": true, ".mdown": true, ".rst": true, ".adoc": true, ".asciidoc": true, ".org": true, ".tex": true, ".bib": true,
	".csv": true, ".tsv": true, ".json": true, ".jsonl": true, ".ndjson": true, ".yaml": true, ".yml": true, ".toml": true, ".ini": true, ".cfg": true, ".conf": true, ".env": true,
	".log": true, ".xml": true, ".html": true, ".htm": true, ".xhtml": true, ".srt": true, ".vtt": true, ".sql": true, ".ipynb": true,
	".sh": true, ".bash": true, ".zsh": true, ".ps1": true, ".bat": true, ".py": true, ".go": true, ".js": true, ".mjs": true, ".cjs": true, ".ts": true, ".tsx": true, ".jsx": true,
	".java": true, ".kt": true, ".kts": true, ".scala": true, ".c": true, ".h": true, ".cc": true, ".cpp": true, ".hpp": true, ".cs": true, ".rs": true, ".rb": true, ".php": true,
	".swift": true, ".m": true, ".lua": true, ".pl": true, ".r": true, ".jl": true, ".dart": true, ".zig": true, ".ex": true, ".exs": true, ".erl": true, ".hs": true, ".clj": true,
	".ml": true, ".css": true, ".scss": true, ".less": true, ".vue": true, ".svelte": true, ".proto": true, ".graphql": true, ".gradle": true, ".cmake": true, ".mk": true,
}

// binaryDocExts are documents only Tika or the browser reads, whatever
// their first bytes look like.
var binaryDocExts = map[string]bool{
	".pdf": true, ".doc": true, ".docx": true, ".docm": true, ".dot": true, ".dotx": true, ".dotm": true, ".xls": true, ".xlsx": true, ".xlsm": true, ".xlsb": true,
	".xltx": true, ".ppt": true, ".pptx": true, ".pptm": true, ".pps": true, ".ppsx": true, ".ppsm": true, ".pot": true, ".potx": true, ".odt": true, ".ott": true,
	".ods": true, ".ots": true, ".odp": true, ".otp": true, ".odg": true, ".rtf": true, ".epub": true, ".msg": true, ".eml": true, ".mbox": true, ".numbers": true,
	".pages": true, ".key": true, ".xps": true, ".oxps": true, ".vsd": true, ".vsdx": true, ".pub": true, ".one": true, ".chm": true, ".mobi": true, ".djvu": true,
	".wpd": true, ".wps": true, ".fb2": true, ".zip": true, ".7z": true, ".rar": true, ".tar": true, ".gz": true, ".tgz": true, ".bz2": true, ".xz": true,
}

// isTextDoc reports whether a file is read here: a known text type, or a
// file of no known document type whose start is text.
func isTextDoc(name, mime string, head []byte) bool {
	ext := strings.ToLower(path.Ext(name))
	utf16 := bytes.HasPrefix(head, []byte{0xFF, 0xFE}) || bytes.HasPrefix(head, []byte{0xFE, 0xFF})
	binary := !utf16 && bytes.IndexByte(head, 0) >= 0
	switch {
	case textExts[ext]:
		return !binary
	case binaryDocExts[ext]:
		return false
	}
	m := tika.MediaType(mime)
	if strings.HasPrefix(m, "text/") || webtools.TextType(m) {
		return !binary
	}
	return (m == "" || m == "application/octet-stream") && !binary && (utf16 || validUTF8Start(head))
}

// validUTF8Start is utf8.Valid for the start of a file, which may end
// inside a character.
func validUTF8Start(b []byte) bool {
	for cut := 0; cut < 4 && cut <= len(b); cut++ {
		if utf8.Valid(b[:len(b)-cut]) {
			return true
		}
	}
	return false
}

func isHTMLDoc(name, mime string) bool {
	switch strings.ToLower(path.Ext(name)) {
	case ".html", ".htm", ".xhtml":
		return true
	}
	return tika.MediaType(mime) == "text/html" || tika.MediaType(mime) == "application/xhtml+xml"
}

// textDocText reads a text file: its charset from a byte order mark or an
// HTML meta tag, else UTF-8 when it is, else windows-1252; HTML becomes
// Markdown.
func textDocText(data []byte, name, mime string) docText {
	ctype := mime
	if !strings.HasPrefix(tika.MediaType(mime), "text/") {
		ctype = "text/plain"
	}
	s := webtools.DecodeText(data, ctype)
	if isHTMLDoc(name, mime) {
		s = htmlmd.PageMarkdown(webtools.SlimHTML(s), "")
	}
	text, cut := tika.CleanDocText(s, false)
	return docText{Text: text, Truncated: cut}
}

func isPDF(name, mime string) bool {
	return tika.MediaType(mime) == "application/pdf" || strings.EqualFold(path.Ext(name), ".pdf")
}

// docMime is an upload's type: what the browser said, else from the name.
func docMime(name, mime string) string {
	m := tika.MediaType(mime)
	if m != "" && m != "application/octet-stream" && strings.Contains(m, "/") {
		return m
	}
	switch strings.ToLower(path.Ext(name)) {
	case ".pdf":
		return "application/pdf"
	case ".md", ".markdown":
		return "text/markdown"
	case ".html", ".htm":
		return "text/html"
	case ".csv":
		return "text/csv"
	case ".txt":
		return "text/plain"
	}
	return "application/octet-stream"
}

// DocPage is one page of a source's text, for the viewer; N is 0 when the
// source has no pages. Start is where Text begins in the source's text (in
// bytes), so the viewer can find a cited passage's range.
type DocPage struct {
	N     int    `json:"n"`
	Start int    `json:"start"`
	Text  string `json:"text"`
}

// SplitDocPages cuts a text at its page starts.
func SplitDocPages(text string, starts []int) []DocPage {
	ok := len(starts) > 0 && starts[0] >= 0
	for i := 1; ok && i < len(starts); i++ {
		ok = starts[i] >= starts[i-1]
	}
	if !ok || starts[len(starts)-1] > len(text) {
		return []DocPage{{Text: text}}
	}
	out := make([]DocPage, len(starts))
	for i, s := range starts {
		end := len(text)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		raw := text[s:end]
		lead := len(raw) - len(strings.TrimLeftFunc(raw, unicode.IsSpace))
		out[i] = DocPage{N: i + 1, Start: s + lead, Text: strings.TrimSpace(raw)}
	}
	return out
}

const MaxDocBytes = 32 << 20
