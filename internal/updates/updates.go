// Package updates asks GitHub whether a newer AI Hub release is out, so the
// admin hears about new versions (and security fixes) without watching the
// project page. It only reads the public "latest release" record: nothing
// about this AI Hub is sent but its version, in the User-Agent.
package updates

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// LatestURL is GitHub's record of AI Hub's newest release (drafts and
// pre-releases are left out by GitHub).
const LatestURL = "https://api.github.com/repos/tokenetic-ai/ai-hub/releases/latest"

// pagePrefix is where a release's notes must live for AI Hub to link to
// them; any other link in the record is dropped.
const pagePrefix = "https://github.com/tokenetic-ai/ai-hub/releases/"

// maxBody caps the release record; real ones are a few KB.
const maxBody = 1 << 20

// securityMark is how a security release is marked: its title ends with
// "(security fix)", for example "v0.3.1 (security fix)".
const securityMark = "(security fix)"

// Release is the newest release, as the admin sees it.
type Release struct {
	Version   string    `json:"latest"`
	URL       string    `json:"url,omitempty"`
	Security  bool      `json:"security,omitempty"`
	Published time.Time `json:"published,omitempty"`
}

type record struct {
	TagName     string    `json:"tag_name"`
	Name        string    `json:"name"`
	HTMLURL     string    `json:"html_url"`
	PublishedAt time.Time `json:"published_at"`
}

// Check fetches the newest release from url (LatestURL outside tests) and
// reports whether it is newer than current. No release yet (GitHub answers
// 404) is not an error: it gives an empty Release and false.
func Check(ctx context.Context, client *http.Client, url, current string) (Release, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return Release{}, false, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "ai-hub/"+current)
	resp, err := client.Do(req)
	if err != nil {
		return Release{}, false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Release{}, false, nil
	}
	if resp.StatusCode != http.StatusOK {
		return Release{}, false, fmt.Errorf("GitHub answered %s", resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return Release{}, false, err
	}
	if len(body) > maxBody {
		return Release{}, false, errors.New("GitHub's answer is too large")
	}
	var rec record
	if err := json.Unmarshal(body, &rec); err != nil {
		return Release{}, false, fmt.Errorf("reading GitHub's answer: %w", err)
	}
	if !IsRelease(rec.TagName) {
		return Release{}, false, nil
	}
	r := Release{
		Version:   rec.TagName,
		Security:  strings.HasSuffix(strings.ToLower(strings.TrimSpace(rec.Name)), securityMark),
		Published: rec.PublishedAt,
	}
	if strings.HasPrefix(rec.HTMLURL, pagePrefix) && !strings.ContainsAny(rec.HTMLURL, "\"'<> ") {
		r.URL = rec.HTMLURL
	}
	return r, Newer(current, r.Version), nil
}

// IsRelease reports whether v is a release version, vMAJOR.MINOR.PATCH, with
// optional build metadata ("+dirty"). Development builds ("dev", "") and Go
// pseudo-versions (v0.0.0-20261125…-abcdef) aren't: they can't be compared
// with releases.
func IsRelease(v string) bool {
	_, ok := parse(v)
	return ok
}

// Newer reports whether latest is a later release than current. Either one
// not being a release gives false.
func Newer(current, latest string) bool {
	c, ok1 := parse(current)
	l, ok2 := parse(latest)
	if !ok1 || !ok2 {
		return false
	}
	for i := range c {
		if l[i] != c[i] {
			return l[i] > c[i]
		}
	}
	return false
}

func parse(v string) ([3]int, bool) {
	var n [3]int
	v, _, _ = strings.Cut(v, "+")
	rest, ok := strings.CutPrefix(v, "v")
	if !ok {
		return n, false
	}
	parts := strings.Split(rest, ".")
	if len(parts) != 3 {
		return n, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 9 || strings.TrimLeft(p, "0123456789") != "" {
			return n, false
		}
		x, err := strconv.Atoi(p)
		if err != nil {
			return n, false
		}
		n[i] = x
	}
	return n, true
}
