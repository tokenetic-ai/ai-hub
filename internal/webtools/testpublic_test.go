package webtools

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// FetchTestPublic and fetchGuard.TestPublic open the SSRF guard to an address
// for tests. They are exported for the other packages' tests, so nothing but
// a _test.go file may ever set them.
func TestOnlyTestsOpenTheFetchGuard(t *testing.T) {
	set := regexp.MustCompile(`\bFetchTestPublic\s*=[^=]|\bTestPublic\s*=[^=]|\bTestPublic:`)
	root := filepath.Join("..", "..")
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for i, line := range strings.Split(string(data), "\n") {
				if set.MatchString(line) && !strings.Contains(line, "TestPublic: FetchTestPublic,") {
					t.Errorf("%s:%d sets the fetch guard's test hook outside a test: %s", path, i+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
