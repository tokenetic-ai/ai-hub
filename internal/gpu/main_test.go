package gpu

import (
	"os"
	"testing"
)

func TestMain(m *testing.M) {
	NoTools()
	os.Exit(m.Run())
}
