package htmlmd

// fetch_url's extraction: the page's main content with go-trafilatura, the cleaned page instead on hub and list pages, as
// Markdown.

import (
	"strings"

	"github.com/JohannesKaufmann/html-to-markdown/v2/converter"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/base"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/commonmark"
	"github.com/JohannesKaufmann/html-to-markdown/v2/plugin/table"
	"github.com/PuerkitoBio/goquery"
)

// PageMarkdown converts the content to Markdown with headings, emphasis,
// links, lists, code and tables. Relative links are made absolute
// against base; pictures and embeds are left out. The text isn't escaped
// (q8_0, not q8\_0): a model reads it, nothing renders it.
var pageMDConverter = converter.NewConverter(converter.WithEscapeMode(converter.EscapeModeDisabled), converter.WithPlugins(base.NewBasePlugin(),
	commonmark.NewCommonmarkPlugin(commonmark.WithListEndComment(false)), table.NewTablePlugin()))

func PageMarkdown(contentHTML, base string) string {
	doc, err := goquery.NewDocumentFromReader(strings.NewReader(contentHTML))
	if err != nil {
		return ""
	}
	doc.Find("img, picture, source, video, audio, iframe, object, embed, canvas, svg, script, style, noscript, template").Remove()
	md, err := pageMDConverter.ConvertNode(doc.Selection.Nodes[0], converter.WithDomain(base))
	if err != nil {
		return strings.TrimSpace(doc.Text())
	}
	return strings.TrimSpace(string(md))
}
