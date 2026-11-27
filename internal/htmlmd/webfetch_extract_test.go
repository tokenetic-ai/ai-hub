package htmlmd

import (
	"strings"
	"testing"
)

// Headings, emphasis, links, lists and code stay, not only tables.
func TestPageMarkdownKeepsStructure(t *testing.T) {
	in := `<h1>Main</h1><h2>Section</h2><p>Hello <strong>World</strong> and <em>you</em>, see <a href="/docs/x">the docs</a>.</p>
<ul><li>first</li><li>second</li></ul><ol><li>one</li></ol><pre><code>go test ./...</code></pre><p>Inline <code>x := 1</code>.</p>
<blockquote><p>Quoted.</p></blockquote><p>Use q8_0 and snake_case_names.</p><img src="/big.png" alt="pic"><iframe src="https://ads.example/"></iframe>
<table><thead><tr><th>Name</th><th>Age</th></tr></thead><tbody><tr><td>Alice</td><td>30</td></tr></tbody></table>`
	md := PageMarkdown(in, "https://example.com/blog/post")
	for _, want := range []string{"# Main", "## Section", "**World**", "*you*", "[the docs](https://example.com/docs/x)", "- first", "1. one",
		"```\ngo test ./...\n```", "`x := 1`", "> Quoted.", "Use q8_0 and snake_case_names.", "| Name  | Age |", "| Alice | 30  |"} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown lacks %q:\n%s", want, md)
		}
	}
	for _, gone := range []string{"<", "big.png", "ads.example", "THE END"} {
		if strings.Contains(md, gone) {
			t.Errorf("markdown has %q:\n%s", gone, md)
		}
	}
}
