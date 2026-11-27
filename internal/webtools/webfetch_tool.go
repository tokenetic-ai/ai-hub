package webtools

// The fetch_url tool: the chat model opens a web page and reads its main
// text as Markdown, under the composer switch "fetch" (Read pages).

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/supervisor"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

const (
	fetchDefaultChars = 12000
	fetchMinChars     = 1000
	fetchMaxChars     = 40000
	fetchMaxFocus     = 400
	fetchPreviewChars = 1200
	// FetchExtractTime is what a call may take beyond the fetch itself:
	// extraction, or Tika reading a document.
	FetchExtractTime = 60 * time.Second
)

var webFetchSchema = json.RawMessage(`{"type":"object","required":["url"],"properties":{` +
	`"url":{"type":"string","description":"http(s) URL"},` +
	`"focus":{"type":"string","description":"keep only the parts about this (long pages)"},` +
	`"max_chars":{"type":"integer","minimum":1000,"maximum":40000,"default":12000},` +
	`"offset":{"type":"integer","minimum":0,"default":0}}}`)

// WebFetchSource offers fetch_url under the composer switch "fetch". The
// switch starts on in chats that didn't flip it, unless the admin's
// chat.read_pages is false.
type WebFetchSource struct{ F *WebFetcher }

func (s WebFetchSource) allowed(tc tools.ToolCtx) bool {
	return s.F != nil && !s.F.toolOff && (tc.Admin || s.F.conf.UsersMay())
}

func (s WebFetchSource) defaultOn() bool {
	return s.F.cfg == nil || s.F.cfg.ChatDefaults().ReadPagesOn()
}

func (s WebFetchSource) Toggles(tc tools.ToolCtx) []tools.ToolToggle {
	if !s.allowed(tc) {
		return nil
	}
	return []tools.ToolToggle{{Key: "fetch", Label: "Read pages", Title: "Let the model open web pages and read them", Icon: "link", On: s.defaultOn()}}
}

func (s WebFetchSource) Tools(tc tools.ToolCtx) []tools.ChatTool {
	if !s.allowed(tc) || !tc.On("fetch", s.defaultOn()) {
		return nil
	}
	return []tools.ChatTool{s.F.tool(tc.Inst)}
}

// fetchArgs are fetch_url's arguments, checked.
type fetchArgs struct {
	URL      string
	Focus    string
	MaxChars int
	Offset   int
}

func parseFetchArgs(raw json.RawMessage) (fetchArgs, error) {
	a := fetchArgs{MaxChars: fetchDefaultChars}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return a, fmt.Errorf("the arguments must be a JSON object with a url")
	}
	a.URL, _ = m["url"].(string)
	a.URL = strings.TrimSpace(a.URL)
	if a.URL == "" {
		return a, fmt.Errorf("url is missing: give the http(s) address of the page")
	}
	f, _ := m["focus"].(string)
	a.Focus = strings.Join(strings.Fields(f), " ")
	if utf8.RuneCountInString(a.Focus) > fetchMaxFocus {
		return a, fmt.Errorf("focus is longer than %d characters; use a few words", fetchMaxFocus)
	}
	if n, ok := ArgInt(m["max_chars"]); ok {
		a.MaxChars = n
	}
	a.MaxChars = min(max(a.MaxChars, fetchMinChars), fetchMaxChars)
	if n, ok := ArgInt(m["offset"]); ok {
		if n < 0 {
			return a, fmt.Errorf("offset must be 0 or more")
		}
		a.Offset = n
	}
	return a, nil
}

// ArgInt reads a number the model may write as a number or a string.
func ArgInt(v any) (int, bool) {
	switch x := v.(type) {
	case float64:
		return int(x), true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		return n, err == nil
	}
	return 0, false
}

// shownURL is a URL for the status line and the card: without its scheme.
func shownURL(u string) string {
	u = strings.TrimPrefix(strings.TrimPrefix(u, "https://"), "http://")
	return textx.CutRunes(u, 200)
}

