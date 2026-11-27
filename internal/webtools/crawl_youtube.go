package webtools

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// YouTube videos are answered from YouTube's own APIs instead of the page
// (which a browser renders as a player and little text): the video's title,
// channel and description, then its transcript. The approach follows
// github.com/horiagug/youtube-transcript-api-go (MIT): the watch page gives
// the Innertube API key, the player API asked as the Android client lists the
// caption tracks, and a track's URL gives the transcript. YouTube changes these
// internal APIs from time to time; any failure falls back to the browser.

var (
	youTubeIDPattern  = regexp.MustCompile(`^[A-Za-z0-9_-]{11}$`)
	innertubeKeyRegex = regexp.MustCompile(`"INNERTUBE_API_KEY":\s*"([A-Za-z0-9_-]+)"`)
)

const (
	youTubeBase       = "https://www.youtube.com"
	innertubeClient   = "ANDROID"
	innertubeVersion  = "20.10.38"
	maxYouTubeBytes   = 4 << 20
	transcriptChunk   = 30.0 // seconds of transcript per paragraph
	youTubeUserAgent  = "Mozilla/5.0 (X11; Linux x86_64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/155.0.0.0 Safari/537.36"
	youTubeConsentCks = "CONSENT=YES+cb.20210328-17-p0.en+FX+000; SOCS=CAI"
)

// youTubeVideoID is the video a URL plays, or "".
func youTubeVideoID(u *url.URL) string {
	host := strings.TrimPrefix(strings.ToLower(u.Hostname()), "www.")
	var id string
	switch {
	case host == "youtu.be":
		id = strings.Trim(u.Path, "/")
	case host == "youtube.com" || host == "m.youtube.com" || host == "music.youtube.com":
		switch {
		case u.Path == "/watch":
			id = u.Query().Get("v")
		case strings.HasPrefix(u.Path, "/shorts/"), strings.HasPrefix(u.Path, "/embed/"), strings.HasPrefix(u.Path, "/live/"):
			id = strings.SplitN(strings.Trim(u.Path, "/"), "/", 3)[1]
		}
	}
	if youTubeIDPattern.MatchString(id) {
		return id
	}
	return ""
}

type captionTrack struct {
	BaseURL      string `json:"baseUrl"`
	LanguageCode string `json:"languageCode"`
	Kind         string `json:"kind"`
}

type playerResponse struct {
	PlayabilityStatus struct {
		Status string `json:"status"`
		Reason string `json:"reason"`
	} `json:"playabilityStatus"`
	VideoDetails struct {
		Title            string `json:"title"`
		Author           string `json:"author"`
		ShortDescription string `json:"shortDescription"`
		LengthSeconds    string `json:"lengthSeconds"`
	} `json:"videoDetails"`
	Captions struct {
		Renderer struct {
			Tracks []captionTrack `json:"captionTracks"`
		} `json:"playerCaptionsTracklistRenderer"`
	} `json:"captions"`
}

func (f *siteFetcher) youTube(ctx context.Context, id string) (*RenderResult, error) {
	page, err := f.youTubeGet(ctx, http.MethodGet, f.youtubeBase+"/watch?v="+id, nil)
	if err != nil {
		return nil, fmt.Errorf("youtube watch page: %w", err)
	}
	m := innertubeKeyRegex.FindSubmatch(page)
	if m == nil {
		return nil, fmt.Errorf("youtube: no API key in the watch page")
	}
	body, _ := json.Marshal(map[string]interface{}{
		"context": map[string]interface{}{"client": map[string]interface{}{
			"clientName": innertubeClient, "clientVersion": innertubeVersion, "hl": "en",
		}},
		"videoId": id,
	})
	raw, err := f.youTubeGet(ctx, http.MethodPost, f.youtubeBase+"/youtubei/v1/player?key="+string(m[1]), body)
	if err != nil {
		return nil, fmt.Errorf("youtube player: %w", err)
	}
	var pr playerResponse
	if err := json.Unmarshal(raw, &pr); err != nil {
		return nil, fmt.Errorf("youtube player: %w", err)
	}
	if pr.VideoDetails.Title == "" {
		return nil, fmt.Errorf("youtube: %s %s", pr.PlayabilityStatus.Status, pr.PlayabilityStatus.Reason)
	}
	var lines []transcriptLine
	if track, ok := bestTrack(pr.Captions.Renderer.Tracks); ok {
		xmlBody, err := f.youTubeGet(ctx, http.MethodGet, strings.ReplaceAll(track.BaseURL, "&fmt=srv3", ""), nil)
		if err == nil {
			lines = parseTranscript(xmlBody)
		}
	}
	return videoPage(pr, lines), nil
}

func (f *siteFetcher) youTubeGet(ctx context.Context, method, endpoint string, body []byte) ([]byte, error) {
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, rd)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", youTubeUserAgent)
	req.Header.Set("Accept-Language", "en-US,en;q=0.9")
	req.Header.Set("Cookie", youTubeConsentCks)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := f.client.Do(req)
	if err != nil {
		return nil, withoutQuery(err)
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxYouTubeBytes))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return out, nil
}

