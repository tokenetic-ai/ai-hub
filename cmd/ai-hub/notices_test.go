package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// TestThirdPartyNotices: THIRD_PARTY_NOTICES.md lists exactly the Go modules
// linked into ai-hub, at their versions, and every folder of third-party web
// files, and release archives carry it. The licences of these require their
// notices to ship with the program.
func TestThirdPartyNotices(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go command")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "THIRD_PARTY_NOTICES.md"))
	if err != nil {
		t.Fatal(err)
	}
	notices := string(raw)

	out, err := exec.Command("go", "list", "-deps", "-f",
		"{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}}{{end}}{{end}}", ".").Output()
	if err != nil {
		t.Fatal(err)
	}
	var linked []string
	for _, l := range strings.Split(string(out), "\n") {
		if l = strings.TrimSpace(l); l != "" && !slices.Contains(linked, l) {
			linked = append(linked, l)
		}
	}
	listed := map[string]bool{}
	for _, m := range regexp.MustCompile("(?m)^\\| `([^`]+)` \\| (v[^ ]+) \\|").FindAllStringSubmatch(notices, -1) {
		listed[m[1]+" "+m[2]] = true
	}
	for _, m := range linked {
		if !listed[m] {
			t.Errorf("THIRD_PARTY_NOTICES.md doesn't list the module %s, with its licence", m)
		}
		delete(listed, m)
	}
	for m := range listed {
		t.Errorf("THIRD_PARTY_NOTICES.md lists %s, which ai-hub no longer contains", m)
	}
	if len(linked) == 0 {
		t.Error("go list found no modules")
	}

	vendor, err := os.ReadDir(filepath.Join("..", "..", "ui", "static", "vendor"))
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range append(vendor, nil) {
		dir := "ui/static/fonts"
		if e != nil {
			if !e.IsDir() {
				continue
			}
			dir = "ui/static/vendor/" + e.Name()
		}
		if !strings.Contains(notices, "| `"+dir+"` |") {
			t.Errorf("THIRD_PARTY_NOTICES.md doesn't list %s", dir)
		}
	}
	for _, need := range []string{"pup_system_prompts.json", "### Apache License 2.0", "elkjs"} {
		if !strings.Contains(notices, need) {
			t.Errorf("THIRD_PARTY_NOTICES.md lacks %q", need)
		}
	}

	release, err := os.ReadFile(filepath.Join("..", "..", ".github", "workflows", "release.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`cp [^\n]*THIRD_PARTY_NOTICES\.md`).Match(release) {
		t.Error("release.yml doesn't put THIRD_PARTY_NOTICES.md in the archives")
	}
}
