package store

import (
	"encoding/json"
)

// DocRef is one source, or one passage of it, as the model saw it: N is its
// number. A passage has its byte range in the source's text (End > 0), its
// pages and heading path.
type DocRef struct {
	N       int    `json:"n"`
	ID      string `json:"id"`
	Name    string `json:"name"`
	Pages   int    `json:"pages,omitempty"`
	Tokens  int    `json:"tokens"`
	Page    int    `json:"page,omitempty"`
	PageTo  int    `json:"page_to,omitempty"`
	Start   int    `json:"start,omitempty"`
	End     int    `json:"end,omitempty"`
	Section string `json:"section,omitempty"`
}

// MsgDocs is what a user message in retrieval mode is sent with, stored with
// it: the passages block exactly as the model got it, and what's in it.
type MsgDocs struct {
	Text   string   `json:"text"`
	Given  []DocRef `json:"given"`
	Tokens int      `json:"tokens"`
	// Pending counts the checked sources that weren't in the index yet: a
	// reply written again searches again while any were.
	Pending int `json:"pending,omitempty"`
	// Search is how they were found (searchInfo.text), SearchMs how long
	// it took (with the query plan).
	Search   string `json:"search,omitempty"`
	SearchMs int64  `json:"search_ms,omitempty"`
	// Queries are what the query plan searched for, when it rewrote the
	// message (model output: shown escaped).
	Queries []string `json:"queries,omitempty"`
	// Weak: no passage was a close match (the reranker's best score under
	// its floor); the closest were sent, marked so.
	Weak bool `json:"weak,omitempty"`
	// NoSearch: the query plan said the message needs no search. Given then
	// holds the passages of the latest earlier message that had them, which
	// the reply may still cite by their numbers.
	NoSearch bool `json:"no_search,omitempty"`
	// Stub, once set, goes to the model in place of Text: a later reply
	// needed the room (fitPassages). Text and Given stay for the record.
	Stub string `json:"stub,omitempty"`
}

// Sent is what goes to the model with the message.
func (md *MsgDocs) Sent() string {
	if md.Stub != "" {
		return md.Stub
	}
	return md.Text
}

func ParseMsgDocs(raw string) *MsgDocs {
	if raw == "" {
		return nil
	}
	var md MsgDocs
	if json.Unmarshal([]byte(raw), &md) != nil || md.Text == "" {
		return nil
	}
	return &md
}
