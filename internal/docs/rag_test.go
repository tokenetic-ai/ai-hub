package docs

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/fakes"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// wordSize counts tokens as words, so the fixtures' sizes are easy to see.
var wordSize = rag.ChunkSize{Target: 40, Min: 10, Count: func(s string) int { return len(strings.Fields(s)) }}

// checkChunks holds every chunker's promises: in order, no overlap, the text
// exactly text[Start:End], every non-space byte in a chunk, the pages of
// both ends right, the size within the budget.
func checkChunks(t *testing.T, name, text string, starts []int, chunks []rag.RagChunk, size rag.ChunkSize) {
	t.Helper()
	covered := make([]bool, len(text))
	prev := 0
	for i, c := range chunks {
		switch {
		case c.Seq != i:
			t.Errorf("%s: chunk %d has seq %d", name, i, c.Seq)
		case c.Start < prev || c.End <= c.Start || c.End > len(text):
			t.Fatalf("%s: chunk %d spans %d-%d after %d (text %d)", name, i, c.Start, c.End, prev, len(text))
		case text[c.Start:c.End] != c.Text:
			t.Errorf("%s: chunk %d's text isn't text[%d:%d]", name, i, c.Start, c.End)
		case c.Page != rag.PageOf(starts, c.Start) || c.PageTo != rag.PageOf(starts, c.End-1):
			t.Errorf("%s: chunk %d pages %d-%d, want %d-%d", name, i, c.Page, c.PageTo, rag.PageOf(starts, c.Start), rag.PageOf(starts, c.End-1))
		case c.Tokens > size.Target+size.Min:
			t.Errorf("%s: chunk %d has %d tokens (budget %d+%d): %q", name, i, c.Tokens, size.Target, size.Min, textx.CutRunes(c.Text, 80))
		}
		for k := c.Start; k < c.End; k++ {
			covered[k] = true
		}
		prev = c.End
	}
	for k, r := range text {
		if !covered[k] && !unicode.IsSpace(r) {
			t.Fatalf("%s: byte %d (%q) is in no chunk", name, k, text[k:min(k+20, len(text))])
		}
	}
}

func repeatWord(n int, w string) string { return strings.TrimSpace(strings.Repeat(w+" ", n)) }

