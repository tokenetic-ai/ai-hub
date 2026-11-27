package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

// Settings and a config export show /v1 API keys shortened (MaskKey), never
// whole, so neither a stolen session nor a shared file gives them away. A key
// sent back shortened or empty keeps its value: Settings sends its id with
// it, an import is matched by name and shortened form. A new key, or a new
// value for one, needs the admin's password (whyKey).

// whyKey is why a new API key needs the password.
const whyKey = "it adds an API key, and whoever has it can use the models through /v1"

// KeyID names a key without the key: a short hash, for the usage table, the
// limiter, /v1's stored state and Settings.
func KeyID(key string) string {
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:8])
}

const keyEllipsis = "…"

// MaskKey is a key as Settings and an export show it: its first three and
// last four characters ("sk-…abcd"); a short one only "…".
func MaskKey(key string) string {
	switch {
	case key == "":
		return ""
	case len(key) < 12:
		return keyEllipsis
	}
	return key[:3] + keyEllipsis + key[len(key)-4:]
}

// keyMasked is true for a value MaskKey made: a real key is ASCII.
func keyMasked(k string) bool { return strings.Contains(k, keyEllipsis) }

// maskedKeys is keys as Settings shows them: shortened, with their ids.
func maskedKeys(keys []APIKey) []APIKey {
	out := make([]APIKey, len(keys))
	for i, k := range keys {
		k.ID, k.Key = KeyID(k.Key), MaskKey(k.Key)
		k.Models = append([]string(nil), k.Models...)
		out[i] = k
	}
	return out
}

// restoreKeys puts back the value of each key sent with its id and a
// shortened value or none, as Settings shows them, and says whether a key is
// new or has a new value.
func restoreKeys(cur, in []APIKey) (out []APIKey, added bool, err error) {
	for _, k := range in {
		k.Key = strings.TrimSpace(k.Key)
		switch {
		case k.ID != "" && (k.Key == "" || keyMasked(k.Key)):
			i := slices.IndexFunc(cur, func(c APIKey) bool { return KeyID(c.Key) == k.ID })
			if i < 0 {
				return nil, false, fmt.Errorf("api_keys: a key was changed or removed meanwhile; reload Settings and try again")
			}
			k.Key = cur[i].Key
		case keyMasked(k.Key):
			return nil, false, fmt.Errorf("api_keys: %q is a shortened key; type the whole key", k.Key)
		case k.Key != "" && !slices.ContainsFunc(cur, func(c APIKey) bool { return c.Key == k.Key }):
			added = true
		}
		k.ID = ""
		out = append(out, k)
	}
	return out, added, nil
}

// keysAdded is true when n has a key value cur doesn't.
func keysAdded(cur, n []APIKey) bool {
	for _, k := range n {
		if k.Key != "" && !slices.ContainsFunc(cur, func(c APIKey) bool { return c.Key == k.Key }) {
			return true
		}
	}
	return false
}

// MaskAPIKeys is a config file with each api_keys value shortened, for an
// export; the rest of the file is kept byte for byte.
func MaskAPIKeys(data []byte) ([]byte, error) {
	return rewriteKeys(data, func(_, key string) (string, error) {
		if keyMasked(key) {
			return key, nil
		}
		return MaskKey(key), nil
	})
}

// UnmaskAPIKeys puts this AI Hub's keys back into a file to import, where it
// has them shortened (an export) or empty: by name, and by the shortened
// form. A shortened key AI Hub doesn't have is an error; an empty one it
// can't find stays empty (and is left out, as before).
func (cfg *Config) UnmaskAPIKeys(data []byte) ([]byte, error) {
	cfg.Mu.RLock()
	cur := append([]APIKey(nil), cfg.APIKeys...)
	cfg.Mu.RUnlock()
	return rewriteKeys(data, func(name, key string) (string, error) {
		if key != "" && !keyMasked(key) {
			return key, nil
		}
		var found []string
		for _, c := range cur {
			sameName := name != "" && strings.EqualFold(name, c.Name)
			if (key == "" && sameName) || (key != "" && MaskKey(c.Key) == key && (name == "" || sameName)) {
				found = append(found, c.Key)
			}
		}
		switch {
		case len(found) == 1:
			return found[0], nil
		case key == "":
			return "", nil
		case len(found) > 1:
			return "", fmt.Errorf("api_keys: %s matches more than one key here; give the keys names, or put the whole key in", key)
		}
		return "", fmt.Errorf("api_keys: the file has %s, a shortened key this AI Hub doesn't have; put the whole key in the file", key)
	})
}

// keyToken is one api_keys value in a config file.
type keyToken struct {
	name string // the key's name; "" for a key without one
	node *yaml.Node
}