func (f *WebFetcher) tool(inst *supervisor.Instance) tools.ChatTool {
	approve := config.ApproveAuto
	if f.conf.Approve == config.ApproveAsk {
		approve = config.ApproveAsk
	}
	u := func(a json.RawMessage) string {
		args, _ := parseFetchArgs(a)
		return shownURL(args.URL)
	}
	return tools.ChatTool{
		Name:        "fetch_url",
		Description: "Open a web page (an http or https URL) and return its main text as Markdown. Use it to read a search result or a link the user gave; on long pages, pass focus or read on with offset.",
		Schema:      webFetchSchema,
		Source:      tools.SourceBuiltin,
		Approve:     approve,
		Timeout:     f.conf.TimeoutOrDefault() + f.renderTimeout() + FetchExtractTime,
		Doing: func(a json.RawMessage) string {
			if s := u(a); s != "" {
				return "Reading " + s
			}
			return "Reading a page"
		},
		Done: func(a json.RawMessage) string {
			if s := u(a); s != "" {
				return "Read: " + s
			}
			return "Read a page"
		},
		Run: func(ctx context.Context, raw json.RawMessage) tools.ToolResult {
			return f.run(ctx, raw, resultBudget(inst))
		},
	}
}

// resultBudget is how many bytes of a result the chat loop sends the model
// (chatloop.go's truncate): fetch_url fits its text and its paging note in
// it, so the note always arrives.
func resultBudget(inst *supervisor.Instance) int {
	limit := MaxToolResultBytes
	if inst != nil {
		if p, ok := inst.LastProps(); ok && p.NCtx > 0 {
			limit = min(limit, p.NCtx*3/10)
		}
	}
	return limit
}

// WebFetchPage is the card's view of a page (toolResult.Display.page).
type WebFetchPage struct {
	URL       string `json:"url"`
	Asked     string `json:"asked,omitempty"`
	Title     string `json:"title,omitempty"`
	Site      string `json:"site,omitempty"`
	Published string `json:"published,omitempty"`
	Type      string `json:"type"`
	Via       string `json:"via"`
	Status    int    `json:"status"`
	Bytes     int    `json:"bytes"`
	Chars     int    `json:"chars"`
	From      int    `json:"from"`
	To        int    `json:"to"`
	Cut       bool   `json:"cut,omitempty"`
	Cached    bool   `json:"cached,omitempty"`
	Focus     string `json:"focus,omitempty"`
	Preview   string `json:"preview"`
}

func (f *WebFetcher) run(ctx context.Context, raw json.RawMessage, budget int) tools.ToolResult {
	args, err := parseFetchArgs(raw)
	if err != nil {
		return tools.ToolResult{Err: err.Error()}
	}
	p, text, cached, err := f.read(ctx, args.URL, args.Focus)
	if err != nil {
		return tools.ToolResult{Err: err.Error()}
	}
	total := utf8.RuneCountInString(text)
	if args.Offset >= total && total > 0 {
		return tools.ToolResult{Err: fmt.Sprintf("offset %d is past the end of the page (%d characters)", args.Offset, total)}
	}
	var head strings.Builder
	fmt.Fprintf(&head, "URL: %s\n", p.FinalURL)
	if p.Title != "" {
		fmt.Fprintf(&head, "Title: %s\n", textx.CutRunes(textx.OneLine(p.Title), 300))
	}
	meta := []string{}
	if p.Site != "" {
		meta = append(meta, "Site: "+textx.CutRunes(textx.OneLine(p.Site), 100))
	}
	if p.Published != "" {
		meta = append(meta, "Published: "+p.Published)
	}
	switch p.Via {
	case "tika":
		meta = append(meta, "Document: "+p.Type)
	case "browser":
		meta = append(meta, "Read with a web browser")
	case "site-api":
		meta = append(meta, "From the site's own API")
	}
	if len(meta) > 0 {
		head.WriteString(strings.Join(meta, " · ") + "\n")
	}
	if args.Focus != "" && text != p.text {
		fmt.Fprintf(&head, "Focus: only the parts about %q; %s marks what was left out\n", args.Focus, focusGap)
	}
	if p.Cut {
		fmt.Fprintf(&head, "Note: the page was larger than %s; only its start was read\n", config.ByteSize(f.conf.MaxBytesOrDefault()))
	}
	head.WriteString("\n")

	const noteRoom = 160
	room := max(budget-head.Len()-noteRoom, 200)
	start := runeOffset(text, args.Offset)
	end := runeOffset(text, args.Offset+args.MaxChars)
	if end-start > room {
		end = start + room
		for end > start && !utf8.RuneStart(text[end]) {
			end--
		}
	}
	if end < len(text) {
		end = niceCut(text, start, end)
	}
	body := text[start:end]
	from, to := args.Offset, args.Offset+utf8.RuneCountInString(body)
	var b strings.Builder
	b.WriteString(head.String())
	b.WriteString(body)
	switch {
	case to < total && args.Focus != "":
		fmt.Fprintf(&b, "\n\n[truncated: chars %d–%d of %d; call fetch_url with the same url and focus and offset=%d to read on]", from, to, total, to)
	case to < total:
		fmt.Fprintf(&b, "\n\n[truncated: chars %d–%d of %d; call fetch_url with offset=%d to read on]", from, to, total, to)
	case from > 0:
		fmt.Fprintf(&b, "\n\n[the end of the page: chars %d–%d of %d]", from, to, total)
	}
	pg := WebFetchPage{URL: p.FinalURL, Title: textx.CutRunes(textx.OneLine(p.Title), 300), Site: p.Site, Published: p.Published, Type: p.Type, Via: p.Via,
		Status: p.Status, Bytes: p.Bytes, Chars: total, From: from, To: to, Cut: p.Cut, Cached: cached,
		Preview: strings.TrimSpace(textx.CutRunes(body, fetchPreviewChars))}
	if args.Focus != "" && text != p.text {
		pg.Focus = args.Focus
	}
	if p.URL != p.FinalURL {
		pg.Asked = p.URL
	}
	display, _ := json.Marshal(map[string]any{"page": pg})
	summary := fmtBytes(p.Bytes)
	if k := fetchKind(p); k != "page" {
		summary = k + " · " + summary
	}
	if to-from < total {
		summary += fmt.Sprintf(" · %d%%", max(1, (to-from)*100/max(total, 1)))
	}
	if cached {
		summary += " · cached"
	}
	return tools.ToolResult{Text: b.String(), Display: display, Summary: summary}
}