func TestChunkerOnFixtureDocuments(t *testing.T) {
	var table strings.Builder
	table.WriteString("| Name | Value |\n|---|---|\n")
	for i := range 30 {
		fmt.Fprintf(&table, "| row %d | %d |\n", i, i*7)
	}
	md := "# Guide\n\nIntro paragraph with some words here.\n\n## Install\n\n### ROCm\n\n" + fillSentences(25, "kernel") +
		"\n\n## Tables\n\n" + table.String() + "\n## Code\n\n```go\nfunc main() {\n\tprintln(\"hi\")\n\tfor i := range 10 {\n\t\tfmt.Println(i, \"and more words\")\n\t}\n}\n```\n\n## Tiny\n\nOne line.\n\n## Tiny two\n\nAnother line.\n\nSetext Title\n============\n\nFinal words.\n"
	chunks := rag.ChunkText(md, nil, rag.ChunkOpts{}, wordSize)
	checkChunks(t, "markdown", md, nil, chunks, wordSize)
	find := func(s string) rag.RagChunk {
		t.Helper()
		for _, c := range chunks {
			if strings.Contains(c.Text, s) {
				return c
			}
		}
		t.Fatalf("no chunk has %q", s)
		return rag.RagChunk{}
	}
	if c := find("kernel number 3 "); c.Section != "Guide › Install › ROCm" {
		t.Errorf("long paragraph's section: %q", c.Section)
	}
	if c := find("func main"); c.Section != "Guide › Code" || !strings.Contains(c.Text, "```go") || !strings.Contains(c.Text, "}\n```") {
		t.Errorf("code block: %q in %q", c.Text, c.Section)
	}
	var rows []rag.RagChunk
	for _, c := range chunks {
		if strings.Contains(c.Text, "| row ") {
			rows = append(rows, c)
		}
	}
	if len(rows) < 3 {
		t.Fatalf("the table wasn't cut: %d pieces", len(rows))
	}
	for i, c := range rows {
		if c.Section != "Guide › Tables" {
			t.Errorf("table piece %d's section %q", i, c.Section)
		}
		if i == 0 {
			if c.Lead != "" || !strings.Contains(c.Text, "| Name | Value |") {
				t.Errorf("first piece: lead %q", c.Lead)
			}
			continue
		}
		if c.Lead != "| Name | Value |\n|---|---|" || strings.Contains(c.Text, "| Name |") {
			t.Errorf("piece %d's lead %q", i, c.Lead)
		}
		if !strings.HasPrefix(c.Text, "| row ") || !strings.HasSuffix(strings.TrimRight(c.Text, "\n"), "|") {
			t.Errorf("piece %d isn't whole rows: %q", i, c.Text)
		}
	}
	if a, b := find("One line."), find("Another line."); a.Seq != b.Seq {
		t.Errorf("two tiny sections weren't merged: %d and %d", a.Seq, b.Seq)
	}
	setext := false
	for _, b := range rag.ChunkBlocks(md, nil, rag.ChunkOpts{}) {
		if b.Kind == rag.BlkHeading && b.Title == "Setext Title" && b.Level == 1 {
			setext = true
		}
	}
	if !setext {
		t.Error("the setext heading wasn't found")
	}

	// Pages: a PDF's text joined from its pages.
	jt := joinPages([]string{"First page. " + fillSentences(12, "alpha"), "Second page.\n\n" + fillSentences(30, "beta"), "Third " + repeatWord(3, "gamma")}, true)
	pchunks := rag.ChunkText(jt.Text, jt.PageStarts, rag.ChunkOpts{}, wordSize)
	checkChunks(t, "pages", jt.Text, jt.PageStarts, pchunks, wordSize)
	if pchunks[0].Page != 1 || pchunks[len(pchunks)-1].PageTo != 3 {
		t.Errorf("pages: first %d, last to %d", pchunks[0].Page, pchunks[len(pchunks)-1].PageTo)
	}
	for _, c := range pchunks {
		if strings.Contains(c.Text, "beta number 20") && c.Page != 2 {
			t.Errorf("beta on page %d", c.Page)
		}
	}

	// A CSV: every row a table row, the header repeated.
	csv := "city,country,people\n"
	for i := range 40 {
		csv += fmt.Sprintf("town %d,land %d,%d\n", i, i%5, i*1000)
	}
	cchunks := rag.ChunkText(csv, nil, rag.ChunkOpts{Table: true}, wordSize)
	checkChunks(t, "csv", csv, nil, cchunks, wordSize)
	if len(cchunks) < 2 || cchunks[1].Lead != "city,country,people" {
		t.Errorf("csv: %d chunks, lead %q", len(cchunks), cchunks[min(1, len(cchunks)-1)].Lead)
	}

	// One paragraph without breaks, a blob without spaces, nothing.
	long := fillSentences(80, "gamma")
	checkChunks(t, "long line", long, nil, rag.ChunkText(long, nil, rag.ChunkOpts{}, wordSize), wordSize)
	blob := strings.Repeat("x", 5000) + " end"
	small := rag.ChunkSize{Target: 300, Min: 50}
	checkChunks(t, "blob", blob, nil, rag.ChunkText(blob, nil, rag.ChunkOpts{}, small), small)
	for _, empty := range []string{"", "\n\n  \n"} {
		if c := rag.ChunkText(empty, nil, rag.ChunkOpts{}, wordSize); len(c) != 0 {
			t.Errorf("%q: %d chunks", empty, len(c))
		}
	}
	tiny := "Just one sentence."
	if c := rag.ChunkText(tiny, nil, rag.ChunkOpts{}, wordSize); len(c) != 1 || c[0].Text != tiny {
		t.Errorf("tiny: %+v", c)
	}

	// The default budget on prose: chunks near 450 estimated tokens.
	var prose strings.Builder
	for i := range 30 {
		fmt.Fprintf(&prose, "## Part %d\n\n%s\n\n", i, fillSentences(40, fmt.Sprintf("topic%d", i)))
	}
	dchunks := rag.ChunkText(prose.String(), nil, rag.ChunkOpts{}, rag.DefaultChunkSize)
	checkChunks(t, "prose", prose.String(), nil, dchunks, rag.DefaultChunkSize)
	if len(dchunks) < 20 {
		t.Errorf("prose: only %d chunks", len(dchunks))
	}
}

