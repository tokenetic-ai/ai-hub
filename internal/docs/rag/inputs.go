package rag

import (
	"errors"
	"strings"

	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

// CutTokens cuts s to about n estimated tokens, at a character boundary.
func CutTokens(s string, n int) string {
	for n > 0 {
		t := EstimateTokens(s)
		if t <= n {
			return s
		}
		s = textx.CutUTF8(s, max(len(s)*n/t*19/20, 1))
	}
	return s
}

// ErrRerankSlow: the reranker wouldn't get through enough candidates before
// the time limit, going by how fast it was so far.
var ErrRerankSlow = errors.New("it would take too long")

// ChunkBody is a chunk's text with a cut table's header rows: what the
// keyword index and the model read.
func ChunkBody(c RagChunk) string {
	if c.Lead != "" {
		return c.Lead + "\n" + c.Text
	}
	return c.Text
}

// EmbedInput is a chunk as the embedder reads it: the source's title and
// heading path, its context (the summary, then the passage's own
// description), then its text.
func EmbedInput(head string, c RagChunk) string { return JoinInput(head, c.Ctx, c.PCtx, ChunkBody(c)) }

func JoinInput(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "\n\n")
}

// ChunkHead is a chunk's head as the index has it: "title › heading path".
func ChunkHead(title, section string) string {
	if section == "" {
		return title
	}
	if title == "" {
		return section
	}
	return title + " › " + section
}
