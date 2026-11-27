package app

import (
	"runtime"
	"runtime/debug"
	"strings"
)

// Version is this AI Hub's version. A release sets it when it builds:
//
//	go build -ldflags "-X github.com/tokenetic-ai/ai-hub/internal/app.Version=v0.1.0" ./cmd/ai-hub
//
// Unset, it is the module's version (go install ...@v0.1.0), else "dev".
var Version = ""

// BuildInfo says which AI Hub this is, for ai-hub -version and Settings,
// About: the version, the git commit, its time and whether the checkout had
// changes. Go records the commit when it builds in a git checkout; without
// one only the version and the Go version are known.
type BuildInfo struct {
	Version  string `json:"version"`
	Revision string `json:"revision,omitempty"`
	Time     string `json:"time,omitempty"`
	Modified bool   `json:"modified,omitempty"`
	Go       string `json:"go"`
}

var buildInfo = readBuildInfo()

func readBuildInfo() BuildInfo {
	b := BuildInfo{Version: Version, Go: runtime.Version()}
	bi, ok := debug.ReadBuildInfo()
	if b.Version == "" && ok && bi.Main.Version != "" && bi.Main.Version != "(devel)" {
		b.Version = bi.Main.Version
	}
	if b.Version == "" {
		b.Version = "dev"
	}
	if !ok {
		return b
	}
	for _, s := range bi.Settings {
		switch s.Key {
		case "vcs.revision":
			b.Revision = s.Value
		case "vcs.time":
			b.Time = s.Value
		case "vcs.modified":
			b.Modified = s.Value == "true"
		}
	}
	if len(b.Revision) > 12 {
		b.Revision = b.Revision[:12]
	}
	return b
}

// VersionLine is what ai-hub -version prints: "ai-hub v0.1.0 (commit
// 0123456789ab, 2026-11-25, go1.26.11)".
func (b BuildInfo) VersionLine() string {
	var parts []string
	if b.Revision != "" {
		c := "commit " + b.Revision
		if b.Modified {
			c += " with local changes"
		}
		parts = append(parts, c)
	}
	if day, _, _ := strings.Cut(b.Time, "T"); day != "" {
		parts = append(parts, day)
	}
	parts = append(parts, b.Go)
	return "ai-hub " + b.Version + " (" + strings.Join(parts, ", ") + ")"
}
