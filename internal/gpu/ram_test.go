package gpu

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSystemRAMOnLinux(t *testing.T) {
	p := filepath.Join(t.TempDir(), "meminfo")
	os.WriteFile(p, []byte("MemTotal:       16302512 kB\nMemFree:         1234 kB\n"), 0o644)
	old := MeminfoPath
	MeminfoPath = p
	defer func() { MeminfoPath = old }()
	if got := systemRAMMB("linux"); got != 15920 {
		t.Errorf("RAM = %d MiB", got)
	}
	os.WriteFile(p, []byte("garbage\n"), 0o644)
	if got := systemRAMMB("linux"); got != 0 {
		t.Errorf("unreadable: %d", got)
	}
	MeminfoPath = filepath.Join(t.TempDir(), "none")
	if got := systemRAMMB("linux"); got != 0 {
		t.Errorf("missing: %d", got)
	}
}
