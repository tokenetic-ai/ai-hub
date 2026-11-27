package webtools

// The chat's web_search tool (web_tools.search in config.yaml) on top of the
// SearXNG client in websearch.go, its composer switch, and its part of the
// admin status at GET /api/webtools.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tokenetic-ai/ai-hub/internal/config"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
	"github.com/tokenetic-ai/ai-hub/internal/tools"
)

const (
	WebSearchTimeout      = 30 * time.Second
	webSearchDefaultCount = 6
	webSearchMaxCount     = 10
	WebSearchMaxQuery     = 400
	WebSearchSnippetChars = 300
	webSearchTitleChars   = 200
	webSearchInfoboxChars = 600
	WebSearchCitePrompt   = "When you use web results, cite them as [1], [2] matching the result numbers."
)

// WebTools runs the built-in web tools; nil when web_tools.search is off.
type WebTools struct {
	conf     config.WebSearchConf
	searcher *webSearcher
	cfg      *config.Config // for the general default (chat.web_search)
}

func NewWebTools(w config.WebToolsConf, cfg *config.Config) *WebTools {
	if !w.Search.Enabled {
		return nil
	}
	return &WebTools{conf: w.Search, cfg: cfg, searcher: newWebSearcher(w.Search.URL)}
}

// WebToolSource offers web_search under the composer switch "web".
type WebToolSource struct{ WT *WebTools }

func (s WebToolSource) allowed(tc tools.ToolCtx) bool {
	return s.WT != nil && (tc.Admin || s.WT.conf.UsersMay())
}

func (s WebToolSource) defaultOn() bool {
	if s.WT.cfg == nil {
		return false
	}
	return s.WT.cfg.ChatDefaults().WebSearch
}

func (s WebToolSource) Toggles(tc tools.ToolCtx) []tools.ToolToggle {
	if !s.allowed(tc) {
		return nil
	}
	return []tools.ToolToggle{{Key: "web", Label: "Web", Title: "Let the model search the web", Icon: "search", On: s.defaultOn()}}
}

func (s WebToolSource) Tools(tc tools.ToolCtx) []tools.ChatTool {
	if !s.allowed(tc) || !tc.On("web", s.defaultOn()) {
		return nil
	}
	return []tools.ChatTool{s.WT.tool()}
}

var webSearchSchema = json.RawMessage(`{"type":"object","required":["query"],"properties":{` +
	`"query":{"type":"string","maxLength":400},` +
	`"count":{"type":"integer","minimum":1,"maximum":10,"default":6},` +
	`"time_range":{"type":"string","enum":["day","week","month","year"]},` +
	`"language":{"type":"string","description":"e.g. en, de-DE; omit for any"}}}`)

func (wt *WebTools) tool() tools.ChatTool {
	approve := config.ApproveAuto
	if wt.conf.Approve == config.ApproveAsk {
		approve = config.ApproveAsk
	}
	q := func(a json.RawMessage) string {
		args, _ := parseSearchArgs(a)
		return args.Query
	}
	return tools.ChatTool{
		Name:        "web_search",
		Description: "Search the web. Returns numbered results with title, URL and snippet.",
		Schema:      webSearchSchema,
		Source:      tools.SourceBuiltin,
		Approve:     approve,
		Timeout:     WebSearchTimeout,
		Prompt:      WebSearchCitePrompt,
		Doing: func(a json.RawMessage) string {
			if s := q(a); s != "" {
				return "Searching the web for " + s
			}
			return "Searching the web"
		},
		Done: func(a json.RawMessage) string {
			if s := q(a); s != "" {
				return "Searched the web: " + s
			}
			return "Searched the web"
		},
		Run: wt.run,
	}
}

// searchArgs are web_search's arguments, checked.
type searchArgs struct {
	Query     string
	Count     int
	TimeRange string
	Language  string // "all" or a code like en, de-DE
}

var searchLangRe = regexp.MustCompile(`^([a-z]{2,3})(?:-([a-z]{2}|[a-z]{4}|[0-9]{3}))?$`)

