package fakes

import (
	"encoding/json"
	"fmt"
	"hash/fnv"
	"html"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// The fake llama-server's Docs models.
//
//	--fake-embed <dims>      /v1/embeddings: each word (lower case, without a
//	                         few stop words) adds ±1 in three hashed places,
//	                         normalised; texts sharing words are close. An
//	                         instruction before "Query:" is left out, as a
//	                         real embedder reads it as the task, not content.
//	--fake-rerank            /v1/rerank: the share of the query's words in
//	                         the document.
//	--fake-synonyms a=b,c=d  reads word a as b (both models), so a paraphrase
//	                         matches where keyword search can't.
//	--fake-down <file>       answers 503 (loading) while the file exists.
//	--fake-rerank-delay <d>  waits that long before every rerank answer.
//	--fake-embed-max <n>     answers 400 to an input of more than n words.
//	--fake-log <file>        appends each request's inputs, one JSON line.
func fakeDocModels(mux *http.ServeMux, args []string) {
	dims, _ := strconv.Atoi(fakeArg(args, "--fake-embed", "0"))
	rerank := false
	for _, a := range args {
		rerank = rerank || a == "--fake-rerank"
	}
	if dims <= 0 && !rerank {
		return
	}
	syn := map[string]string{}
	for _, kv := range strings.Split(fakeArg(args, "--fake-synonyms", ""), ",") {
		if a, b, ok := strings.Cut(kv, "="); ok {
			syn[a] = b
		}
	}
	down := fakeArg(args, "--fake-down", "")
	isDown := func(w http.ResponseWriter) bool {
		if down == "" {
			return false
		}
		if _, err := os.Stat(down); err != nil {
			return false
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprint(w, `{"error":{"code":503,"message":"Loading model","type":"unavailable_error"}}`)
		return true
	}
	logTo := fakeArg(args, "--fake-log", "")
	logReq := func(v any) {
		if logTo == "" {
			return
		}
		f, err := os.OpenFile(logTo, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		b, _ := json.Marshal(v)
		f.Write(append(b, '\n'))
	}
	maxWords, _ := strconv.Atoi(fakeArg(args, "--fake-embed-max", "0"))
	words := func(s string) []string { return FakeWords(s, syn) }
	if dims > 0 {
		mux.HandleFunc("/v1/embeddings", func(w http.ResponseWriter, r *http.Request) {
			if isDown(w) {
				return
			}
			var req struct {
				Input any `json:"input"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			var in []string
			switch v := req.Input.(type) {
			case string:
				in = []string{v}
			case []any:
				for _, x := range v {
					s, _ := x.(string)
					in = append(in, s)
				}
			}
			logReq(map[string]any{"embed": in})
			var data []map[string]any
			tokens := 0
			for i, text := range in {
				if _, q, ok := strings.Cut(text, "Query:"); ok && strings.HasPrefix(text, "Instruct:") {
					text = q
				}
				ws := words(text)
				if maxWords > 0 && len(ws) > maxWords {
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprintf(w, `{"error":{"code":400,"message":"input (%d tokens) is too large to process","type":"invalid_request_error"}}`, len(ws))
					return
				}
				tokens += len(ws) + 1
				data = append(data, map[string]any{"object": "embedding", "index": i, "embedding": FakeVector(ws, dims)})
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data, "usage": map[string]int{"prompt_tokens": tokens, "total_tokens": tokens}})
		})
	}
	if rerank {
		delay, _ := time.ParseDuration(fakeArg(args, "--fake-rerank-delay", "0s"))
		mux.HandleFunc("/v1/rerank", func(w http.ResponseWriter, r *http.Request) {
			if isDown(w) {
				return
			}
			var req struct {
				Query     string   `json:"query"`
				Documents []string `json:"documents"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			logReq(map[string]any{"rerank": req.Query, "documents": len(req.Documents), "texts": req.Documents})
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
			q := map[string]bool{}
			for _, x := range words(req.Query) {
				q[x] = true
			}
			var res []map[string]any
			for i, d := range req.Documents {
				hit := map[string]bool{}
				for _, x := range words(d) {
					if q[x] {
						hit[x] = true
					}
				}
				score := 0.0
				if len(q) > 0 {
					score = float64(len(hit)) / float64(len(q))
				}
				res = append(res, map[string]any{"index": i, "relevance_score": score})
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]any{"results": res, "usage": map[string]int{"prompt_tokens": len(req.Documents) * 10}})
		})
	}
}

// IsPlanRequest is a chat request for a query plan (planPrompt).
func IsPlanRequest(body map[string]any) bool {
	msgs, _ := body["messages"].([]any)
	if len(msgs) == 0 {
		return false
	}
	m, _ := msgs[len(msgs)-1].(map[string]any)
	s, _ := m["content"].(string)
	return m["role"] == "user" && strings.HasPrefix(s, PlanPromptLeadFake)
}

// fakeQueryPlan answers a query plan request the way a model might, from
// the words: a thanks or "make it shorter" needs no search; "x and also y"
// is two queries; a message under eight words gets the earlier user
// message's words added in brackets (what "it" refers to); anything else
// is searched as written.
func fakeQueryPlan(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	text := func(m any) (string, string) {
		mm, _ := m.(map[string]any)
		s, _ := mm["content"].(string)
		r, _ := mm["role"].(string)
		return r, s
	}
	_, last := text(msgs[len(msgs)-1])
	message := last
	if _, rest, ok := strings.Cut(last, "<message untrusted=\"true\">\n"); ok {
		message, _, _ = strings.Cut(rest, "\n</message>")
	}
	prev := ""
	for i := len(msgs) - 2; i >= 0; i-- {
		if r, s := text(msgs[i]); r == "user" {
			if j := strings.LastIndex(s, "</passages>"); j >= 0 {
				s = s[j+len("</passages>"):]
			} else if strings.HasPrefix(s, "(No search of") || strings.HasPrefix(s, "(Passages [") {
				_, s, _ = strings.Cut(s, "\n\n")
			}
			prev = strings.TrimSpace(s)
			break
		}
	}
	answer := func(qs []string, none bool) string {
		b, _ := json.Marshal(map[string]any{"search": qs, "none": none})
		return string(b)
	}
	low := strings.ToLower(strings.Trim(message, " .!?"))
	if strings.HasPrefix(low, "thank") || strings.HasPrefix(low, "make it ") || low == "ok" || low == "great" {
		return answer([]string{}, true)
	}
	if a, b, ok := strings.Cut(message, " and also "); ok && strings.TrimSpace(a) != "" && strings.TrimSpace(b) != "" {
		return answer([]string{strings.TrimSpace(a), strings.TrimSpace(b)}, false)
	}
	if len(strings.Fields(message)) < 8 && prev != "" {
		core := strings.TrimRight(strings.TrimSpace(message), "?.! ")
		for _, lead := range []string{"And ", "and ", "What about ", "what about "} {
			core = strings.TrimPrefix(core, lead)
		}
		var topic []string
		for _, w := range FakeWords(prev, nil) {
			if !fakePlanSkip[w] && len(topic) < 5 {
				topic = append(topic, w)
			}
		}
		return answer([]string{core + " (" + strings.Join(topic, " ") + ")"}, false)
	}
	return answer([]string{message}, false)
}

var fakePlanSkip = map[string]bool{"tell": true, "me": true, "about": true, "do": true, "does": true, "say": true, "says": true}

var fakeStop = map[string]bool{"the": true, "a": true, "an": true, "of": true, "and": true, "to": true, "in": true, "is": true, "it": true, "for": true, "on": true, "that": true, "this": true, "with": true, "as": true, "are": true, "be": true, "by": true, "or": true, "what": true, "how": true, "which": true}

func FakeWords(s string, syn map[string]string) []string {
	var out []string
	for _, w := range strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if fakeStop[w] {
			continue
		}
		if to, ok := syn[w]; ok {
			w = to
		}
		out = append(out, w)
	}
	return out
}

func FakeVector(words []string, dims int) []float64 {
	v := make([]float64, dims)
	for _, w := range words {
		for k := 0; k < 3; k++ {
			h := fnv.New64a()
			fmt.Fprintf(h, "%d|%s", k, w)
			x := h.Sum64()
			sign := 1.0
			if x&1 == 1 {
				sign = -1
			}
			v[(x>>1)%uint64(dims)] += sign
		}
	}
	var ss float64
	for _, x := range v {
		ss += x * x
	}
	if ss == 0 {
		v[0] = 1
		return v
	}
	for i := range v {
		v[i] /= math.Sqrt(ss)
	}
	return v
}

// IsContextRequest is a request for a passage's description (docctx.go).
func IsContextRequest(body map[string]any) bool {
	msgs, _ := body["messages"].([]any)
	if len(msgs) != 2 {
		return false
	}
	m, _ := msgs[1].(map[string]any)
	s, _ := m["content"].(string)
	return strings.HasPrefix(s, "Here is the chunk we want to situate")
}

// FakePassageContext is a passage's description as the fake writes it: the
// heading the passage is under (its own first heading, else the last one
// before it in the document) and the document's title.
func FakePassageContext(body map[string]any) string {
	msgs, _ := body["messages"].([]any)
	content := func(i int) string {
		m, _ := msgs[i].(map[string]any)
		s, _ := m["content"].(string)
		return s
	}
	sys, user := content(0), content(1)
	title := "the document"
	if _, rest, ok := strings.Cut(sys, `<document title="`); ok {
		title, _, _ = strings.Cut(rest, `"`)
		title = html.UnescapeString(title)
	}
	chunk := user
	if _, rest, ok := strings.Cut(user, "<chunk>\n"); ok {
		chunk, _, _ = strings.Cut(rest, "\n</chunk>")
	}
	section := ""
	lines := strings.Split(chunk, "\n")
	if strings.HasPrefix(lines[0], "#") {
		section = strings.TrimSpace(strings.TrimLeft(lines[0], "#"))
	} else if i := strings.Index(sys, lines[0]); i >= 0 {
		for _, l := range strings.Split(sys[:i], "\n") {
			if strings.HasPrefix(l, "#") {
				section = strings.TrimSpace(strings.TrimLeft(l, "#"))
			}
		}
	}
	if section == "" {
		return "This passage opens " + title + "."
	}
	return "This passage is the " + section + " section of " + title + "."
}

// FakeContextReply answers a description request with content, as
// llama-server does (the document counted as cached).
func FakeContextReply(w http.ResponseWriter, body map[string]any, content, finish string) {
	b, _ := json.Marshal(body["messages"])
	in := len(b) / 4
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": content}, "finish_reason": finish}},
		"usage":   map[string]int{"prompt_tokens": in, "completion_tokens": len(content) / 4},
		"timings": map[string]int{"cache_n": in * 8 / 10, "prompt_n": in - in*8/10}})
}
