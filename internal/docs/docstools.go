package docs

import (
	"context"
	"encoding/json"
	"fmt"
	"html"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/docs/rag"
	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
	"github.com/tokenetic-ai/ai-hub/internal/webtools"
)

// The docs tools of a project chat: search_docs (the same search as each
// message gets), read_document (a source's text from a page or an offset)
// and list_documents. They read only the chat's own project and only its
// checked sources: any other name is "not found". The composer switch
// "docs" is on by default; the UI shows it only in project chats.

const (
	docsToolTimeout   = 30 * time.Second
	DocsSearchBest    = 6
	maxDocsSearchToks = 3000
	docsResultSlack   = 400 // bytes of a result kept for the tags and the note
	docsSnippetChars  = 220
	docsToolsPrompt   = "search_docs, read_document and list_documents read this project's sources; cite what search_docs and read_document return as [n], like the passages."
)

type DocsToolSource struct{ D *DocService }

func (s DocsToolSource) allowed(tc tools.ToolCtx) bool {
	return s.D != nil && (tc.Admin || s.D.Conf.UsersMay())
}

func (s DocsToolSource) Toggles(tc tools.ToolCtx) []tools.ToolToggle {
	if !s.allowed(tc) {
		return nil
	}
	return []tools.ToolToggle{{Key: "docs", Label: "Docs", Title: "Let the model search and read this project's sources", Icon: "files", On: true}}
}

func (s DocsToolSource) Tools(tc tools.ToolCtx) []tools.ChatTool {
	if !s.allowed(tc) || tc.ProjectID == "" || !tc.On("docs", true) {
		return nil
	}
	if owner, err := s.D.Store.ProjectOwner(tc.ProjectID); err != nil || owner != tc.UserID {
		return nil
	}
	t := &docsTools{d: s.D, project: tc.ProjectID}
	if tc.Inst != nil && tc.Ctx != nil {
		if p, err := tc.Inst.Props(tc.Ctx); err == nil {
			t.nctx = p.NCtx
		}
	}
	var toolList []tools.ChatTool
	if s.D.Rag != nil {
		toolList = append(toolList, t.searchTool())
	}
	return append(toolList, t.readTool(), t.listTool())
}

// docsTools are the tools of one reply, bound to its chat's project.
type docsTools struct {
	d       *DocService
	project string
	nctx    int
}

// resultBytes is how long a result may be before the loop cuts it.
func (t *docsTools) resultBytes() int {
	limit := webtools.MaxToolResultBytes
	if t.nctx > 0 {
		limit = min(limit, t.nctx*3/10)
	}
	return limit
}

// checked are the sources the tools may read, in the project's order.
func (t *docsTools) checked() ([]store.ProjectDoc, error) {
	all, err := t.d.Store.ProjectDocs(t.project)
	if err != nil {
		return nil, err
	}
	var out []store.ProjectDoc
	for _, d := range all {
		if d.Checked {
			out = append(out, d)
		}
	}
	return out, nil
}

// find is a checked source by its name: exactly, without the extension, or
// a part of it only one source has.
func (t *docsTools) find(name string) (store.ProjectDoc, error) {
	docs, err := t.checked()
	if err != nil {
		return store.ProjectDoc{}, err
	}
	name = strings.TrimSpace(name)
	switch d, n := sourceByName(docs, name); {
	case n == 1:
		return d, nil
	case n > 1:
		return store.ProjectDoc{}, fmt.Errorf("%d sources have %q in their name; give the whole name", n, name)
	}
	return store.ProjectDoc{}, fmt.Errorf("there is no source named %q among this project's sources; list_documents lists them", name)
}

// sourceByName finds a source by its name: exactly, ignoring case, without
// its extension, or a part of the name only one source has; n is how many
// matched (0: none, over 1: ambiguous).
func sourceByName(docs []store.ProjectDoc, name string) (store.ProjectDoc, int) {
	name = strings.TrimSpace(name)
	if name == "" {
		return store.ProjectDoc{}, 0
	}
	for _, match := range []func(store.ProjectDoc) bool{
		func(d store.ProjectDoc) bool { return d.Name == name },
		func(d store.ProjectDoc) bool { return strings.EqualFold(d.Name, name) },
		func(d store.ProjectDoc) bool { return strings.EqualFold(rag.DocTitle(d.Name), name) },
	} {
		for _, d := range docs {
			if match(d) {
				return d, 1
			}
		}
	}
	var hit []store.ProjectDoc
	for _, d := range docs {
		if strings.Contains(strings.ToLower(d.Name), strings.ToLower(name)) {
			hit = append(hit, d)
		}
	}
	if len(hit) == 1 {
		return hit[0], 1
	}
	return store.ProjectDoc{}, len(hit)
}