func parseSearchArgs(raw json.RawMessage) (searchArgs, error) {
	a := searchArgs{Count: webSearchDefaultCount, Language: "all"}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		return a, fmt.Errorf("the arguments must be a JSON object with a query")
	}
	q, _ := m["query"].(string)
	a.Query = strings.Join(strings.Fields(q), " ")
	if a.Query == "" {
		return a, fmt.Errorf("query is missing: give the words to search for")
	}
	if len(a.Query) > WebSearchMaxQuery {
		return a, fmt.Errorf("query is longer than %d characters; search for fewer words", WebSearchMaxQuery)
	}
	switch v := m["count"].(type) {
	case float64:
		a.Count = int(v)
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			a.Count = n
		}
	}
	a.Count = min(max(a.Count, 1), webSearchMaxCount)
	if tr, _ := m["time_range"].(string); strings.TrimSpace(tr) != "" {
		a.TimeRange = strings.ToLower(strings.TrimSpace(tr))
		if !searchTimeRanges[a.TimeRange] {
			return a, fmt.Errorf("time_range must be day, week, month or year, or left out")
		}
	}
	if l, _ := m["language"].(string); strings.TrimSpace(l) != "" {
		l = strings.ToLower(strings.ReplaceAll(strings.TrimSpace(l), "_", "-"))
		switch sm := searchLangRe.FindStringSubmatch(l); {
		case l == "all" || l == "any" || l == "auto":
		case sm == nil:
			return a, fmt.Errorf("language must be a code like en or de-DE, or left out")
		case len(sm[2]) == 2:
			a.Language = sm[1] + "-" + strings.ToUpper(sm[2])
		default:
			a.Language = l
		}
	}
	return a, nil
}

// WebSearchHit is a result as the UI's card and sources row read it; n is
// the number the model sees.
type WebSearchHit struct {
	N       int    `json:"n"`
	Title   string `json:"title"`
	URL     string `json:"url"`
	Snippet string `json:"snippet,omitempty"`
	Date    string `json:"date,omitempty"`
}

func (wt *WebTools) run(ctx context.Context, raw json.RawMessage) tools.ToolResult {
	args, err := parseSearchArgs(raw)
	if err != nil {
		return tools.ToolResult{Err: err.Error()}
	}
	out := wt.searcher.search(ctx, searchQuery{Query: args.Query, Lang: args.Language, SafeSearch: wt.conf.SafeLevel(), TimeRange: args.TimeRange})
	if err := ctx.Err(); err != nil {
		return tools.ToolResult{Err: "the search was stopped"}
	}
	if out.Err != nil {
		return tools.ToolResult{Err: "web search failed: " + out.Err.Error()}
	}
	hits := out.Hits[:min(args.Count, len(out.Hits))]
	if len(hits) == 0 && len(out.Answers) == 0 && len(out.Infoboxes) == 0 {
		text := fmt.Sprintf("No results for %q.", args.Query)
		if len(out.Unresponsive) > 0 {
			text += " Engines that didn't answer: " + failedEngines(out.Unresponsive) + "."
		}
		return tools.ToolResult{Text: text, Summary: "no results", Display: json.RawMessage(`{"results":[]}`)}
	}
	first := tools.TakeResultNumbers(ctx, len(hits))
	var b strings.Builder
	for _, a := range out.Answers {
		fmt.Fprintf(&b, "Answer: %s", textx.CutRunes(textx.OneLine(a.Answer), webSearchInfoboxChars))
		if a.URL != "" {
			fmt.Fprintf(&b, " (%s)", a.URL)
		}
		b.WriteString("\n")
	}
	for _, ib := range out.Infoboxes {
		fmt.Fprintf(&b, "%s: %s", textx.FirstNonEmpty(infoboxSource(ib), "Infobox"), textx.CutRunes(textx.OneLine(ib.Name), webSearchTitleChars))
		if c := textx.CutRunes(textx.OneLine(ib.Content), webSearchInfoboxChars); c != "" {
			fmt.Fprintf(&b, " — %s", c)
		}
		if len(ib.URLs) > 0 {
			fmt.Fprintf(&b, " (%s)", ib.URLs[0].URL)
		}
		b.WriteString("\n")
	}
	if b.Len() > 0 && len(hits) > 0 {
		b.WriteString("\n")
	}
	list := make([]WebSearchHit, 0, len(hits))
	for i, h := range hits {
		d := WebSearchHit{N: first + i, Title: textx.CutRunes(textx.OneLine(h.Title), webSearchTitleChars), URL: h.URL,
			Snippet: textx.CutRunes(textx.OneLine(h.Snippet), WebSearchSnippetChars)}
		if h.Date != nil {
			d.Date = h.Date.Format("2006-01-02")
		}
		list = append(list, d)
		if i > 0 {
			b.WriteString("\n\n")
		}
		fmt.Fprintf(&b, "[%d] %s — %s", d.N, d.Title, d.URL)
		if d.Date != "" {
			fmt.Fprintf(&b, " (%s)", d.Date)
		}
		if d.Snippet != "" {
			b.WriteString("\n" + d.Snippet)
		}
	}
	display, _ := json.Marshal(map[string]any{"results": list})
	summary := fmt.Sprintf("%d results", len(list))
	switch len(list) {
	case 0:
		summary = "an answer"
	case 1:
		summary = "1 result"
	}
	return tools.ToolResult{Text: strings.TrimSpace(b.String()), Display: display, Summary: summary}
}