// runeOffset is the byte index of the n-th character of s (len(s) past it).
func runeOffset(s string, n int) int {
	if n <= 0 {
		return 0
	}
	i := 0
	for j := range s {
		if i == n {
			return j
		}
		i++
	}
	return len(s)
}

// niceCut moves a cut at end back to a paragraph or line break, or a space,
// when there is one near it.
func niceCut(text string, start, end int) int {
	seg := text[start:end]
	n := len(seg)
	for _, sep := range []string{"\n\n", "\n"} {
		if i := strings.LastIndex(seg, sep); i > n*8/10 {
			return start + i
		}
	}
	if i := strings.LastIndexByte(seg, ' '); i > n*9/10 {
		return start + i
	}
	return end
}

// fetchKind names what a page was, for the card.
func fetchKind(p *fetchedPage) string {
	switch p.Via {
	case "html", "reddit", "browser", "site-api":
		return "page"
	case "json":
		return "JSON"
	case "tika":
		if ext := docExtByType[p.Type]; ext != "" {
			return strings.ToUpper(strings.TrimPrefix(ext, "."))
		}
		return "document"
	}
	return "text"
}

func fmtBytes(n int) string {
	switch {
	case n < 1<<10:
		return fmt.Sprintf("%d B", n)
	case n < 1<<20:
		return fmt.Sprintf("%d KB", (n+512)>>10)
	}
	return fmt.Sprintf("%.1f MB", float64(n)/(1<<20))
}

// webFetchStatus is GET /api/webtools' fetch part.
type webFetchStatus struct {
	Approve     string   `json:"approve"`
	Users       bool     `json:"users"`
	MaxBytes    string   `json:"max_bytes"`
	Timeout     string   `json:"timeout"`
	AllowHosts  []string `json:"allow_hosts"`
	Documents   bool     `json:"documents"` // Tika reads PDFs and Office files
	DefaultOn   bool     `json:"default_on"`
	Cached      int      `json:"cached"`
	Fetches     int      `json:"fetches"`
	Failures    int      `json:"failures"`
	LastError   string   `json:"last_error,omitempty"`
	LastErrorAt int64    `json:"last_error_at,omitempty"`
}

func (f *WebFetcher) Status() *webFetchStatus {
	st := &webFetchStatus{Approve: textx.FirstNonEmpty(f.conf.Approve, config.ApproveAuto), Users: f.conf.UsersMay(), MaxBytes: config.ByteSize(f.conf.MaxBytesOrDefault()).String(),
		Timeout: f.conf.TimeoutOrDefault().String(), AllowHosts: append([]string{}, f.conf.AllowHosts...), Documents: f.tika != nil,
		DefaultOn: WebFetchSource{f}.defaultOn(), Cached: f.cache.len()}
	f.mu.Lock()
	st.Fetches, st.Failures, st.LastError, st.LastErrorAt = f.fetches, f.failures, f.lastErr, msOrZero(f.lastAt)
	f.mu.Unlock()
	return st
}

const MaxToolResultBytes = 16 << 10
