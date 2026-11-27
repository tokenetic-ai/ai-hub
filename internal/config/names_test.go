package config

import (
	"strings"
	"testing"
)

func TestValidateInstanceName(t *testing.T) {
	for _, ok := range []string{"gpu0", "dolphin-gpu0", "GLM 4.5 Air", "a.b_c", strings.Repeat("a", 64)} {
		if err := validateInstanceName(ok); err != nil {
			t.Errorf("validateInstanceName(%q) = %v", ok, err)
		}
	}
	for _, bad := range []string{"", "all", " lead", "trail ", "x/y", "bob's-gpu", `x");alert(1);("`, "<script>", "q4 50%", "-dash", strings.Repeat("a", 65)} {
		if err := validateInstanceName(bad); err == nil {
			t.Errorf("validateInstanceName(%q) accepted", bad)
		}
	}
}
