package deploy

import (
	"regexp"
	"strings"
	"testing"
)

// TestImagesArePinned: each service runs an exact image version, so a new
// release upstream never changes what Start with Docker runs; updating one
// is a change to this file.
func TestImagesArePinned(t *testing.T) {
	b, err := Files.ReadFile("docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	images := regexp.MustCompile(`(?m)^\s*image:\s*(\S+)`).FindAllStringSubmatch(string(b), -1)
	if len(images) != 2 {
		t.Fatalf("images: %v", images)
	}
	for _, m := range images {
		_, tag, ok := strings.Cut(m[1], ":")
		if !ok || tag == "" || strings.Contains(tag, "latest") || strings.Contains(tag, "SNAPSHOT") {
			t.Errorf("%s isn't pinned to an exact version", m[1])
		}
	}
}
