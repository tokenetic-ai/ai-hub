package rag

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/store"
	"github.com/tokenetic-ai/ai-hub/internal/textx"
)

func TestScopeTokensSurviveTheStemmer(t *testing.T) {
	x := openTestRAG(t)
	// Hex ids ending like English words: porter would cut -e, -ed, -eed.
	ids := []string{"a1b2c3d4e5f6a7b8ce", "a1b2c3d4e5f6a7b8ed", "a1b2c3d4e5f6a7bbed", "0123456789abcdeeed", "deadbeefcafebabe00"}
	for i, id := range ids {
		indexText(t, x, store.ProjectDoc{ID: id, ProjectID: ids[(i+1)%len(ids)], Name: "n.md"}, "plain words", wordSize)
	}
	ctx := context.Background()
	conn, err := x.Db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, `CREATE VIRTUAL TABLE temp.vocab USING fts5vocab(main, 'chunks_fts', 'row')`); err != nil {
		t.Fatal(err)
	}
	rows, err := conn.QueryContext(ctx, `SELECT term FROM temp.vocab`)
	if err != nil {
		t.Fatal(err)
	}
	terms := map[string]bool{}
	for rows.Next() {
		var s string
		rows.Scan(&s)
		terms[s] = true
	}
	rows.Close()
	for _, id := range ids {
		for _, tok := range []string{ScopeProject(id), ScopeDoc(id)} {
			if !terms[tok] {
				t.Errorf("scope token %s was changed by the tokenizer", tok)
			}
		}
	}
	// Without the trailing digit porter would change them: what the 0 is for.
	indexText(t, x, store.ProjectDoc{ID: "ffffffffffffffff01", ProjectID: "x", Name: "n.md"}, "pa1b2c3d4e5f6a7b8ce", wordSize)
	rows, _ = conn.QueryContext(ctx, `SELECT term FROM temp.vocab WHERE term LIKE 'pa1b2c3d4e5f6a7b8c%'`)
	var got []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		got = append(got, s)
	}
	rows.Close()
	if !reflect.DeepEqual(got, []string{"pa1b2c3d4e5f6a7b8c", "pa1b2c3d4e5f6a7b8ce0"}) {
		t.Errorf("a bare id in the text: %v", got)
	}
}

func TestKeywordQueries(t *testing.T) {
	got := RagTerms(`What does the "Report" say about turbines, AND NEAR(x) the 2024 figures? A b 7 turbines`)
	want := []string{"report", "turbines", "near", "2024", "figures", "7"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("terms: %q, want %q", got, want)
	}
	var many []string
	for i := range 30 {
		many = append(many, strings.Repeat("w", 2+i%5)+fmt.Sprint(i))
	}
	if n := len(RagTerms(strings.Join(many, " "))); n != maxQueryTerms {
		t.Errorf("%d terms", n)
	}
	if FtsString(`a"b`) != `"a""b"` {
		t.Error("quote")
	}
	p, a, b, c := "aaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbb", "cccccccccccccccccc", "dddddddddddddddddd"
	terms := []string{"wind", "and"}
	for _, tc := range []struct {
		scope   RagScope
		withCtx bool
		want    string
	}{
		{RagScope{ProjectID: p, Docs: []string{a, b}}, true, `scope : "paaaaaaaaaaaaaaaaaa0" AND {text head ctx} : ("wind" OR "and")`},
		{RagScope{ProjectID: p, Docs: []string{a, b}}, false, `scope : "paaaaaaaaaaaaaaaaaa0" AND {text head} : ("wind" OR "and")`},
		{RagScope{ProjectID: p, Docs: []string{a}, Others: []string{b, c}}, true, `scope : ("dbbbbbbbbbbbbbbbbbb0") AND {text head ctx} : ("wind" OR "and")`},
		{RagScope{ProjectID: p, Docs: []string{a, b}, Others: []string{c}}, true, `(scope : "paaaaaaaaaaaaaaaaaa0" AND {text head ctx} : ("wind" OR "and")) NOT scope : ("ddddddddddddddddddd0")`},
		{RagScope{ProjectID: p}, true, ``},
	} {
		if got := ftsQuery(terms, tc.scope, tc.withCtx); got != tc.want {
			t.Errorf("ftsQuery(%+v) = %s\nwant %s", tc.scope, got, tc.want)
		}
	}
	if ftsQuery(nil, RagScope{ProjectID: p, Docs: []string{a}}, true) != "" {
		t.Error("no terms, a query")
	}
}

