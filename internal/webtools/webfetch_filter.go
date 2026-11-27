package webtools

// fetch_url's focus: keeps the parts of a long page about a query (BM25 over
// the page's blocks).

import (
	"bytes"
	"math"
	"strings"
	"unicode"

	nethtml "golang.org/x/net/html"
	"golang.org/x/net/html/atom"
)

// Pages this short are kept whole. Otherwise the filter keeps at least a
// quarter of the text, and at least bm25MinKeptChars, by widening the context
// around the matches; a page nothing matches is kept whole (it may matter in
// words the query doesn't use).
const (
	bm25KeepAllChars = 8000
	bm25MinKeptShare = 0.25
	bm25MinKeptChars = 4000
	bm25K1           = 1.2
	bm25B            = 0.75
)

// focusGap stands where the filter left blocks out.
const (
	focusGap     = "[…]"
	focusGapHTML = "<p>" + focusGap + "</p>"
)

type textBlock struct {
	node    *nethtml.Node
	text    string
	heading bool
	terms   map[string]int
	length  int
	score   float64
}

// focusHTML keeps the parts of an HTML text relevant to query: block by
// block (paragraphs, headings, whole tables and lists, quotes, code), every
// heading, each relevant block with its neighbours, in their order, with a
// marker where something was left out. Words match by stem ("recycling",
// "recycled") and without punctuation; stop words in the query are ignored.
func focusHTML(content, query string) string {
	qterms := queryTerms(query)
	if len(qterms) == 0 {
		return content
	}
	root, err := nethtml.Parse(strings.NewReader(content))
	if err != nil {
		return content
	}
	var blocks []*textBlock
	collectBlocks(root, &blocks)
	keep := focusBlocks(blocks, qterms)
	if keep == nil {
		return content
	}
	var out bytes.Buffer
	out.WriteString("<article>")
	gap := false
	for i, b := range blocks {
		if !keep[i] {
			gap = true
			continue
		}
		if gap {
			out.WriteString(focusGapHTML)
			gap = false
		}
		_ = nethtml.Render(&out, b.node)
	}
	if gap {
		out.WriteString(focusGapHTML)
	}
	out.WriteString("</article>")
	return out.String()
}

// focusText is focusHTML for plain text or Markdown (a document read by
// Tika): its blocks are the paragraphs between blank lines.
func focusText(text, query string) string {
	qterms := queryTerms(query)
	if len(qterms) == 0 {
		return text
	}
	var blocks []*textBlock
	var paras []string
	for _, p := range strings.Split(text, "\n\n") {
		if strings.TrimSpace(p) == "" {
			continue
		}
		paras = append(paras, p)
		heading := strings.HasPrefix(strings.TrimSpace(p), "#")
		blocks = append(blocks, &textBlock{text: strings.Join(strings.Fields(p), " "), heading: heading})
	}
	keep := focusBlocks(blocks, qterms)
	if keep == nil {
		return text
	}
	var out []string
	gap := false
	for i, p := range paras {
		if !keep[i] {
			gap = true
			continue
		}
		if gap {
			out = append(out, focusGap)
			gap = false
		}
		out = append(out, p)
	}
	if gap {
		out = append(out, focusGap)
	}
	return strings.Join(out, "\n\n")
}

// focusBlocks scores blocks and picks those to keep; nil keeps all.
func focusBlocks(blocks []*textBlock, qterms []string) []bool {
	total := 0
	for _, b := range blocks {
		total += len(b.text)
	}
	if len(blocks) == 0 || total <= bm25KeepAllChars {
		return nil
	}
	df := map[string]int{}
	avg := 0.0
	for _, b := range blocks {
		b.terms = map[string]int{}
		for _, w := range pageTokens(b.text) {
			b.terms[w]++
			b.length++
		}
		for _, q := range qterms {
			if b.terms[q] > 0 {
				df[q]++
			}
		}
		avg += float64(b.length)
	}
	n := float64(len(blocks))
	avg /= n
	if avg == 0 {
		avg = 1
	}
	for _, b := range blocks {
		for _, q := range qterms {
			tf := float64(b.terms[q])
			if tf == 0 {
				continue
			}
			idf := math.Log(1 + (n-float64(df[q])+0.5)/(float64(df[q])+0.5))
			b.score += idf * tf * (bm25K1 + 1) / (tf + bm25K1*(1-bm25B+bm25B*float64(b.length)/avg))
		}
	}
	var matches []int
	for i, b := range blocks {
		if b.score > 0 {
			matches = append(matches, i)
		}
	}
	if len(matches) == 0 {
		return nil
	}
	target := min(total, max(bm25MinKeptChars, int(bm25MinKeptShare*float64(total))))
	keep := make([]bool, len(blocks))
	kept := 0
	mark := func(i int) {
		if !keep[i] {
			keep[i] = true
			if !blocks[i].heading {
				kept += len(blocks[i].text)
			}
		}
	}
	for i, b := range blocks {
		if b.heading {
			mark(i)
		}
	}
	// Each match with its neighbours, then wider context, nearest first,
	// until the target is reached.
	for radius := 1; radius <= len(blocks); radius++ {
		for _, m := range matches {
			for j := max(0, m-radius); j <= min(len(blocks)-1, m+radius); j++ {
				mark(j)
			}
		}
		if kept >= target {
			break
		}
	}
	return keep
}

