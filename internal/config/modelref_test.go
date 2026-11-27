package config

import (
	"testing"
)

func TestValidateModelRef(t *testing.T) {
	ok := []string{
		"/models/GLM-4.5-Air-Q4_K_M.gguf",
		"relative/dir/model.gguf",
		"/opt/weird name/with spaces/model", // absolute path: -m, not an HF reference
		"bartowski/cognitivecomputations_Dolphin-Mistral-24B-Venice-Edition-GGUF:IQ4_XS",
		"unsloth/GLM-4.5-Air-GGUF:UD-Q4_K_XL",
		"owner/repo",
	}
	bad := []string{
		"anything/at all:../x",
		"owner/repo; rm -rf /",
		"--model-url=http://evil.example/x",
		"owner/repo:--hf-token",
		"owner/repo:Q4 K",
		"../..",
		"owner/repo/extra",
		"just-a-name",
	}
	for _, m := range ok {
		if err := ValidateModelRef(m); err != nil {
			t.Errorf("validateModelRef(%q) = %v, want nil", m, err)
		}
	}
	for _, m := range bad {
		if err := ValidateModelRef(m); err == nil {
			t.Errorf("validateModelRef(%q) = nil, want error", m)
		}
	}
}