func TestKeywordSearchStaysInScope(t *testing.T) {
	x := openTestRAG(t)
	pa, pb := "aaaaaaaaaaaaaaaaa1", "bbbbbbbbbbbbbbbbb1"
	a1, a2, b1 := "a10000000000000001", "a20000000000000001", "b10000000000000001"
	for _, d := range []store.ProjectDoc{{ID: a1, ProjectID: pa, Name: "turbines.md"}, {ID: a2, ProjectID: pa, Name: "unchecked.md"}, {ID: b1, ProjectID: pb, Name: "other.md"}} {
		indexText(t, x, d, "## Wind\n\nThe turbine spins in the wind. "+repeatWord(20, "blade"), wordSize)
	}
	docsOf := func(hits []RagHit) []string {
		var out []string
		seen := map[string]bool{}
		for _, h := range hits {
			if !seen[h.DocID] {
				seen[h.DocID] = true
				out = append(out, h.DocID)
			}
		}
		return out
	}
	terms := RagTerms("turbine spinning")
	for _, tc := range []struct {
		scope RagScope
		want  []string
	}{
		{RagScope{ProjectID: pa, Docs: []string{a1}, Others: []string{a2}}, []string{a1}},
		{RagScope{ProjectID: pa, Docs: []string{a1, a2}}, []string{a1, a2}},
		{RagScope{ProjectID: pb, Docs: []string{b1}}, []string{b1}},
		// A scope that leaves an indexed source out of both lists still
		// never returns it: hits are checked against Docs.
		{RagScope{ProjectID: pa, Docs: []string{a2}}, []string{a2}},
		{RagScope{ProjectID: pa, Docs: []string{b1}}, nil},
	} {
		hits, err := x.Keyword(terms, tc.scope, 50, true)
		if err != nil {
			t.Fatal(err)
		}
		got := docsOf(hits)
		if len(got) > 1 {
			// BM25 ties: compare as sets.
			if got[0] > got[1] {
				got[0], got[1] = got[1], got[0]
			}
		}
		if !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%+v: %v, want %v", tc.scope, got, tc.want)
		}
	}
	// The head (title and headings) counts: the title's word finds it.
	if hits, _ := x.Keyword(RagTerms("turbines"), RagScope{ProjectID: pa, Docs: []string{a1, a2}}, 10, true); len(hits) == 0 || hits[0].DocID != a1 {
		t.Errorf("title match: %+v", hits)
	}
	// Stemming: "spinning" found "spins" above; and in the index as a whole.
	if hits, _ := x.Keyword([]string{"spinning"}, RagScope{ProjectID: pb, Docs: []string{b1}}, 10, true); len(hits) == 0 {
		t.Error("porter: spinning didn't find spins")
	}
	// Removing a source takes its rows out of the search.
	if err := x.Forget(a1); err != nil {
		t.Fatal(err)
	}
	if hits, _ := x.Keyword(terms, RagScope{ProjectID: pa, Docs: []string{a1, a2}}, 50, true); !reflect.DeepEqual(docsOf(hits), []string{a2}) {
		t.Errorf("after forget: %v", docsOf(hits))
	}
	var n int
	x.Db.QueryRow(`SELECT COUNT(*) FROM chunks WHERE doc_id = ?`, a1).Scan(&n)
	if n != 0 {
		t.Errorf("%d chunks left", n)
	}
}

func TestRetrieveWidensMergesAndOrders(t *testing.T) {
	x := openTestRAG(t)
	p := "pppppppppppppppp01"
	d1, d2 := "d10000000000000001", "d20000000000000001"
	var b strings.Builder
	for i := range 10 {
		w := fmt.Sprintf("filler%d", i)
		if i == 2 || i == 3 || i == 7 {
			w = "anchor"
		}
		fmt.Fprintf(&b, "## Part %d\n\n%s\n\n", i, repeatWord(30, w))
	}
	one := indexText(t, x, store.ProjectDoc{ID: d1, ProjectID: p, Name: "one.md"}, b.String(), wordSize)
	if len(one) != 10 {
		t.Fatalf("%d chunks", len(one))
	}
	indexText(t, x, store.ProjectDoc{ID: d2, ProjectID: p, Name: "two.md"}, "## Other\n\n"+repeatWord(20, "anchor"), wordSize)
	scope := RagScope{ProjectID: p, Docs: []string{d2, d1}}
	ps, _, err := x.Retrieve(context.Background(), RetrieveReq{Query: "anchor", Scope: scope, Budget: 10000})
	if err != nil {
		t.Fatal(err)
	}
	// Sources in the scope's order (two first), each run of neighbours one
	// passage: one's chunks 1-4 (hits 2, 3) and 6-8 (hit 7).
	type span struct {
		doc        string
		start, end int
	}
	var got []span
	for _, p := range ps {
		got = append(got, span{p.DocID, p.Start, p.End})
	}
	want := []span{{d2, 0, len("## Other\n\n" + repeatWord(20, "anchor"))}, {d1, one[1].Start, one[4].End}, {d1, one[6].Start, one[8].End}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("passages %+v\nwant %+v", got, want)
	}
	if !strings.Contains(ps[1].Text, "filler1") || !strings.Contains(ps[1].Text, "filler4") || ps[1].Section != "Part 2" {
		t.Errorf("merged passage: %q in %q", textx.CutRunes(ps[1].Text, 60), ps[1].Section)
	}
	// A small budget keeps the best hits and fewer neighbours.
	ps, _, _ = x.Retrieve(context.Background(), RetrieveReq{Query: "anchor", Scope: scope, Budget: 70})
	total := 0
	for _, p := range ps {
		total += p.Tokens
	}
	if len(ps) == 0 || total > 70 {
		t.Errorf("budget 70: %d passages, %d tokens", len(ps), total)
	}
	// Fusion keeps one list's order and rewards agreement between lists.
	l1 := []RagHit{{ID: 1}, {ID: 2}, {ID: 3}}
	if f := fuseRRF([][]RagHit{l1}, 60); f[0].ID != 1 || f[1].ID != 2 || f[2].ID != 3 {
		t.Errorf("one list: %+v", f)
	}
	if f := fuseRRF([][]RagHit{l1, {{ID: 3}, {ID: 4}}}, 60); f[0].ID != 3 {
		t.Errorf("two lists: %+v", f)
	}
}
