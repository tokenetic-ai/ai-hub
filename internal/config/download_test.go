package config

import (
	"strings"
	"testing"
)

func TestValidateRepo(t *testing.T) {
	cases := []struct {
		repo string
		ok   bool
	}{
		{"owner/name", true},
		{"bartowski/Some-Model_GGUF", true},
		{"a.b/c.d", true},
		{"", false},
		{"no-slash", false},
		{"too/many/slashes", false},
		{"owner/name; rm -rf /", false},
		{"owner/name with space", false},
		{"owner/$evil", false},
		{"../../etc/passwd", false},
		{"owner/" + strings.Repeat("a", 200), false},
		{"unsloth/GLM-4.5-Air-GGUF", true},
		{"bartowski/cognitivecomputations_Dolphin-Mistral-24B-Venice-Edition-GGUF", true},
		{"../..", false},
		{"./x", false},
		{"x/..", false},
		{"a/..b", false},
		{"-a/b", false},
		{"a/b-", false},
		{"a--b/c", false},
		{"a/.hidden", false},
	}
	for _, c := range cases {
		err := ValidateRepo(c.repo)
		if c.ok && err != nil {
			t.Errorf("validateRepo(%q) = %v, want nil", c.repo, err)
		}
		if !c.ok && err == nil {
			t.Errorf("validateRepo(%q) = nil, want error", c.repo)
		}
	}
}

func TestValidateQuant(t *testing.T) {
	cases := []struct {
		quant string
		ok    bool
	}{
		{"", true},
		{"IQ4_XS", true},
		{"Q8_0", true},
		{"Q4_K_M", true},
		{"with space", false},
		{"semi;colon", false},
		{"-leading-dash", false},
		{"UD-Q4_K_XL", true},
		{"--hf-token", false},
		{"Q4:x", false},
		{strings.Repeat("a", 33), false},
	}
	for _, c := range cases {
		err := ValidateQuant(c.quant)
		if c.ok && err != nil {
			t.Errorf("validateQuant(%q) = %v, want nil", c.quant, err)
		}
		if !c.ok && err == nil {
			t.Errorf("validateQuant(%q) = nil, want error", c.quant)
		}
	}
}
