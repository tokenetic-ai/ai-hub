package supervisor

import (
	"testing"
)

func TestModelParts(t *testing.T) {
	got := ModelParts("/x/M-Q8_0-00002-of-00003.gguf")
	want := []string{"/x/M-Q8_0-00001-of-00003.gguf", "/x/M-Q8_0-00002-of-00003.gguf", "/x/M-Q8_0-00003-of-00003.gguf"}
	if len(got) != 3 || got[0] != want[0] || got[2] != want[2] {
		t.Fatalf("modelParts = %v, want %v", got, want)
	}
	if got := ModelParts("/x/single.gguf"); len(got) != 1 || got[0] != "/x/single.gguf" {
		t.Fatalf("single-file modelParts = %v", got)
	}
}
