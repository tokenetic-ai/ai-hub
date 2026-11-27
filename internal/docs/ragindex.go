package docs

import (
	"errors"
	"fmt"
	"log"
	"path"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/tika"
)

// The search index's worker: one goroutine indexes sources one at a time
// from rag.db's queue, which survives restarts. A source joins the queue
// when its text is ready (textReady), it is renamed (its name is in every
// chunk's head), its summary is written, its passages' descriptions are
// complete, or its project's summaries or descriptions are turned on or off
// (they are its chunks' search context), and at start when the index lacks
// it, failed on it, or holds an older version (reconcile). Removing a source, a project or an account drops its rows
// (dropFiles, sweep).

// indexRetry is how long the worker waits after an error that left the
// queue as it was (the databases busy or failing).
var indexRetry = 5 * time.Second

func (d *DocService) startIndex() {
	if d.Rag == nil {
		return
	}
	d.Reconcile()
	d.wg.Add(1)
	go d.indexWorker()
	if d.Vec == nil {
		return
	}
	model := d.Vec.Emb.ModelID()
	n, err := d.Rag.UseEmbedModel(model)
	switch {
	case err != nil:
		log.Printf("docs: the search index can't switch to the embedder %s: %v", model, err)
	case n > 0:
		log.Printf("docs: the embedder is now %s: embedding %d passages again; until a project's are done, its search is keyword only", model, n)
		d.events.Add(supervisor.EvConfig, config.DocEmbedderName, fmt.Sprintf("Docs: new embedder %s, embedding %d passages again (keyword search until done)", strings.SplitN(model, "@", 2)[0], n))
	}
	d.wg.Add(1)
	go d.embedWorker(d.Vec)
}

func (d *DocService) wakeIndex() {
	select {
	case d.idxWake <- struct{}{}:
	default:
	}
}

func (d *DocService) indexWorker() {
	defer d.wg.Done()
	for d.ctx.Err() == nil {
		id, at, ok := d.Rag.Next()
		if !ok {
			select {
			case <-d.idxWake:
			case <-d.ctx.Done():
			}
			continue
		}
		if !d.indexOne(id, at) {
			select {
			case <-time.After(indexRetry):
			case <-d.ctx.Done():
			}
		}
	}
}

// indexOne indexes a queued source. It is false when the queue couldn't be
// moved on.
func (d *DocService) indexOne(id string, at int64) bool {
	doc, err := d.Store.GetDoc(id)
	switch {
	case errors.Is(err, store.ErrDocNotFound), err == nil && doc.Status != store.DocReady:
		return d.Rag.Forget(id) == nil
	case err != nil:
		log.Printf("docs: indexing %s: %v", id, err)
		return false
	}
	sw, err := d.Store.ProjectSwitches(doc.ProjectID)
	switch {
	case errors.Is(err, store.ErrProjectNotFound):
		return d.Rag.Forget(id) == nil
	case err != nil:
		log.Printf("docs: indexing %s: %v", id, err)
		return false
	}
	ctx := docSearchCtx(doc, sw.Summaries)
	text, err := d.Text(doc)
	if err != nil {
		return d.Rag.Fail(id, at, rag.IndexSig(doc, ctx, ""), err.Error()) == nil
	}
	d.Rag.SetProgress(id, 0, 1)
	defer d.Rag.SetProgress("", 0, 0)
	chunks := rag.ChunkText(text, doc.PageStarts, rag.ChunkOpts{Table: isTableDoc(doc)}, d.ChunkSize)
	for i := range chunks {
		chunks[i].Ctx = ctx
	}
	// The passages' own descriptions, all or none.
	sig := rag.IndexSig(doc, ctx, d.passageCtx(doc, sw.Contexts, chunks))
	stored, err := d.Rag.Store(doc, sig, at, chunks)
	if err != nil {
		log.Printf("docs: indexing %s: %v", id, err)
		return d.Rag.Fail(id, at, sig, "the index couldn't be written: "+err.Error()) == nil
	}
	if stored && d.Rag.Vectors != nil {
		if err := d.Rag.Vectors.Add(d.ctx, id); err != nil && d.ctx.Err() == nil {
			log.Printf("docs: embedding %s: %v", id, err)
		}
	}
	return true
}

// isTableDoc is a source whose lines are table rows (CSV, TSV).
func isTableDoc(doc store.ProjectDoc) bool {
	switch tika.MediaType(doc.Mime) {
	case "text/csv", "text/tab-separated-values":
		return true
	}
	switch strings.ToLower(path.Ext(doc.Name)) {
	case ".csv", ".tsv":
		return true
	}
	return false
}

// docSearchCtx is what a source's chunks are searched with besides their
// own text: its summary, while its project's summaries are on.
func docSearchCtx(doc store.ProjectDoc, summariesOn bool) string {
	if !summariesOn {
		return ""
	}
	return rag.SearchContext(doc.Summary)
}