// apiKeyTokens finds the api_keys values in a config file.
func apiKeyTokens(data []byte) ([]keyToken, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil, nil
	}
	root := doc.Content[0].Content
	var out []keyToken
	for i := 0; i+1 < len(root); i += 2 {
		if root[i].Value != "api_keys" || root[i+1].Kind != yaml.SequenceNode {
			continue
		}
		for _, it := range root[i+1].Content {
			switch it.Kind {
			case yaml.ScalarNode:
				out = append(out, keyToken{node: it})
			case yaml.MappingNode:
				var t keyToken
				for j := 0; j+1 < len(it.Content); j += 2 {
					switch it.Content[j].Value {
					case "name":
						t.name = it.Content[j+1].Value
					case "key":
						t.node = it.Content[j+1]
					}
				}
				if t.node != nil && t.node.Kind == yaml.ScalarNode {
					out = append(out, t)
				}
			}
		}
	}
	return out, nil
}

// rewriteKeys replaces each api_keys value with what f answers for it, in
// the value's own quoting; nothing else in data changes.
func rewriteKeys(data []byte, f func(name, key string) (string, error)) ([]byte, error) {
	toks, err := apiKeyTokens(data)
	if err != nil || len(toks) == 0 {
		return data, err
	}
	type edit struct {
		start, end int
		text       string
	}
	var edits []edit
	for _, t := range toks {
		n := t.node
		v, err := f(t.name, n.Value)
		if err != nil {
			return nil, err
		}
		if v == n.Value {
			continue
		}
		start, err := lineColOffset(data, n.Line, n.Column)
		if err != nil {
			return nil, err
		}
		end, err := scalarEnd(data, start, n)
		if err != nil {
			return nil, err
		}
		text := quoteLike(n, v)
		if start == end { // "key:" with no value: it goes after the colon
			text = " " + text
		}
		edits = append(edits, edit{start, end, text})
	}
	out := append([]byte(nil), data...)
	for i := len(edits) - 1; i >= 0; i-- { // from the end, so offsets hold
		e := edits[i]
		out = append(out[:e.start], append([]byte(e.text), out[e.end:]...)...)
	}
	return out, nil
}

// lineColOffset is the byte offset of a 1-based line and column, the column
// counted in characters as yaml.v3 counts it.
func lineColOffset(data []byte, line, col int) (int, error) {
	off := 0
	for l := 1; l < line; l++ {
		i := bytes.IndexByte(data[off:], '\n')
		if i < 0 {
			return 0, fmt.Errorf("api_keys: line %d isn't in the file", line)
		}
		off += i + 1
	}
	for c := 1; c < col; c++ {
		if off >= len(data) || data[off] == '\n' {
			return 0, fmt.Errorf("api_keys: line %d has no column %d", line, col)
		}
		_, size := utf8.DecodeRune(data[off:])
		off += size
	}
	return off, nil
}

// scalarEnd is where the scalar n starting at start ends in data.
func scalarEnd(data []byte, start int, n *yaml.Node) (int, error) {
	rest := data[start:]
	switch {
	case n.Style&yaml.DoubleQuotedStyle != 0 && len(rest) > 0 && rest[0] == '"':
		for i := 1; i < len(rest); i++ {
			switch rest[i] {
			case '\\':
				i++
			case '"':
				return start + i + 1, nil
			}
		}
	case n.Style&yaml.SingleQuotedStyle != 0 && len(rest) > 0 && rest[0] == '\'':
		for i := 1; i < len(rest); i++ {
			if rest[i] == '\'' {
				if i+1 < len(rest) && rest[i+1] == '\'' {
					i++
					continue
				}
				return start + i + 1, nil
			}
		}
	case n.Style == 0 && n.Value == "" && n.Tag == "!!null":
		for _, w := range []string{"null", "Null", "NULL", "~"} {
			if bytes.HasPrefix(rest, []byte(w)) {
				return start + len(w), nil
			}
		}
		return start, nil
	case n.Style == 0 && bytes.HasPrefix(rest, []byte(n.Value)):
		return start + len(n.Value), nil
	}
	return 0, fmt.Errorf("api_keys: line %d: couldn't find the key's text; write it on one line", n.Line)
}

// plainKey is a value that reads back as the same string without quotes.
var plainKey = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9._~+/=…-]*$`)

// quoteLike writes v as YAML in n's quoting; a plain value that can't stay
// plain, and a value for an empty key, get double quotes.
func quoteLike(n *yaml.Node, v string) string {
	switch {
	case n.Style&yaml.SingleQuotedStyle != 0:
		return "'" + strings.ReplaceAll(v, "'", "''") + "'"
	case n.Style == 0 && n.Tag != "!!null" && plainKey.MatchString(v) && !slices.Contains([]string{"true", "false", "null"}, strings.ToLower(v)):
		return v
	}
	var b bytes.Buffer
	enc := json.NewEncoder(&b) // a JSON string is a YAML double-quoted one
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	return strings.TrimSuffix(b.String(), "\n")
}
