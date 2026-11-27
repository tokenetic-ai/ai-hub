package ui

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// topLevel is the source of a top-level declaration in app.js: a one-line
// "const name = ...;" or a "function name(" up to its closing brace at the
// start of a line.
func topLevel(t *testing.T, src, name string) string {
	t.Helper()
	if i := strings.Index(src, "\nconst "+name+" = "); i >= 0 {
		end := strings.Index(src[i+1:], "\n")
		return src[i+1 : i+1+end]
	}
	i := strings.Index(src, "\nfunction "+name+"(")
	if i < 0 {
		t.Fatalf("app.js has no %s", name)
	}
	end := strings.Index(src[i:], "\n}\n")
	if end < 0 {
		t.Fatalf("%s has no end", name)
	}
	return src[i+1 : i+end+2]
}

// replyTag is every tag the inline renderer may make. Model text is escaped,
// so any other tag, or an attribute it doesn't know, came from a reply.
var replyTag = regexp.MustCompile(`^(?:<a href="https?://[^"<>]*" target="_blank" rel="noopener noreferrer">|</a>|</?(?:strong|em|del|code)>)$`)

// TestRepliesCantMakeHTML runs the chat's inline markdown (links, emphasis,
// code) over model text built to break out of a link, and checks that only
// the renderer's own tags come out, each link an http(s) href in quotes.
func TestRepliesCantMakeHTML(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node isn't installed")
	}
	b, err := os.ReadFile("static/app.js")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	var code strings.Builder
	for _, name := range []string{"esc", "emph", "inline"} {
		code.WriteString(topLevel(t, src, name) + "\n")
	}
	cases := map[string]string{
		"link in a link's address":  "[click me](https://a.example/(https://x/onmouseover=window.pwned=1//) ok",
		"quote in an address":       `[x](https://a.example/"onmouseover="alert(1)) and https://b.example/"onfocus="x`,
		"tag in link text":          `[<img src=x onerror=alert(1)>](https://a.example)`,
		"address in link text":      "[see https://x.example/a onmouseover=1](https://a.example)",
		"javascript address":        "[x](javascript:alert(1)) <javascript:alert(1)>",
		"bare address after (":      "(https://a.example/(https://b.example/\" onmouseover=x//)",
		"code with an address":      "`https://a.example/\" x=\"` and [`code`](https://b.example)",
		"emphasis around addresses": "**https://a.example** *see https://b.example/x* _https://c.example_ ~~https://d.example~~",
		"entities":                  "https://a.example/?q=1&lt;2&amp;b=\"3\" [a&b](https://c.example/?a=1&b=2)",
	}
	in, _ := json.Marshal(cases)
	code.WriteString("const cases = " + string(in) + ";\nconst out = {};\nfor (const k in cases) out[k] = inline(cases[k]);\nprocess.stdout.write(JSON.stringify(out));\n")
	script := filepath.Join(t.TempDir(), "render.js")
	if err := os.WriteFile(script, []byte(code.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := exec.Command(node, script).CombinedOutput()
	if err != nil {
		t.Fatalf("node: %v\n%s", err, res)
	}
	var got map[string]string
	if err := json.Unmarshal(res, &got); err != nil {
		t.Fatalf("%v: %s", err, res)
	}
	tag := regexp.MustCompile(`<[^>]*>?`)
	for name, html := range got {
		for _, tg := range tag.FindAllString(html, -1) {
			if !replyTag.MatchString(tg) {
				t.Errorf("%s: the reply made %q in %s", name, tg, html)
			}
		}
		if strings.Count(html, "<a ") != strings.Count(html, "</a>") {
			t.Errorf("%s: unbalanced links in %s", name, html)
		}
	}
	// What renders still renders: one link each, the address escaped.
	for name, want := range map[string]string{
		"link in a link's address": `<a href="https://a.example/(https://x/onmouseover=window.pwned=1//" target="_blank" rel="noopener noreferrer">click me</a>`,
		"entities":                 `<a href="https://c.example/?a=1&amp;b=2" target="_blank" rel="noopener noreferrer">a&amp;b</a>`,
		"code with an address":     `<a href="https://b.example" target="_blank" rel="noopener noreferrer"><code>code</code></a>`,
	} {
		if !strings.Contains(got[name], want) {
			t.Errorf("%s: want %s in\n%s", name, want, got[name])
		}
	}
	if want := `<em>see <a href="https://b.example/x" target="_blank" rel="noopener noreferrer">https://b.example/x</a></em>`; !strings.Contains(got["emphasis around addresses"], want) {
		t.Errorf("emphasis around a bare address: want %s in\n%s", want, got["emphasis around addresses"])
	}
}
