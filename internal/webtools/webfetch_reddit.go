package webtools

// Reddit for fetch_url: thread and subreddit URLs are fetched as Reddit's JSON, which redditPage
// turns into a readable page (the post, its top comments). Reddit refuses
// many clients without an account; then the page is read as it comes.

import (
	"encoding/json"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strings"
)

var (
	redditCommentPath   = regexp.MustCompile(`^/r/[^/]+/comments/[^/]+(?:/[^/]*)?/?$`)
	redditSubredditPath = regexp.MustCompile(`^/r/[^/]+/?$`)
)

// fetchRewriters change a URL before it is fetched. A plain slice set once,
// never filled per request (that would be a data race).
var fetchRewriters = []func(*url.URL) (*url.URL, bool){redditJSONRewrite}

// rewriteFetchURL applies the first rewrite that matches u.
func rewriteFetchURL(u *url.URL) (*url.URL, bool) {
	for _, fn := range fetchRewriters {
		if out, ok := fn(u); ok {
			return out, true
		}
	}
	return u, false
}

func isRedditHost(host string) bool {
	host = strings.ToLower(host)
	return host == "reddit.com" || strings.HasSuffix(host, ".reddit.com")
}

func redditJSONRewrite(in *url.URL) (*url.URL, bool) {
	if !isRedditHost(in.Hostname()) || strings.HasSuffix(in.Path, ".json") {
		return in, false
	}
	if !redditCommentPath.MatchString(in.Path) && !redditSubredditPath.MatchString(in.Path) {
		return in, false
	}
	u := *in
	u.Path = strings.TrimRight(u.Path, "/") + "/.json"
	u.RawPath = ""
	q := u.Query()
	if q.Get("raw_json") == "" {
		q.Set("raw_json", "1")
		u.RawQuery = q.Encode()
	}
	return &u, true
}

type redditThing struct {
	Kind string `json:"kind"`
	Data struct {
		Title       string          `json:"title"`
		Author      string          `json:"author"`
		Selftext    string          `json:"selftext"`
		Body        string          `json:"body"`
		URL         string          `json:"url"`
		Subreddit   string          `json:"subreddit"`
		Score       int             `json:"score"`
		NumComments int             `json:"num_comments"`
		Children    []redditThing   `json:"children"`
		Replies     json.RawMessage `json:"replies"`
	} `json:"data"`
}

const maxRedditComments = 40

// redditPage renders Reddit's JSON listing as HTML and returns its title;
// ok is false when raw isn't one.
func redditPage(raw string) (string, string, bool) {
	raw = strings.TrimSpace(raw)
	var listings []redditThing
	if strings.HasPrefix(raw, "[") {
		if err := json.Unmarshal([]byte(raw), &listings); err != nil {
			return "", "", false
		}
	} else {
		var one redditThing
		if err := json.Unmarshal([]byte(raw), &one); err != nil {
			return "", "", false
		}
		listings = []redditThing{one}
	}
	if len(listings) == 0 || listings[0].Kind != "Listing" {
		return "", "", false
	}
	esc := html.EscapeString
	var b strings.Builder
	title := ""
	b.WriteString("<article>")
	posts := listings[0].Data.Children
	if len(listings) > 1 && len(posts) == 1 {
		// A thread: the post, then its comments.
		p := posts[0].Data
		title = p.Title
		fmt.Fprintf(&b, "<h1>%s</h1><p>r/%s · u/%s · %d points · %d comments</p>", esc(p.Title), esc(p.Subreddit), esc(p.Author), p.Score, p.NumComments)
		writeRedditText(&b, p.Selftext)
		if u, err := url.Parse(p.URL); err == nil && (u.Scheme == "http" || u.Scheme == "https") && !strings.Contains(p.URL, "reddit.com/r/") {
			fmt.Fprintf(&b, `<p>Link: <a href="%s">%s</a></p>`, esc(p.URL), esc(p.URL))
		}
		b.WriteString("<h2>Comments</h2>")
		n := 0
		writeRedditComments(&b, listings[1].Data.Children, 0, &n)
	} else {
		// A subreddit or a listing of posts.
		if len(posts) > 0 {
			title = "r/" + posts[0].Data.Subreddit
			fmt.Fprintf(&b, "<h1>%s</h1>", esc(title))
		}
		for _, c := range posts {
			p := c.Data
			if p.Title == "" {
				continue
			}
			fmt.Fprintf(&b, "<h2>%s</h2><p>u/%s · %d points · %d comments</p>", esc(p.Title), esc(p.Author), p.Score, p.NumComments)
			writeRedditText(&b, p.Selftext)
		}
	}
	b.WriteString("</article>")
	return b.String(), title, true
}

func writeRedditText(b *strings.Builder, text string) {
	for _, para := range strings.Split(strings.TrimSpace(text), "\n\n") {
		if para = strings.TrimSpace(para); para != "" {
			fmt.Fprintf(b, "<p>%s</p>", html.EscapeString(para))
		}
	}
}

func writeRedditComments(b *strings.Builder, comments []redditThing, depth int, n *int) {
	for _, c := range comments {
		if *n >= maxRedditComments {
			return
		}
		if c.Kind != "t1" || c.Data.Body == "" {
			continue
		}
		*n++
		fmt.Fprintf(b, "<blockquote><p>u/%s (%d points)%s:</p>", html.EscapeString(c.Data.Author), c.Data.Score, strings.Repeat(" ↳", depth))
		writeRedditText(b, c.Data.Body)
		b.WriteString("</blockquote>")
		if len(c.Data.Replies) > 0 && c.Data.Replies[0] == '{' && depth < 2 {
			var replies redditThing
			if json.Unmarshal(c.Data.Replies, &replies) == nil {
				writeRedditComments(b, replies.Data.Children, depth+1, n)
			}
		}
	}
}