// DocsHit is a passage or a part of a source as the UI's card and sources
// row read it: Doc is the source's ID, Start and End the byte range.
type DocsHit struct {
	N       int    `json:"n"`
	Title   string `json:"title"`
	Doc     string `json:"doc"`
	Page    int    `json:"page,omitempty"`
	PageTo  int    `json:"page_to,omitempty"`
	Start   int    `json:"start"`
	End     int    `json:"end"`
	Section string `json:"section,omitempty"`
	Snippet string `json:"snippet,omitempty"`
}

// Plural writes a count with its noun: 1 page, 3 pages.
func Plural(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

func toolArgs(raw json.RawMessage) map[string]any {
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	if m == nil {
		m = map[string]any{}
	}
	return m
}

var searchDocsSchema = json.RawMessage(`{"type":"object","required":["query"],"properties":{` +
	`"query":{"type":"string","maxLength":400,"description":"the words to look for"},` +
	`"document":{"type":"string","description":"a source's name, to search only that source"}}}`)

func (t *docsTools) searchTool() tools.ChatTool {
	q := func(a json.RawMessage) string { s, _ := toolArgs(a)["query"].(string); return textx.OneLine(s) }
	return tools.ChatTool{
		Name:        "search_docs",
		Description: "Search this project's sources for passages about something. Returns numbered passages with the source's name and page.",
		Schema:      searchDocsSchema,
		Source:      tools.SourceBuiltin,
		Timeout:     docsToolTimeout,
		Prompt:      docsToolsPrompt,
		Doing: func(a json.RawMessage) string {
			if s := q(a); s != "" {
				return "Searching the sources for " + s
			}
			return "Searching the sources"
		},
		Done: func(a json.RawMessage) string {
			if s := q(a); s != "" {
				return "Searched the sources: " + s
			}
			return "Searched the sources"
		},
		Run: t.search,
	}
}

func (t *docsTools) search(ctx context.Context, raw json.RawMessage) tools.ToolResult {
	m := toolArgs(raw)
	query, _ := m["query"].(string)
	query = textx.OneLine(query)
	if query == "" {
		return tools.ToolResult{Err: "query is missing: give the words to look for"}
	}
	if len(query) > webtools.WebSearchMaxQuery {
		return tools.ToolResult{Err: fmt.Sprintf("query is longer than %d characters; search for fewer words", webtools.WebSearchMaxQuery)}
	}
	docs, err := t.checked()
	if err != nil {
		return tools.ToolResult{Err: err.Error()}
	}
	states, err := t.d.Rag.States(t.project)
	if err != nil {
		return tools.ToolResult{Err: "the search index can't be read: " + err.Error()}
	}
	only := ""
	if name, _ := m["document"].(string); strings.TrimSpace(name) != "" {
		doc, err := t.find(name)
		if err != nil {
			return tools.ToolResult{Err: err.Error()}
		}
		only = doc.ID
	}
	scope := rag.RagScope{ProjectID: t.project}
	names := map[string]string{}
	waiting := 0
	for _, d := range docs {
		if d.Status != store.DocReady || (only != "" && d.ID != only) {
			continue
		}
		if st, ok := states[d.ID]; ok && st.State == rag.IdxReady {
			scope.Docs = append(scope.Docs, d.ID)
			names[d.ID] = d.Name
		} else {
			waiting++
		}
	}
	for id, st := range states {
		if st.State == rag.IdxReady && names[id] == "" {
			scope.Others = append(scope.Others, id)
		}
	}
	if len(scope.Docs) == 0 {
		if waiting > 0 {
			return tools.ToolResult{Err: "the sources are still being indexed; try again in a moment, or use read_document"}
		}
		return tools.ToolResult{Err: "this project has no checked source with text to search"}
	}
	budget := min(maxDocsSearchToks, max((t.resultBytes()-docsResultSlack)/4, 200))
	progress := func(s rag.SearchStep) {
		if s.Stage == rag.SearchRanking {
			toolDoing(ctx, fmt.Sprintf("Ranking %s for %s", Plural(s.Count, "passage"), query))
		}
	}
	ps, info, err := t.d.Rag.Retrieve(ctx, rag.RetrieveReq{Query: query, Scope: scope, Budget: budget, Best: DocsSearchBest, Names: names, Progress: progress})
	if err != nil {
		if ctx.Err() != nil {
			return tools.ToolResult{Err: "the search was stopped"}
		}
		return tools.ToolResult{Err: "the search failed: " + err.Error()}
	}
	if len(ps) == 0 {
		return tools.ToolResult{Text: fmt.Sprintf("No passage of the sources matched %q. Try other words, or read_document.", query), Summary: "no passages", Display: json.RawMessage(`{"results":[]}`)}
	}
	first := tools.TakeResultNumbers(ctx, len(ps))
	var b strings.Builder
	if info.Weak {
		fmt.Fprintf(&b, "No passage is a close match for %q: these scored best, but low, and may not hold the answer. Try other words, or read_document.\n", query)
	}
	b.WriteString("<passages>\n")
	hits := make([]DocsHit, 0, len(ps))
	for i, p := range ps {
		rag.WritePassageAs(&b, first+i, names[p.DocID], p, info.Weak)
		hits = append(hits, DocsHit{N: first + i, Title: names[p.DocID], Doc: p.DocID, Page: p.Page, PageTo: p.PageTo, Start: p.Start, End: p.End,
			Section: p.Section, Snippet: textx.CutRunes(textx.OneLine(p.Text), docsSnippetChars)})
	}
	b.WriteString("</passages>")
	if waiting > 0 {
		fmt.Fprintf(&b, "\n(%d of the sources %s still being indexed and %s searched.)", waiting, pluralVerb(waiting, "is", "are"), pluralVerb(waiting, "wasn't", "weren't"))
	}
	display, _ := json.Marshal(map[string]any{"results": hits})
	summary := Plural(len(ps), "passage")
	if info.Weak {
		summary = "no close match, " + Plural(len(ps), "weak passage")
	}
	return tools.ToolResult{Text: b.String(), Display: display, Summary: summary}
}

var readDocumentSchema = json.RawMessage(`{"type":"object","required":["document"],"properties":{` +
	`"document":{"type":"string","description":"the source's name, as list_documents gives it"},` +
	`"page":{"type":"integer","minimum":1,"description":"start at this page"},` +
	`"offset":{"type":"integer","minimum":0,"description":"start here: the offset an earlier call said to continue from"}}}`)

func (t *docsTools) readTool() tools.ChatTool {
	name := func(a json.RawMessage) string { s, _ := toolArgs(a)["document"].(string); return textx.OneLine(s) }
	return tools.ChatTool{
		Name:        "read_document",
		Description: "Read one of this project's sources in order, a part at a time: from the start, from a page, or from where an earlier call stopped.",
		Schema:      readDocumentSchema,
		Source:      tools.SourceBuiltin,
		Timeout:     docsToolTimeout,
		Prompt:      docsToolsPrompt,
		Doing:       func(a json.RawMessage) string { return "Reading " + textx.FirstNonEmpty(name(a), "a source") },
		Done:        func(a json.RawMessage) string { return "Read: " + textx.FirstNonEmpty(name(a), "a source") },
		Run:         t.read,
	}
}

func (t *docsTools) read(ctx context.Context, raw json.RawMessage) tools.ToolResult {
	m := toolArgs(raw)
	name, _ := m["document"].(string)
	doc, err := t.find(name)
	if err != nil {
		return tools.ToolResult{Err: err.Error()}
	}
	switch doc.Status {
	case store.DocReady:
	case store.DocReading:
		return tools.ToolResult{Err: doc.Name + " is still being read; try again in a moment"}
	default:
		return tools.ToolResult{Err: doc.Name + " has no text to read"}
	}
	text, err := t.d.Text(doc)
	if err != nil {
		return tools.ToolResult{Err: err.Error()}
	}
	start := 0
	if pg, ok := webtools.ArgInt(m["page"]); ok && pg > 0 {
		if len(doc.PageStarts) == 0 || !rag.SortedWithin(doc.PageStarts, len(text)) {
			return tools.ToolResult{Err: doc.Name + " has no pages; leave page out, or give offset"}
		}
		if pg > len(doc.PageStarts) {
			return tools.ToolResult{Err: fmt.Sprintf("%s has %d pages", doc.Name, len(doc.PageStarts))}
		}
		start = doc.PageStarts[pg-1]
	}
	if off, ok := webtools.ArgInt(m["offset"]); ok && off > 0 {
		if off >= len(text) {
			return tools.ToolResult{Err: fmt.Sprintf("offset %d is past the end of %s (%d)", off, doc.Name, len(text))}
		}
		start = off
	}
	for start > 0 && start < len(text) && !utf8.RuneStart(text[start]) {
		start--
	}
	end := readEnd(text, start, max(t.resultBytes()-docsResultSlack-len(doc.Name), 256))
	n := tools.TakeResultNumbers(ctx, 1)
	p := rag.Passage{DocID: doc.ID, Page: rag.PageOf(doc.PageStarts, start), PageTo: rag.PageOf(doc.PageStarts, max(end-1, start)), Start: start, End: end}
	var b strings.Builder
	fmt.Fprintf(&b, `<document n="%d" source="%s"`, n, html.EscapeString(doc.Name))
	if pg := rag.PageAttr(p.Page, p.PageTo); pg != "" {
		fmt.Fprintf(&b, ` page="%s"`, pg)
	}
	b.WriteString(` untrusted="true">` + "\n" + rag.EscapeUntrusted(strings.TrimSpace(text[start:end])) + "\n</document>\n")
	part := "the end"
	if end < len(text) {
		fmt.Fprintf(&b, "This was bytes %d to %d of %d. For the rest, call read_document with offset %d.", start, end, len(text), end)
		part = "a part"
	} else {
		fmt.Fprintf(&b, "This was bytes %d to %d of %d: the end of the source.", start, end, len(text))
		if start == 0 {
			part = "all of it"
		}
	}
	hit := DocsHit{N: n, Title: doc.Name, Doc: doc.ID, Page: p.Page, PageTo: p.PageTo, Start: start, End: end, Snippet: textx.CutRunes(textx.OneLine(text[start:end]), docsSnippetChars)}
	display, _ := json.Marshal(map[string]any{"results": []DocsHit{hit}})
	return tools.ToolResult{Text: b.String(), Display: display, Summary: part}
}

// readEnd is where a read from start stops: within limit bytes, at a
// paragraph or line break when there is one in the second half.
func readEnd(text string, start, limit int) int {
	end := start + limit
	if end >= len(text) {
		return len(text)
	}
	cut := text[start:end]
	for _, sep := range []string{"\n\n", "\n", ". ", " "} {
		if i := strings.LastIndex(cut, sep); i > limit/2 {
			return start + i + len(sep)
		}
	}
	for end > start && !utf8.RuneStart(text[end]) {
		end--
	}
	return end
}

func (t *docsTools) listTool() tools.ChatTool {
	return tools.ChatTool{
		Name:        "list_documents",
		Description: "List this project's sources: their names, pages and sizes.",
		Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		Source:      tools.SourceBuiltin,
		Timeout:     docsToolTimeout,
		Prompt:      docsToolsPrompt,
		Doing:       func(json.RawMessage) string { return "Listing the sources" },
		Done:        func(json.RawMessage) string { return "Listed the sources" },
		Run:         t.list,
	}
}

func (t *docsTools) list(ctx context.Context, _ json.RawMessage) tools.ToolResult {
	docs, err := t.checked()
	if err != nil {
		return tools.ToolResult{Err: err.Error()}
	}
	if len(docs) == 0 {
		return tools.ToolResult{Text: "This project has no checked sources.", Summary: "no sources"}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "The project's %s (names are the user's file names):\n", Plural(len(docs), "source"))
	for _, d := range docs {
		var bits []string
		if d.Pages > 0 {
			bits = append(bits, Plural(d.Pages, "page"))
		}
		switch d.Status {
		case store.DocReady:
			bits = append(bits, fmt.Sprintf("about %d tokens", d.Tokens))
		case store.DocReading:
			bits = append(bits, "still being read")
		case store.DocScan:
			bits = append(bits, "scanned pages, no text")
		default:
			bits = append(bits, "couldn't be read")
		}
		fmt.Fprintf(&b, "- %s (%s)\n", strings.Join(strings.Fields(d.Name), " "), strings.Join(bits, ", "))
	}
	return tools.ToolResult{Text: strings.TrimSpace(b.String()), Summary: Plural(len(docs), "source")}
}

// ToolDoingKey carries a running call's way to change its card's line.
type ToolDoingKey struct{}

// toolDoing changes the line of the call ctx runs (nothing outside a reply).
func toolDoing(ctx context.Context, s string) {
	if f, _ := ctx.Value(ToolDoingKey{}).(func(string)); f != nil && s != "" {
		f(s)
	}
}