func openTestRAG(t *testing.T) *rag.RagIndex {
	t.Helper()
	x, err := rag.OpenRAG(filepath.Join(t.TempDir(), "rag.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { x.Close() })
	return x
}

// indexText puts a source's text in the index as the worker would.
func indexText(t *testing.T, x *rag.RagIndex, doc store.ProjectDoc, text string, size rag.ChunkSize) []rag.RagChunk {
	t.Helper()
	if err := x.Queue(doc); err != nil {
		t.Fatal(err)
	}
	var at int64
	if err := x.Db.QueryRow(`SELECT queued_at FROM indexed WHERE doc_id = ?`, doc.ID).Scan(&at); err != nil {
		t.Fatal(err)
	}
	chunks := rag.ChunkText(text, doc.PageStarts, rag.ChunkOpts{}, size)
	if ok, err := x.Store(doc, rag.IndexSig(doc, "", ""), at, chunks); err != nil || !ok {
		t.Fatalf("store %s: %v %v", doc.ID, ok, err)
	}
	return chunks
}

func TestIndexQueueSurvivesARestart(t *testing.T) {
	chatStore, _ := newTestStore(t)
	p, _ := chatStore.CreateProject("", "P")
	conf := config.DocsConf{Enabled: true}
	ds, err := NewDocService(conf, chatStore, nil)
	if err != nil {
		t.Fatal(err)
	}
	add := func(ds *DocService, name, text string) store.ProjectDoc {
		t.Helper()
		rc, err := ds.Receive(strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		d, err := ds.Add(DocUpload{ProjectID: p.ID, Name: name, Mime: "text/markdown"}, rc)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	// Added while the worker isn't running: queued in rag.db, then the
	// service stops.
	d1 := add(ds, "one.md", "# One\n\n"+fillSentences(40, "harbour"))
	d2 := add(ds, "two.md", "# Two\n\n"+fillSentences(40, "lighthouse"))
	st, _ := ds.Rag.States(p.ID)
	if st[d1.ID].State != rag.IdxQueued || st[d2.ID].State != rag.IdxQueued {
		t.Fatalf("before the restart: %+v", st)
	}
	ds.Close()

	waitIndexed := func(ds *DocService, ids ...string) {
		t.Helper()
		fakes.WaitFor(t, 10*time.Second, "the sources indexed", func() bool {
			st, _ := ds.Rag.States(p.ID)
			for _, id := range ids {
				if st[id].State != rag.IdxReady {
					return false
				}
			}
			return true
		})
	}
	ds2, _ := NewDocService(conf, chatStore, nil)
	ds2.Start()
	waitIndexed(ds2, d1.ID, d2.ID)
	hits, err := ds2.Rag.Keyword(rag.RagTerms("lighthouse"), rag.RagScope{ProjectID: p.ID, Docs: []string{d1.ID, d2.ID}}, 10, true)
	if err != nil || len(hits) == 0 || hits[0].DocID != d2.ID {
		t.Errorf("search after the restart: %+v %v", hits, err)
	}
	ds2.Close()

	// rag.db deleted: rebuilt from the sources at the next start.
	for _, f := range []string{"", "-wal", "-shm"} {
		os.Remove(rag.RagPath(chatStore.Path) + f)
	}
	ds3, _ := NewDocService(conf, chatStore, nil)
	ds3.Start()
	waitIndexed(ds3, d1.ID, d2.ID)
	ds3.Close()

	// A damaged rag.db is made anew.
	os.WriteFile(rag.RagPath(chatStore.Path), bytes.Repeat([]byte("not a database "), 100), 0o600)
	for _, f := range []string{"-wal", "-shm"} {
		os.Remove(rag.RagPath(chatStore.Path) + f)
	}
	ds4, _ := NewDocService(conf, chatStore, nil)
	if ds4.Rag == nil {
		t.Fatal("no index after a damaged file")
	}
	ds4.Start()
	defer ds4.Close()
	waitIndexed(ds4, d1.ID, d2.ID)
	// A source the index has that chats.db doesn't is dropped at start.
	ds4.Rag.Queue(store.ProjectDoc{ID: "eeeeeeeeeeeeeeee01", ProjectID: p.ID})
	ds4.Reconcile()
	if st, _ := ds4.Rag.States(""); len(st) != 2 {
		t.Errorf("after reconcile: %+v", st)
	}
}