func infoboxSource(ib searchInfobox) string {
	if len(ib.URLs) > 0 {
		return ib.URLs[0].Title
	}
	return ""
}

// failedEngines lists the engines SearXNG got no answer from, with why.
func failedEngines(us []searchUnresponsive) string {
	parts := make([]string, 0, len(us))
	for _, u := range us {
		if u.Reason != "" {
			parts = append(parts, fmt.Sprintf("%s (%s)", u.Engine, u.Reason))
		} else {
			parts = append(parts, u.Engine)
		}
	}
	return strings.Join(parts, ", ")
}

// WebToolsStatus is GET /api/webtools.
type WebToolsStatus struct {
	MaxRounds int              `json:"max_rounds"`
	Search    *webSearchStatus `json:"search"`            // nil while web_tools.search is off
	Fetch     *webFetchStatus  `json:"fetch,omitempty"`   // nil while web_tools.fetch is off
	Crawler   *CrawlStatus     `json:"crawler,omitempty"` // nil while the crawler is off
}

type webSearchStatus struct {
	URL        string `json:"url"`
	Approve    string `json:"approve"`
	Users      bool   `json:"users"`
	SafeSearch string `json:"safe_search"`
	DefaultOn  bool   `json:"default_on"`
	Cached     int    `json:"cached"`
	// Searches sent to SearXNG since AI Hub started, how many failed, and
	// when the last one answered or failed.
	Requests    int    `json:"requests"`
	Failures    int    `json:"failures"`
	LastOK      int64  `json:"last_ok,omitempty"`
	LastError   string `json:"last_error,omitempty"`
	LastErrorAt int64  `json:"last_error_at,omitempty"`
}

func (wt *WebTools) Status() *webSearchStatus {
	req, fails, ok, errAt, lastErr := wt.searcher.stats()
	return &webSearchStatus{URL: wt.conf.URL, Approve: textx.FirstNonEmpty(wt.conf.Approve, config.ApproveAuto), Users: wt.conf.UsersMay(),
		SafeSearch: textx.FirstNonEmpty(wt.conf.SafeSearch, "moderate"), DefaultOn: WebToolSource{wt}.defaultOn(), Cached: wt.searcher.cache.len(),
		Requests: req, Failures: fails, LastOK: msOrZero(ok), LastError: lastErr, LastErrorAt: msOrZero(errAt)}
}

func msOrZero(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.UnixMilli()
}