var blockAtoms = map[atom.Atom]bool{
	atom.P: true, atom.Pre: true, atom.Blockquote: true, atom.Table: true, atom.Ul: true, atom.Ol: true,
	atom.Dl: true, atom.Figure: true, atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true,
	atom.H5: true, atom.H6: true, atom.Li: true, atom.Td: true, atom.Th: true, atom.Dt: true, atom.Dd: true,
}

var headingAtoms = map[atom.Atom]bool{atom.H1: true, atom.H2: true, atom.H3: true, atom.H4: true, atom.H5: true, atom.H6: true}

var skipAtoms = map[atom.Atom]bool{atom.Script: true, atom.Style: true, atom.Noscript: true, atom.Template: true, atom.Head: true}

// collectBlocks walks n in document order, taking block elements whole and
// containers that hold text but no blocks as one block each.
func collectBlocks(n *nethtml.Node, out *[]*textBlock) {
	if n.Type == nethtml.ElementNode {
		if skipAtoms[n.DataAtom] {
			return
		}
		if blockAtoms[n.DataAtom] || (n.FirstChild != nil && !hasBlock(n) && n.DataAtom != atom.Body && n.DataAtom != atom.Html) {
			text := strings.Join(strings.Fields(nodeText(n)), " ")
			if text != "" {
				*out = append(*out, &textBlock{node: n, text: text, heading: headingAtoms[n.DataAtom]})
			}
			return
		}
	}
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == nethtml.TextNode && n.Type == nethtml.ElementNode && strings.TrimSpace(c.Data) != "" && hasBlock(n) {
			// Loose text between blocks: its own block, kept with them.
			*out = append(*out, &textBlock{node: &nethtml.Node{Type: nethtml.ElementNode, Data: "p", DataAtom: atom.P,
				FirstChild: &nethtml.Node{Type: nethtml.TextNode, Data: c.Data}}, text: strings.Join(strings.Fields(c.Data), " ")})
			continue
		}
		collectBlocks(c, out)
	}
}

func hasBlock(n *nethtml.Node) bool {
	for c := n.FirstChild; c != nil; c = c.NextSibling {
		if c.Type == nethtml.ElementNode && (blockAtoms[c.DataAtom] || c.DataAtom == atom.Div || c.DataAtom == atom.Section ||
			c.DataAtom == atom.Article || c.DataAtom == atom.Main || hasBlock(c)) {
			return true
		}
	}
	return false
}

func nodeText(n *nethtml.Node) string {
	var b strings.Builder
	var walk func(*nethtml.Node)
	walk = func(n *nethtml.Node) {
		if n.Type == nethtml.ElementNode && skipAtoms[n.DataAtom] {
			return
		}
		if n.Type == nethtml.TextNode {
			b.WriteString(n.Data)
			b.WriteByte(' ')
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(n)
	return b.String()
}

var focusStopWords = map[string]bool{
	"a": true, "an": true, "the": true, "of": true, "and": true, "or": true, "in": true, "on": true, "for": true,
	"to": true, "with": true, "by": true, "vs": true, "versus": true, "how": true, "what": true, "which": true,
	"is": true, "are": true, "do": true, "does": true, "from": true, "at": true, "as": true, "its": true,
	"their": true, "this": true, "that": true, "these": true, "those": true, "be": true, "it": true, "into": true,
	"about": true, "between": true, "than": true, "why": true, "when": true, "who": true, "can": true,
	"vs.": true, "e.g": true, "i.e": true, "use": true, "using": true,
}

// queryTerms are the query's stemmed words, stop words and repeats out.
func queryTerms(query string) []string {
	seen := map[string]bool{}
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(query), notWordRune) {
		if focusStopWords[w] {
			continue
		}
		s := pageStem(w)
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}

// pageTokens are text's stemmed words.
func pageTokens(text string) []string {
	words := strings.FieldsFunc(strings.ToLower(text), notWordRune)
	out := words[:0]
	for _, w := range words {
		if s := pageStem(w); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func notWordRune(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }

// pageStem is a light English stemmer: enough to match "battery" with
// "batteries" and "recycle" with "recycling" and "recycled".
func pageStem(w string) string {
	if len(w) <= 3 {
		return w
	}
	switch {
	case strings.HasSuffix(w, "ies") && len(w) > 4:
		w = w[:len(w)-3] + "y"
	case strings.HasSuffix(w, "ing") && len(w) > 5:
		w = w[:len(w)-3]
	case strings.HasSuffix(w, "ed") && len(w) > 4:
		w = w[:len(w)-2]
	case strings.HasSuffix(w, "es") && len(w) > 4 && !strings.HasSuffix(w, "ses"):
		w = w[:len(w)-2]
	case strings.HasSuffix(w, "s") && !strings.HasSuffix(w, "ss") && len(w) > 3:
		w = w[:len(w)-1]
	}
	if strings.HasSuffix(w, "e") && len(w) > 4 {
		w = w[:len(w)-1]
	}
	return w
}

// blockText is an HTML text as plain text, one paragraph per block.
func blockText(content string) string {
	root, err := nethtml.Parse(strings.NewReader(content))
	if err != nil {
		return content
	}
	var blocks []*textBlock
	collectBlocks(root, &blocks)
	parts := make([]string, 0, len(blocks))
	for _, b := range blocks {
		parts = append(parts, b.text)
	}
	return strings.Join(parts, "\n\n")
}
