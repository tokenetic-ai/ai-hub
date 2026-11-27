package auth

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tokenetic-ai/ai-hub/internal/fakes"
)

func TestMain(m *testing.M) {
	fakes.ServeIfFake()
	Pbkdf2Iter = 1000 // passwords hash in microseconds, not a fifth of a second
	cleanup := fakes.Setup()
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// Pbkdf2Iter is exported so other packages' tests can lower it; nothing but
// a _test.go file may.
func TestOnlyTestsLowerThePasswordCost(t *testing.T) {
	set := regexp.MustCompile(`\bPbkdf2Iter\s*=[^=]`)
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
				if set.MatchString(line) && !strings.HasPrefix(line, "var Pbkdf2Iter = 600_000") {
					t.Errorf("%s:%d changes Pbkdf2Iter outside a test: %s", path, i+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}
