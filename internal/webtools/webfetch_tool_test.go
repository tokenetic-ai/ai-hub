package webtools

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestParseFetchArgs(t *testing.T) {
	a, err := parseFetchArgs(json.RawMessage(`{"url":" https://example.com/a ","focus":"  battery   costs ","max_chars":"50000","offset":"120"}`))
	if err != nil || a.URL != "https://example.com/a" || a.Focus != "battery costs" || a.MaxChars != fetchMaxChars || a.Offset != 120 {
		t.Errorf("%+v %v", a, err)
	}
	if a, _ := parseFetchArgs(json.RawMessage(`{"url":"x","max_chars":10}`)); a.MaxChars != fetchMinChars || a.Offset != 0 {
		t.Errorf("clamp: %+v", a)
	}
	if a, _ := parseFetchArgs(json.RawMessage(`{"url":"x"}`)); a.MaxChars != fetchDefaultChars {
		t.Errorf("default: %+v", a)
	}
	for _, in := range []string{`[]`, `{}`, `{"url":"  "}`, `{"url":"x","offset":-1}`, `{"url":"x","focus":"` + strings.Repeat("a", 401) + `"}`} {
		if _, err := parseFetchArgs(json.RawMessage(in)); err == nil {
			t.Errorf("%.60s: taken", in)
		}
	}
}
