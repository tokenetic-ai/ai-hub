package app

import (
	"strings"
	"testing"
)

// TestVersion: a release build carries its version (-ldflags -X); a build
// from a checkout is "dev"; -version prints it with the commit and Go.
func TestVersion(t *testing.T) {
	saved := Version
	t.Cleanup(func() { Version = saved })
	Version = ""
	if b := readBuildInfo(); b.Version != "dev" || !strings.HasPrefix(b.VersionLine(), "ai-hub dev (") || !strings.Contains(b.VersionLine(), b.Go) {
		t.Errorf("unset: %+v %q", b, b.VersionLine())
	}
	Version = "v1.2.3"
	b := readBuildInfo()
	if b.Version != "v1.2.3" || !strings.HasPrefix(b.VersionLine(), "ai-hub v1.2.3") {
		t.Errorf("set: %+v %q", b, b.VersionLine())
	}
	b.Revision, b.Modified, b.Time = "0123456789ab", true, "2026-11-25T10:00:00Z"
	if l := b.VersionLine(); !strings.Contains(l, "commit 0123456789ab with local changes") || !strings.Contains(l, "2026-11-25") {
		t.Errorf("with a commit: %q", l)
	}
}
