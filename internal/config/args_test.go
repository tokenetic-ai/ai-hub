package config

import (
	"reflect"
	"testing"
)

func TestSplitArgs(t *testing.T) {
	cases := map[string][]string{
		``:                 {},
		`-np 1   -ub 2048`: {"-np", "1", "-ub", "2048"},
		`--chat-template-kwargs '{"enable_thinking": false}'`: {"--chat-template-kwargs", `{"enable_thinking": false}`},
		`--override-kv "tokenizer.chat_template=str:a b"`:     {"--override-kv", "tokenizer.chat_template=str:a b"},
		`a\ b "q\"uote" 'it'\''s' ''`:                         {"a b", `q"uote`, "it's", ""},
		"tab\tsep\nnewline":                                   {"tab", "sep", "newline"},
	}
	for in, want := range cases {
		got, err := splitArgs(in)
		if err != nil {
			t.Errorf("splitArgs(%q): %v", in, err)
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("splitArgs(%q) = %q, want %q", in, got, want)
		}
	}
	for _, bad := range []string{`'open`, `"open`, `trailing\`} {
		if _, err := splitArgs(bad); err == nil {
			t.Errorf("splitArgs(%q) accepted unbalanced input", bad)
		}
	}
}

func TestJoinArgsRoundTrips(t *testing.T) {
	for _, args := range [][]string{
		{"-np", "1", "--cache-reuse", "256"},
		{"--chat-template-kwargs", `{"enable_thinking": false}`},
		{"it's", `back\slash`, `"dq"`, "", "  lead", "tab\there", "ünï"},
		{"--reasoning-budget", "-1"},
	} {
		line := JoinArgs(args)
		got, err := splitArgs(line)
		if err != nil {
			t.Fatalf("splitArgs(joinArgs(%q)) = %v (line %q)", args, err, line)
		}
		if !reflect.DeepEqual(got, args) {
			t.Errorf("round trip %q -> %q -> %q", args, line, got)
		}
	}
	if got := JoinArgs([]string{"-np", "1", "--cache-reuse", "256"}); got != "-np 1 --cache-reuse 256" {
		t.Errorf("plain args got quoted: %q", got)
	}
}