// needsIndex: a read source the index lacks, failed on, or holds as made
// from something else (indexSig, with the project's switches sw).
func (d *DocService) needsIndex(doc store.ProjectDoc, st rag.RagDocState, have bool, sw store.SearchSwitches) bool {
	return !have || st.State == rag.IdxError || (st.State == rag.IdxReady && st.Sig != rag.IndexSig(doc, docSearchCtx(doc, sw.Summaries), d.docPassageSig(doc, sw.Contexts)))
}

// Reconcile brings the index in line with the sources: it queues the read
// sources it lacks, failed on or holds in an older version, and drops what
// no source has anymore.
func (d *DocService) Reconcile() {
	if d.Rag == nil {
		return
	}
	ready, err := d.Store.DocsWithStatus(store.DocReady)
	if err != nil {
		log.Printf("docs: checking the search index: %v", err)
		return
	}
	on, err := d.Store.SwitchProjects()
	if err != nil {
		log.Printf("docs: checking the search index: %v", err)
		return
	}
	states, err := d.Rag.States("")
	if err != nil {
		log.Printf("docs: checking the search index: %v", err)
		return
	}
	want := map[string]bool{}
	var queue []store.ProjectDoc
	for _, doc := range ready {
		want[doc.ID] = true
		st, ok := states[doc.ID]
		if d.needsIndex(doc, st, ok, on[doc.ProjectID]) {
			queue = append(queue, doc)
		}
	}
	var drop []string
	for id := range states {
		if !want[id] {
			drop = append(drop, id)
		}
	}
	if err := d.Rag.Forget(drop...); err != nil {
		log.Printf("docs: search index: %v", err)
	}
	if err := d.Rag.Queue(queue...); err != nil {
		log.Printf("docs: search index: %v", err)
	}
	if len(queue) > 0 {
		log.Printf("docs: %d sources to index", len(queue))
	}
	d.wakeIndex()
}

// QueueIndex puts a source in the index queue.
func (d *DocService) QueueIndex(doc store.ProjectDoc) {
	if d.Rag == nil || doc.Status != store.DocReady {
		return
	}
	if err := d.Rag.Queue(doc); err != nil {
		log.Printf("docs: queueing %s for the search index: %v", doc.ID, err)
		return
	}
	d.wakeIndex()
}

// ReindexProject queues a project's indexed sources whose rows its
// settings now make differently: its summaries or its passages'
// descriptions switched on or off.
func (d *DocService) ReindexProject(projectID string) {
	if d == nil || d.Rag == nil {
		return
	}
	on, err := d.Store.ProjectSwitches(projectID)
	if err != nil {
		return
	}
	docs, err := d.Store.ProjectDocs(projectID)
	if err != nil {
		log.Printf("docs: re-indexing project %s: %v", projectID, err)
		return
	}
	states, err := d.Rag.States(projectID)
	if err != nil {
		log.Printf("docs: re-indexing project %s: %v", projectID, err)
		return
	}
	var queue []store.ProjectDoc
	for _, doc := range docs {
		if st, ok := states[doc.ID]; ok && doc.Status == store.DocReady && st.State == rag.IdxReady && d.needsIndex(doc, st, ok, on) {
			queue = append(queue, doc)
		}
	}
	if err := d.Rag.Queue(queue...); err != nil {
		log.Printf("docs: re-indexing project %s: %v", projectID, err)
		return
	}
	d.wakeIndex()
}

// RebuildIndex empties the index and queues every read source again.
func (d *DocService) RebuildIndex() (int, error) {
	if err := d.Rag.Reset(); err != nil {
		return 0, err
	}
	ready, err := d.Store.DocsWithStatus(store.DocReady)
	if err != nil {
		return 0, err
	}
	if err := d.Rag.Queue(ready...); err != nil {
		return 0, err
	}
	d.wakeIndex()
	return len(ready), nil
}

// WithIndex fills in how far the index is with each read source.
func (d *DocService) WithIndex(projectID string, docs []store.ProjectDoc) {
	if d == nil || d.Rag == nil {
		return
	}
	states, err := d.Rag.States(projectID)
	if err != nil {
		return
	}
	for i := range docs {
		if docs[i].Status != store.DocReady {
			continue
		}
		st, ok := states[docs[i].ID]
		if !ok {
			docs[i].Index = rag.IdxQueued
			continue
		}
		docs[i].Index, docs[i].IndexPct, docs[i].IndexError = st.State, st.Pct, st.Error
	}
}

func (d *DocService) WithIndexOne(doc store.ProjectDoc) store.ProjectDoc {
	docs := []store.ProjectDoc{doc}
	d.WithIndex(doc.ProjectID, docs)
	return docs[0]
}

// DocsIndexStatus is GET /api/docs/index (admins).
type DocsIndexStatus struct {
	rag.RagStats
	Indexing string `json:"indexing,omitempty"` // the source being indexed
	// Models are the embedder and the reranker, when set.
	Models []DocModelStatus `json:"models"`
	// EmbedWait is why passages wait for their vectors, when they do.
	EmbedWait string `json:"embed_wait,omitempty"`
}