// bestTrack prefers a manual English track, then an auto-generated English
// one, then a manual track in any language, then any track.
func bestTrack(tracks []captionTrack) (captionTrack, bool) {
	rank := func(t captionTrack) int {
		english := strings.HasPrefix(strings.ToLower(t.LanguageCode), "en")
		manual := t.Kind != "asr"
		switch {
		case english && manual:
			return 0
		case english:
			return 1
		case manual:
			return 2
		}
		return 3
	}
	best, found := captionTrack{}, false
	for _, t := range tracks {
		if t.BaseURL == "" {
			continue
		}
		if !found || rank(t) < rank(best) {
			best, found = t, true
		}
	}
	return best, found
}

type transcriptLine struct {
	start float64
	text  string
}

// parseTranscript reads both caption formats: <transcript><text start=…>
// and the srv3 <timedtext><body><p t=…ms>.
func parseTranscript(body []byte) []transcriptLine {
	var doc struct {
		Texts []struct {
			Start string `xml:"start,attr"`
			Text  string `xml:",chardata"`
		} `xml:"text"`
		Body struct {
			Ps []struct {
				T     string `xml:"t,attr"`
				Text  string `xml:",chardata"`
				Spans []struct {
					Text string `xml:",chardata"`
				} `xml:"s"`
			} `xml:"p"`
		} `xml:"body"`
	}
	if err := xml.Unmarshal(body, &doc); err != nil {
		return nil
	}
	var out []transcriptLine
	for _, t := range doc.Texts {
		s, _ := strconv.ParseFloat(t.Start, 64)
		out = append(out, transcriptLine{start: s, text: cleanCaption(t.Text)})
	}
	for _, p := range doc.Body.Ps {
		ms, _ := strconv.ParseFloat(p.T, 64)
		text := p.Text
		for _, s := range p.Spans {
			text += s.Text
		}
		out = append(out, transcriptLine{start: ms / 1000, text: cleanCaption(text)})
	}
	return out
}

var captionTags = regexp.MustCompile(`<[^>]*>`)

func cleanCaption(s string) string {
	s = html.UnescapeString(captionTags.ReplaceAllString(html.UnescapeString(s), ""))
	return strings.Join(strings.Fields(s), " ")
}

func clock(seconds float64) string {
	s := int(seconds)
	if s >= 3600 {
		return fmt.Sprintf("%d:%02d:%02d", s/3600, s/60%60, s%60)
	}
	return fmt.Sprintf("%d:%02d", s/60, s%60)
}

// videoPage is a video as a small HTML page: title, channel, length,
// description, then the transcript in paragraphs of about 30 seconds, each
// with its start time. Without a transcript and with little description it
// is only a citation (ContentKind "metadata").
func videoPage(pr playerResponse, lines []transcriptLine) *RenderResult {
	esc := html.EscapeString
	d := pr.VideoDetails
	var b strings.Builder
	fmt.Fprintf(&b, "<!DOCTYPE html><html><head><title>%s</title>", esc(d.Title))
	if d.Author != "" {
		fmt.Fprintf(&b, `<meta name="author" content="%s">`, esc(d.Author))
	}
	fmt.Fprintf(&b, "</head><body><article><h1>%s</h1>", esc(d.Title))
	var meta []string
	if d.Author != "" {
		meta = append(meta, "Channel: "+d.Author)
	}
	if n, err := strconv.Atoi(d.LengthSeconds); err == nil && n > 0 {
		meta = append(meta, "Length: "+clock(float64(n)))
	}
	if len(meta) > 0 {
		fmt.Fprintf(&b, "<p>%s.</p>", esc(strings.Join(meta, ". ")))
	}
	if desc := strings.TrimSpace(d.ShortDescription); desc != "" {
		b.WriteString("<h2>Description</h2>")
		for _, para := range strings.Split(desc, "\n\n") {
			if para = strings.TrimSpace(para); para != "" {
				fmt.Fprintf(&b, "<p>%s</p>", strings.ReplaceAll(esc(para), "\n", "<br>"))
			}
		}
	}
	words := 0
	if len(lines) > 0 {
		b.WriteString("<h2>Transcript</h2>")
		var para []string
		paraStart := lines[0].start
		flush := func() {
			if len(para) > 0 {
				fmt.Fprintf(&b, "<p>[%s] %s</p>", clock(paraStart), esc(strings.Join(para, " ")))
				para = para[:0]
			}
		}
		for _, l := range lines {
			if l.text == "" {
				continue
			}
			if len(para) > 0 && l.start-paraStart >= transcriptChunk {
				flush()
			}
			if len(para) == 0 {
				paraStart = l.start
			}
			para = append(para, l.text)
			words += len(strings.Fields(l.text))
		}
		flush()
	}
	b.WriteString("</article></body></html>")
	res := &RenderResult{HTML: b.String(), StatusCode: http.StatusOK, Title: d.Title}
	if words == 0 && len(strings.TrimSpace(d.ShortDescription)) < 300 {
		res.ContentKind = "metadata"
	}
	return res
}
